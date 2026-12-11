use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use superschematic_tasks_runner::{
    open_output_store_with_auth, parse_args, ExecutorMode, ForgeClient, GitMode, HealthServer,
    HttpObjectStore, OutputStore, ParsedArgs, PodsClient, Runner, RunnerConfig,
    DEFAULT_INLINE_FILE_LIMIT_BYTES,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;
use tokio::sync::oneshot;

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-w4a-{prefix}-{}-{n}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).expect("create temp dir");
        Self(dir)
    }

    fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

#[derive(Debug, Clone)]
struct HttpRequest {
    method: String,
    path: String,
    headers: BTreeMap<String, String>,
    body: Vec<u8>,
}

struct HttpResponse {
    status: u16,
    content_type: String,
    body: Vec<u8>,
}

impl HttpResponse {
    fn json(status: u16, mut value: Value) -> Self {
        if let Some(obj) = value.as_object_mut() {
            if obj.contains_key("data") && !obj.contains_key("meta") {
                obj.insert("meta".into(), json!({ "requestId": "req-test" }));
            }
        }
        Self {
            status,
            content_type: "application/json".to_string(),
            body: serde_json::to_vec(&value).expect("serialize json"),
        }
    }

    fn bytes(status: u16, content_type: &str, body: Vec<u8>) -> Self {
        Self {
            status,
            content_type: content_type.to_string(),
            body,
        }
    }
}

async fn read_http_request(stream: &mut tokio::net::TcpStream) -> Option<HttpRequest> {
    let mut buf = Vec::new();
    let mut tmp = [0u8; 4096];
    let header_end = loop {
        let n = stream.read(&mut tmp).await.ok()?;
        if n == 0 {
            return None;
        }
        buf.extend_from_slice(&tmp[..n]);
        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            break pos;
        }
    };
    let head = String::from_utf8_lossy(&buf[..header_end]).to_string();
    let mut lines = head.lines();
    let req_line = lines.next()?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next()?.to_string();
    let path = parts.next()?.to_string();
    let mut headers = BTreeMap::new();
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            headers.insert(k.trim().to_ascii_lowercase(), v.trim().to_string());
        }
    }
    let content_len: usize = headers
        .get("content-length")
        .and_then(|s| s.parse().ok())
        .unwrap_or(0);
    let mut body = buf[header_end + 4..].to_vec();
    while body.len() < content_len {
        let n = stream.read(&mut tmp).await.ok()?;
        if n == 0 {
            break;
        }
        body.extend_from_slice(&tmp[..n]);
    }
    body.truncate(content_len);
    Some(HttpRequest {
        method,
        path,
        headers,
        body,
    })
}

async fn start_server<F>(handler: F) -> String
where
    F: Fn(HttpRequest) -> HttpResponse + Send + Sync + 'static,
{
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
    let addr = listener.local_addr().expect("local_addr");
    let handler = Arc::new(handler);
    tokio::spawn(async move {
        loop {
            let Ok((mut stream, _)) = listener.accept().await else {
                break;
            };
            let h = Arc::clone(&handler);
            tokio::spawn(async move {
                let Some(req) = read_http_request(&mut stream).await else {
                    return;
                };
                let resp = h(req);
                let status_text = match resp.status {
                    200 => "OK",
                    201 => "Created",
                    401 => "Unauthorized",
                    404 => "Not Found",
                    503 => "Service Unavailable",
                    _ => "Status",
                };
                let head = format!(
                    "HTTP/1.1 {} {}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    resp.status,
                    status_text,
                    resp.content_type,
                    resp.body.len()
                );
                let _ = stream.write_all(head.as_bytes()).await;
                let _ = stream.write_all(&resp.body).await;
            });
        }
    });
    format!("http://{addr}")
}

fn hex_sha256(bytes: &[u8]) -> String {
    let digest = Sha256::digest(bytes);
    let mut out = String::with_capacity(64);
    for b in digest {
        out.push_str(&format!("{b:02x}"));
    }
    out
}

fn base_runner_config(forge_url: String, pods_url: String, store_dir: &Path) -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url,
        forge_token: None,
        pods_url,
        pods_token: None,
        pods_template_id: Some("tpl-w4a".into()),
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "daemon-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store_dir.to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        workspace_dir: "/workspace".into(),
        image_map: BTreeMap::new(),
        cores: 2,
        memory_gb: 4,
        max_concurrency: 1,
        labels: vec![],
        poll_interval_ms: 10,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: false,
    }
}

#[tokio::test]
async fn gcs_metadata_oauth_token_fetched_cached_and_sent_on_put_and_get() {
    let metadata_hits = Arc::new(AtomicUsize::new(0));
    let mh = Arc::clone(&metadata_hits);
    let metadata_base = start_server(move |req| {
        assert_eq!(req.method, "GET");
        assert_eq!(
            req.headers.get("metadata-flavor").map(String::as_str),
            Some("Google"),
            "metadata server request must include Metadata-Flavor: Google"
        );
        mh.fetch_add(1, Ordering::SeqCst);
        HttpResponse::json(
            200,
            json!({
                "access_token": "ya29.mock-gcs-token",
                "expires_in": 3600,
                "token_type": "Bearer"
            }),
        )
    })
    .await;

    let objects: Arc<Mutex<BTreeMap<String, Vec<u8>>>> = Arc::new(Mutex::new(BTreeMap::new()));
    let obj_state = Arc::clone(&objects);
    let gcs_base = start_server(move |req| {
        if req.headers.get("authorization").map(String::as_str)
            != Some("Bearer ya29.mock-gcs-token")
        {
            return HttpResponse::json(401, json!({ "error": "missing bearer token" }));
        }
        let mut map = obj_state.lock().unwrap();
        match req.method.as_str() {
            "PUT" => {
                map.insert(req.path, req.body);
                HttpResponse::bytes(200, "text/plain", Vec::new())
            }
            "GET" => match map.get(&req.path) {
                Some(bytes) => HttpResponse::bytes(200, "application/octet-stream", bytes.clone()),
                None => HttpResponse::bytes(404, "text/plain", b"not found".to_vec()),
            },
            _ => HttpResponse::bytes(404, "text/plain", Vec::new()),
        }
    })
    .await;

    let metadata_url =
        format!("{metadata_base}/computeMetadata/v1/instance/service-accounts/default/token");
    let store =
        HttpObjectStore::with_gce_metadata(&gcs_base, &metadata_url).expect("gce metadata store");

    let dir = TempDir::new("gcs-auth");
    let src = dir.path().join("blob.tar.gz");
    let payload = b"authenticated-gcs-stream-payload-1234567890".repeat(32);
    let digest = hex_sha256(&payload);
    fs::write(&src, &payload).unwrap();

    store
        .put_blob_from_file(&digest, &src)
        .await
        .expect("put blob with metadata bearer token");
    let dst = dir.path().join("downloaded.tar.gz");
    let found = store
        .get_blob_to_file(&digest, &dst)
        .await
        .expect("get blob with metadata bearer token");
    assert!(found);
    assert_eq!(fs::read(&dst).unwrap(), payload);

    let plan_sha = "abc1230000000000000000000000000000000000";
    let plan_bytes = br#"{"version":2,"commit":"abc1230000000000000000000000000000000000"}"#;
    store
        .put_plan(plan_sha, plan_bytes)
        .await
        .expect("put plan with metadata bearer token");
    let loaded = store
        .get_plan(plan_sha)
        .await
        .expect("get plan with metadata bearer token");
    assert_eq!(loaded.as_deref(), Some(plan_bytes.as_slice()));

    // All 4 authenticated GCS calls must reuse the single cached metadata token.
    assert_eq!(
        metadata_hits.load(Ordering::SeqCst),
        1,
        "expected cached OAuth2 token to be fetched once across 4 GCS operations"
    );

    // Static Bearer token works cleanly on http(s):// endpoints too.
    let static_store = open_output_store_with_auth(
        Some(&gcs_base),
        dir.path(),
        Some("ya29.mock-gcs-token"),
        None,
    )
    .expect("static bearer store");
    let loaded_again = static_store
        .get_plan(plan_sha)
        .await
        .expect("get plan with static bearer token");
    assert_eq!(loaded_again.as_deref(), Some(plan_bytes.as_slice()));

    // Verify CLI flags for Wave 4A parse and redact secrets in Debug output.
    let ParsedArgs::Run(parsed) = parse_args([
        "--forge-url",
        "http://127.0.0.1:4000",
        "--pods-url",
        "http://127.0.0.1:5000",
        "--output-store-url",
        "gs://ci-artifacts/prefix",
        "--output-store-token",
        "very-secret-store-token",
        "--gcs-metadata-url",
        &metadata_url,
        "--listen-addr",
        "127.0.0.1:8080",
    ])
    .expect("parse Wave 4A flags") else {
        panic!("expected Run");
    };
    assert_eq!(
        parsed.output_store_token.as_deref(),
        Some("very-secret-store-token")
    );
    assert_eq!(
        parsed.gcs_metadata_url.as_deref(),
        Some(metadata_url.as_str())
    );
    assert_eq!(parsed.listen_addr.as_deref(), Some("127.0.0.1:8080"));
    let dbg = format!("{parsed:?}");
    assert!(!dbg.contains("very-secret-store-token"));
    assert!(dbg.contains("[REDACTED]"));
}

#[tokio::test]
async fn health_server_serves_healthz_readyz_and_status_across_lifecycle() {
    let pods_url = start_server(|req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => HttpResponse::json(
            200,
            json!({ "data": { "profiles": [{ "profileId": "gvisor-v1" }] } }),
        ),
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    })
    .await;
    let forge_url = start_server(|req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => {
            HttpResponse::json(201, json!({ "data": { "id": "runner-health-1" } }))
        }
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    })
    .await;

    let dir = TempDir::new("health");
    let cfg = base_runner_config(forge_url.clone(), pods_url.clone(), dir.path());
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None).unwrap();
    let mut runner = Runner::with_clients(cfg, forge, pods);

    let state = runner.state_handle();
    let server = HealthServer::bind("127.0.0.1:0", state.clone())
        .await
        .expect("bind health server");
    let base = format!("http://{}", server.local_addr());
    let http = reqwest::Client::new();

    // Before bootstrap: /healthz is 200, /readyz is 503.
    let hz = http.get(format!("{base}/healthz")).send().await.unwrap();
    assert_eq!(hz.status(), 200);
    let hz_body: Value = serde_json::from_str(&hz.text().await.unwrap()).unwrap();
    assert_eq!(hz_body["status"], "ok");

    let rz_before = http.get(format!("{base}/readyz")).send().await.unwrap();
    assert_eq!(rz_before.status(), 503);

    // After bootstrap: /readyz flips to 200 and /status reports healthy runner.
    runner.bootstrap().await.expect("bootstrap runner");
    let rz_ready = http.get(format!("{base}/readyz")).send().await.unwrap();
    assert_eq!(rz_ready.status(), 200);

    let st_resp = http.get(format!("{base}/status")).send().await.unwrap();
    assert_eq!(st_resp.status(), 200);
    let st_body: Value = serde_json::from_str(&st_resp.text().await.unwrap()).unwrap();
    assert_eq!(st_body["runnerId"], "runner-health-1");
    assert_eq!(st_body["sandboxProfileId"], "gvisor-v1");
    assert_eq!(st_body["healthy"], true);
    assert_eq!(st_body["draining"], false);
    assert_eq!(st_body["inFlightChecks"], 0);
    assert_eq!(st_body["processedChecks"], 0);

    // Once draining begins: /readyz returns 503 while /healthz stays 200.
    state.set_draining(true);
    let rz_draining = http.get(format!("{base}/readyz")).send().await.unwrap();
    assert_eq!(rz_draining.status(), 503);
    let rz_body: Value = serde_json::from_str(&rz_draining.text().await.unwrap()).unwrap();
    assert_eq!(rz_body["draining"], true);

    let hz_still = http.get(format!("{base}/healthz")).send().await.unwrap();
    assert_eq!(hz_still.status(), 200);

    server.shutdown().await;
}

#[derive(Default)]
struct DrainTestState {
    queue: VecDeque<Value>,
    claimed_ids: Vec<String>,
    reported_ids: Vec<String>,
    deleted_pods: Vec<String>,
    exec_polls: usize,
    exec_seq: usize,
    in_flight_tx: Option<oneshot::Sender<()>>,
}

async fn start_drain_pods_server(
    state: Arc<Mutex<DrainTestState>>,
    task_file_bytes: Vec<u8>,
) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "drain-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                HttpResponse::json(201, json!({ "data": { "podId": "pod-drain-1" } }))
            }
            ("GET", "/api/v1/pods/pod-drain-1") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "podId": "pod-drain-1",
                        "state": "running",
                        "runtimeEpoch": 1,
                        "readiness": { "commands_ready": true }
                    }
                }),
            ),
            ("DELETE", "/api/v1/pods/pod-drain-1") => {
                st.deleted_pods.push("pod-drain-1".into());
                HttpResponse::json(200, json!({ "data": { "terminated": true } }))
            }
            ("GET", p) if p.contains("/files?") => HttpResponse::json(
                200,
                json!({ "data": { "contentBase64": BASE64.encode(&task_file_bytes) } }),
            ),
            ("POST", p) if p.ends_with("/executions") => {
                st.exec_seq += 1;
                let id = format!("exec-d-{}", st.exec_seq);
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                HttpResponse::bytes(200, "text/event-stream", Vec::new())
            }
            ("GET", p) if p.contains("/executions/") => {
                // Keep the task execution (exec-d-2) running for several polls so the
                // test can trigger shutdown while check 1 is actively in flight.
                if p.ends_with("exec-d-2") {
                    st.exec_polls += 1;
                    if st.exec_polls == 1 {
                        if let Some(tx) = st.in_flight_tx.take() {
                            let _ = tx.send(());
                        }
                    }
                    if st.exec_polls < 8 {
                        return HttpResponse::json(
                            200,
                            json!({ "data": { "id": "exec-d-2", "state": "running" } }),
                        );
                    }
                }
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "id": "exec-d",
                            "state": "exited",
                            "exitCode": 0,
                            "attestation": { "jwt": "signed.jwt" }
                        }
                    }),
                )
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

async fn start_drain_forge_server(state: Arc<Mutex<DrainTestState>>) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-drain" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.queue.pop_front().unwrap_or(Value::Null);
                if let Some(id) = next
                    .get("check")
                    .and_then(|c| c.get("id"))
                    .and_then(Value::as_str)
                {
                    st.claimed_ids.push(id.to_string());
                }
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.starts_with("/api/checks/") && p.ends_with("/report") => {
                let id = p
                    .trim_start_matches("/api/checks/")
                    .trim_end_matches("/report")
                    .to_string();
                st.reported_ids.push(id);
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

#[tokio::test]
async fn graceful_shutdown_drains_in_flight_check_and_stops_claiming_new_checks() {
    let img = "sha256:6666666666666666666666666666666666666666666666666666666666666666";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "work": { "run": ["echo", "work"], "hermetic": true, "image": img, "platform": "linux/amd64" }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file).unwrap();
    let sha = "abcdef0123456789abcdef0123456789abcdef01";

    let (in_flight_tx, in_flight_rx) = oneshot::channel();
    let shared = Arc::new(Mutex::new(DrainTestState {
        in_flight_tx: Some(in_flight_tx),
        ..Default::default()
    }));
    {
        let mut st = shared.lock().unwrap();
        for id in ["chk-drain-1", "chk-drain-2"] {
            st.queue.push_back(json!({
                "check": { "id": id, "name": "work", "pipelineRunId": "run-d", "sha": sha },
                "repository": "acme/drain",
                "gitCloneUrl": "https://example.invalid/repo.git",
                "sha": sha,
                "imageDigest": img,
                "platform": "linux/amd64",
                "uses": [],
                "cores": 1,
                "memoryGb": 1,
                "timeoutSeconds": 60,
                "leaseToken": format!("lease-{id}")
            }));
        }
    }

    let pods_url = start_drain_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_drain_forge_server(Arc::clone(&shared)).await;

    let dir = TempDir::new("drain");
    let cfg = base_runner_config(forge_url.clone(), pods_url.clone(), dir.path());
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(15));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let state = runner.state_handle();

    let (shutdown_tx, shutdown_rx) = oneshot::channel::<()>();
    let runner_task = tokio::spawn(async move {
        runner
            .run_until_shutdown(async move {
                let _ = shutdown_rx.await;
            })
            .await
    });

    // Wait until chk-drain-1 is actively executing, then trigger graceful shutdown.
    in_flight_rx.await.expect("chk-drain-1 entered execution");
    assert_eq!(state.snapshot().in_flight_checks, 1);
    shutdown_tx.send(()).expect("send shutdown");

    let processed = runner_task
        .await
        .expect("runner join")
        .expect("runner drained cleanly");
    assert_eq!(processed, 1);
    assert!(state.snapshot().draining);
    assert_eq!(state.snapshot().in_flight_checks, 0);
    assert_eq!(state.snapshot().processed_checks, 1);

    let st = shared.lock().unwrap();
    assert_eq!(st.claimed_ids, vec!["chk-drain-1"]);
    assert_eq!(st.reported_ids, vec!["chk-drain-1"]);
    assert_eq!(st.deleted_pods, vec!["pod-drain-1"]);
    assert_eq!(st.queue.len(), 1, "chk-drain-2 must remain unclaimed");
}

#[tokio::test]
async fn pods_client_retries_transient_503_on_get_pod_get_execution_and_delete_pod() {
    #[derive(Default)]
    struct FlakyCounts {
        get_pod: usize,
        get_exec: usize,
        delete_pod: usize,
        not_found: usize,
    }
    let counts = Arc::new(Mutex::new(FlakyCounts::default()));
    let c = Arc::clone(&counts);
    let pods_url = start_server(move |req| {
        let mut st = c.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/pods/pod-flaky") => {
                st.get_pod += 1;
                if st.get_pod <= 2 {
                    return HttpResponse::json(503, json!({ "error": "control plane failover" }));
                }
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "id": "pod-flaky",
                            "state": "running",
                            "runtimeEpoch": 3,
                            "readiness": { "commands_ready": true }
                        }
                    }),
                )
            }
            ("GET", "/api/v1/pods/pod-missing") => {
                st.not_found += 1;
                HttpResponse::json(404, json!({ "error": "pod not found" }))
            }
            ("GET", "/api/v1/pods/pod-flaky/executions/exec-1") => {
                st.get_exec += 1;
                if st.get_exec <= 2 {
                    return HttpResponse::json(503, json!({ "error": "database reconnecting" }));
                }
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "id": "exec-1",
                            "state": "exited",
                            "exitCode": 0
                        }
                    }),
                )
            }
            ("DELETE", "/api/v1/pods/pod-flaky") => {
                st.delete_pod += 1;
                if st.delete_pod <= 2 {
                    return HttpResponse::json(502, json!({ "error": "bad gateway" }));
                }
                HttpResponse::json(200, json!({ "data": { "terminated": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await;

    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_retry_delays(vec![
            Duration::from_millis(5),
            Duration::from_millis(5),
            Duration::from_millis(5),
        ]);

    let pod = pods
        .get_pod("pod-flaky")
        .await
        .expect("get_pod succeeds after 2x 503");
    assert_eq!(pod.state, "running");
    assert_eq!(pod.runtime_epoch, Some(3));

    let exec = pods
        .get_execution("pod-flaky", "exec-1")
        .await
        .expect("get_execution succeeds after 2x 503");
    assert_eq!(exec.state, "exited");
    assert_eq!(exec.exit_code, Some(0));

    pods.delete_pod("pod-flaky")
        .await
        .expect("delete_pod succeeds after 2x 502");

    // Non-transient 404 fails immediately without retrying.
    let err = pods.get_pod("pod-missing").await.unwrap_err();
    assert!(err.to_string().contains("404"));

    let final_counts = counts.lock().unwrap();
    assert_eq!(final_counts.get_pod, 3);
    assert_eq!(final_counts.get_exec, 3);
    assert_eq!(final_counts.delete_pod, 3);
    assert_eq!(final_counts.not_found, 1);
}
