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
    open_output_store_with_auth, parse_args, sha256_file, ExecutorMode, ForgeClient, GitMode,
    HealthServer, HttpObjectStore, OutputStore, ParsedArgs, PodsClient, Runner, RunnerConfig,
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

async fn write_http_response(stream: &mut tokio::net::TcpStream, resp: HttpResponse) {
    let reason = match resp.status {
        200 => "OK",
        201 => "Created",
        202 => "Accepted",
        403 => "Forbidden",
        404 => "Not Found",
        502 => "Bad Gateway",
        503 => "Service Unavailable",
        _ => "Error",
    };
    let head = format!(
        "HTTP/1.1 {} {}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        resp.status,
        reason,
        resp.content_type,
        resp.body.len()
    );
    let _ = stream.write_all(head.as_bytes()).await;
    let _ = stream.write_all(&resp.body).await;
    let _ = stream.shutdown().await;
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
                if resp.status == 0 {
                    // Simulate losing the response after the server received the request.
                    return;
                }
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
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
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
    runner_beats: usize,
    queue: VecDeque<Value>,
    claimed_ids: Vec<String>,
    poll_failure: Option<u16>,
    hold_for_poll: bool,
    resumed: Option<oneshot::Sender<()>>,
    reported_ids: Vec<String>,
    report_retry: Option<u16>,
    report_bodies: Vec<Value>,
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
                    if st.exec_polls < 8 || st.hold_for_poll {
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
            ("POST", "/api/runners/r-drain/heartbeat") => {
                st.runner_beats += 1;
                HttpResponse::json(200, json!({ "data": { "id": "r-drain" } }))
            }
            ("POST", "/api/runners/claim") => {
                if !st.claimed_ids.is_empty() {
                    if let Some(status) = st.poll_failure.take() {
                        return HttpResponse::json(status, json!({"error":"unavailable"}));
                    }
                    if let Some(tx) = st.resumed.take() {
                        let _ = tx.send(());
                        return HttpResponse::json(200, json!({"data":null}));
                    }
                }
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
                st.report_bodies
                    .push(serde_json::from_slice(&req.body).unwrap());
                if let Some(status) = st.report_retry {
                    if st.report_bodies.len() == 1 {
                        return HttpResponse::json(0, Value::Null);
                    }
                    if status != 200 {
                        return HttpResponse::json(status, json!({"error":"stale token"}));
                    }
                }
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

#[tokio::test]
async fn renews_presence_during_stalled_claim_and_cancels_pending_beat_on_exit() {
    async fn receive(listener: &TcpListener, path: &str) -> tokio::net::TcpStream {
        let (mut socket, _) = listener.accept().await.unwrap();
        let request = read_http_request(&mut socket).await.unwrap();
        assert_eq!(request.method, "POST");
        assert_eq!(request.path, path);
        socket
    }

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let forge = format!("http://{}", listener.local_addr().unwrap());
    let pods = start_drain_pods_server(Default::default(), Vec::new()).await;
    let dir = TempDir::new("stalled-claim");
    let mut runner = Runner::new(base_runner_config(forge, pods, dir.path()))
        .unwrap()
        .with_runner_heartbeat_interval(Duration::from_millis(50));
    let state = runner.state_handle();
    let (shutdown, signal) = oneshot::channel();
    let worker = tokio::spawn(async move {
        runner
            .run_until_shutdown(async { signal.await.unwrap() })
            .await
    });
    tokio::time::timeout(Duration::from_secs(5), async {
        let mut registration = receive(&listener, "/api/runners/register").await;
        let registered = || HttpResponse::json(200, json!({"data":{"id":"stalled"}}));
        write_http_response(&mut registration, registered()).await;
        let mut claim = receive(&listener, "/api/runners/claim").await;
        let path = "/api/runners/stalled/heartbeat";
        let mut first = receive(&listener, path).await;
        write_http_response(&mut first, HttpResponse::json(503, json!({"error":"busy"}))).await;
        let mut retry = receive(&listener, path).await;
        write_http_response(&mut retry, registered()).await;
        shutdown.send(()).unwrap();
        while state.is_ready() {
            tokio::task::yield_now().await;
        }
        // Draining remains live until the pending claim has an outcome. An
        // unanswered heartbeat cannot delay that outcome or survive the pool.
        let mut pending = receive(&listener, path).await;
        write_http_response(&mut claim, HttpResponse::json(200, json!({"data":null}))).await;
        assert_eq!(worker.await.unwrap().unwrap(), 0);
        assert_eq!(pending.read(&mut [0]).await.unwrap(), 0);
        assert!(
            tokio::time::timeout(Duration::from_millis(120), listener.accept())
                .await
                .is_err()
        );
    })
    .await
    .expect("runner stuck waiting for a claim or heartbeat");
}

#[tokio::test]
async fn graceful_shutdown_drains_in_flight_check_and_stops_claiming_new_checks() {
    run_drain_case(None, None).await;
}

#[tokio::test]
async fn transient_claim_error_resumes_polling_before_other_work_finishes() {
    for failure in [0, 429, 503] {
        run_drain_case(Some(failure), None).await;
    }
}

#[tokio::test]
async fn lost_report_response_replays_only_the_original_result() {
    // The forge may have committed the first report and fenced the token.
    for replay_status in [200, 409] {
        run_drain_case(None, Some(replay_status)).await;
    }
}

#[tokio::test]
async fn permanent_claim_errors_and_once_fail_without_retry() {
    for (status, once) in [(403, false), (503, true)] {
        let calls = Arc::new(AtomicUsize::new(0));
        let probe = Arc::clone(&calls);
        let url = start_server(move |req| match req.path.as_str() {
            "/api/runners/register" => HttpResponse::json(201, json!({"data":{"id":"runner"}})),
            "/api/runners/claim" => {
                probe.fetch_add(1, Ordering::SeqCst);
                HttpResponse::json(status, json!({"error":"claim failed"}))
            }
            _ => HttpResponse::json(404, Value::Null),
        })
        .await;
        let pods_url = start_drain_pods_server(Default::default(), Vec::new()).await;
        let dir = TempDir::new("permanent");
        let mut config = base_runner_config(url.clone(), pods_url.clone(), dir.path());
        config.once = once;
        let mut runner = Runner::with_clients(
            config,
            ForgeClient::new(url, None).unwrap(),
            PodsClient::new(pods_url, None).unwrap(),
        );
        let err = tokio::time::timeout(Duration::from_secs(4), runner.run())
            .await
            .unwrap()
            .unwrap_err();
        assert!(
            matches!(err, superschematic_tasks_runner::Error::Http{status: actual,..} if actual==status)
        );
        assert_eq!(calls.load(Ordering::SeqCst), 1);
    }
}

async fn run_drain_case(poll_failure: Option<u16>, report_retry: Option<u16>) {
    let interrupt = poll_failure.is_some();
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
    let (resumed_tx, resumed_rx) = oneshot::channel();
    let shared = Arc::new(Mutex::new(DrainTestState {
        poll_failure,
        report_retry,
        hold_for_poll: true,
        resumed: interrupt.then_some(resumed_tx),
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
    let mut cfg = base_runner_config(forge_url.clone(), pods_url.clone(), dir.path());
    if interrupt {
        cfg.max_concurrency = 2;
        shared.lock().unwrap().queue.pop_back();
    }
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(15));
    let mut runner = Runner::with_clients(cfg, forge, pods)
        .with_runner_heartbeat_interval(Duration::from_millis(30));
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
    if interrupt {
        tokio::time::timeout(Duration::from_secs(5), resumed_rx)
            .await
            .expect("claim poll should recover")
            .unwrap();
    }
    assert_eq!(state.snapshot().in_flight_checks, 1);
    shutdown_tx.send(()).expect("send shutdown");
    tokio::time::timeout(Duration::from_secs(3), async {
        while !state.snapshot().draining {
            tokio::task::yield_now().await;
        }
        let before = shared.lock().unwrap().runner_beats;
        while shared.lock().unwrap().runner_beats == before {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    })
    .await
    .expect("runner must renew presence during drain");
    shared.lock().unwrap().hold_for_poll = false;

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
    assert_eq!(
        st.reported_ids,
        vec!["chk-drain-1"; if report_retry.is_some() { 2 } else { 1 }]
    );
    assert_eq!(st.report_bodies[0]["result"], "passed");
    assert!(st.report_bodies.iter().all(|b| b == &st.report_bodies[0]));
    assert_eq!(st.deleted_pods, vec!["pod-drain-1"]);
    assert_eq!(
        st.queue.len(),
        usize::from(!interrupt),
        "no further checks should be claimed"
    );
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

#[tokio::test]
async fn transfer_upload_retries_transient_503_and_succeeds_with_exact_sha256() {
    #[derive(Default)]
    struct UploadState {
        create_calls: usize,
        put_calls: usize,
        complete_calls: usize,
        uploaded: Vec<u8>,
        completed_sha: Option<String>,
    }
    let state = Arc::new(Mutex::new(UploadState::default()));
    let st_srv = Arc::clone(&state);

    let pods_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/v1/pods/pod-up/transfers") => {
                st.create_calls += 1;
                HttpResponse::json(
                    201,
                    json!({
                        "data": {
                            "id": "tr-up-1",
                            "podId": "pod-up",
                            "direction": "upload",
                            "workspacePath": ".repo.bundle",
                            "state": "pending",
                            "contentPath": "/api/v1/pods/pod-up/transfers/tr-up-1/content"
                        }
                    }),
                )
            }
            ("PUT", "/api/v1/pods/pod-up/transfers/tr-up-1/content") => {
                st.put_calls += 1;
                if st.put_calls == 1 {
                    return HttpResponse::json(503, json!({ "error": "upstream overloaded" }));
                }
                st.uploaded = req.body;
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", "/api/v1/pods/pod-up/transfers/tr-up-1/complete") => {
                st.complete_calls += 1;
                let parsed: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                st.completed_sha = parsed["actualSha256"].as_str().map(str::to_string);
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "id": "tr-up-1",
                            "podId": "pod-up",
                            "direction": "upload",
                            "workspacePath": ".repo.bundle",
                            "state": "completed"
                        }
                    }),
                )
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await;

    let dir = TempDir::new("upload-retry");
    let src = dir.path().join("bundle.bin");
    let payload: Vec<u8> = (0..8192u32).map(|i| (i % 251) as u8).collect();
    fs::write(&src, &payload).unwrap();
    let (expected_sha, _) = sha256_file(&src).await.unwrap();

    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_retry_delays(vec![Duration::from_millis(5), Duration::from_millis(5)]);

    let got_sha = pods
        .upload_file_from_path("pod-up", ".repo.bundle", &src, Some("0600"), 128)
        .await
        .expect("upload succeeds after transient 503");
    assert_eq!(got_sha, expected_sha);

    let st = state.lock().unwrap();
    assert_eq!(st.create_calls, 1);
    assert_eq!(st.put_calls, 2, "expected 1 failed 503 + 1 retried PUT");
    assert_eq!(st.complete_calls, 1);
    assert_eq!(st.uploaded, payload);
    assert_eq!(st.completed_sha.as_deref(), Some(expected_sha.as_str()));
}

#[tokio::test]
async fn transfer_download_retries_transient_502_and_midstream_drop_cleanly() {
    let payload: Vec<u8> = (0..16_384u32).map(|i| ((i * 7) % 251) as u8).collect();
    let dir = TempDir::new("download-retry");
    let ref_file = dir.path().join("ref.bin");
    fs::write(&ref_file, &payload).unwrap();
    let (expected_sha, expected_len) = sha256_file(&ref_file).await.unwrap();

    // Custom raw TCP server so attempt 1 returns 502, attempt 2 truncates the
    // TCP connection mid-body, and attempt 3 delivers the complete payload.
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
    let addr = listener.local_addr().unwrap();
    let get_calls = Arc::new(AtomicUsize::new(0));
    let complete_calls = Arc::new(AtomicUsize::new(0));
    let get_calls_srv = Arc::clone(&get_calls);
    let complete_calls_srv = Arc::clone(&complete_calls);
    let payload_srv = payload.clone();
    let sha_srv = expected_sha.clone();

    tokio::spawn(async move {
        loop {
            let Ok((mut stream, _)) = listener.accept().await else {
                break;
            };
            let get_c = Arc::clone(&get_calls_srv);
            let comp_c = Arc::clone(&complete_calls_srv);
            let body_full = payload_srv.clone();
            let sha = sha_srv.clone();
            tokio::spawn(async move {
                let Some(req) = read_http_request(&mut stream).await else {
                    return;
                };
                match (req.method.as_str(), req.path.as_str()) {
                    ("POST", "/api/v1/pods/pod-dl/transfers") => {
                        let resp = HttpResponse::json(
                            201,
                            json!({
                                "data": {
                                    "id": "tr-dl-1",
                                    "podId": "pod-dl",
                                    "direction": "download",
                                    "workspacePath": "dist/out.tar.gz",
                                    "state": "pending",
                                    "expectedSha256": sha
                                }
                            }),
                        );
                        write_http_response(&mut stream, resp).await;
                    }
                    ("GET", "/api/v1/pods/pod-dl/transfers/tr-dl-1/content") => {
                        let attempt = get_c.fetch_add(1, Ordering::SeqCst) + 1;
                        if attempt == 1 {
                            let after = httpdate::fmt_http_date(
                                std::time::SystemTime::now() + Duration::from_secs(2),
                            );
                            let response = format!(
                                "HTTP/1.1 502 Bad Gateway\r\nRetry-After: {after}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                            );
                            stream.write_all(response.as_bytes()).await.unwrap();
                        } else if attempt == 2 {
                            // Declare full Content-Length, send only half, then close connection.
                            let head = format!(
                                "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                                body_full.len()
                            );
                            let _ = stream.write_all(head.as_bytes()).await;
                            let _ = stream.write_all(&body_full[..body_full.len() / 2]).await;
                            let _ = stream.shutdown().await;
                        } else {
                            let resp =
                                HttpResponse::bytes(200, "application/octet-stream", body_full);
                            write_http_response(&mut stream, resp).await;
                        }
                    }
                    ("POST", "/api/v1/pods/pod-dl/transfers/tr-dl-1/complete") => {
                        comp_c.fetch_add(1, Ordering::SeqCst);
                        let resp = HttpResponse::json(
                            200,
                            json!({
                                "data": {
                                    "id": "tr-dl-1",
                                    "podId": "pod-dl",
                                    "direction": "download",
                                    "workspacePath": "dist/out.tar.gz",
                                    "state": "completed"
                                }
                            }),
                        );
                        write_http_response(&mut stream, resp).await;
                    }
                    _ => {
                        let resp = HttpResponse::json(404, json!({ "error": "not found" }));
                        write_http_response(&mut stream, resp).await;
                    }
                }
            });
        }
    });

    let pods_url = format!("http://{addr}");
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_retry_delays(vec![
            Duration::from_millis(5),
            Duration::from_millis(5),
            Duration::from_millis(5),
        ]);

    let dest = dir.path().join("downloaded.bin");
    let started = std::time::Instant::now();
    let (got_sha, got_len) = pods
        .download_file_to_path("pod-dl", "dist/out.tar.gz", &dest, None, 128)
        .await
        .expect("download succeeds after 502 and mid-stream drop");
    // HTTP dates have second precision, so rounding down leaves at least one second.
    assert!(started.elapsed() >= Duration::from_secs(1));
    assert_eq!(got_sha, expected_sha);
    assert_eq!(got_len, expected_len);
    assert_eq!(fs::read(&dest).unwrap(), payload);
    assert_eq!(get_calls.load(Ordering::SeqCst), 3);
    assert_eq!(complete_calls.load(Ordering::SeqCst), 1);
}

#[tokio::test]
async fn transfer_non_transient_403_fails_immediately_without_retry() {
    let put_calls = Arc::new(AtomicUsize::new(0));
    let get_calls = Arc::new(AtomicUsize::new(0));
    let put_srv = Arc::clone(&put_calls);
    let get_srv = Arc::clone(&get_calls);

    let pods_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/v1/pods/pod-403/transfers") => {
            let parsed: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
            let dir = parsed["direction"].as_str().unwrap_or("upload");
            HttpResponse::json(
                201,
                json!({
                    "data": {
                        "id": format!("tr-403-{dir}"),
                        "podId": "pod-403",
                        "direction": dir,
                        "workspacePath": "file.bin",
                        "state": "pending"
                    }
                }),
            )
        }
        ("PUT", "/api/v1/pods/pod-403/transfers/tr-403-upload/content") => {
            put_srv.fetch_add(1, Ordering::SeqCst);
            HttpResponse::json(403, json!({ "error": "forbidden" }))
        }
        ("GET", "/api/v1/pods/pod-403/transfers/tr-403-download/content") => {
            get_srv.fetch_add(1, Ordering::SeqCst);
            HttpResponse::json(403, json!({ "error": "forbidden" }))
        }
        _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
    })
    .await;

    let dir = TempDir::new("transfer-403");
    let src = dir.path().join("src.bin");
    fs::write(&src, vec![42u8; 512]).unwrap();
    let dst = dir.path().join("dst.bin");

    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_retry_delays(vec![
            Duration::from_millis(5),
            Duration::from_millis(5),
            Duration::from_millis(5),
        ]);

    let up_err = pods
        .upload_file_from_path("pod-403", "file.bin", &src, None, 128)
        .await
        .unwrap_err();
    assert!(up_err.to_string().contains("403"), "err={up_err}");
    assert_eq!(
        put_calls.load(Ordering::SeqCst),
        1,
        "403 upload must not retry"
    );

    let dl_err = pods
        .download_file_to_path("pod-403", "file.bin", &dst, None, 128)
        .await
        .unwrap_err();
    assert!(dl_err.to_string().contains("403"), "err={dl_err}");
    assert_eq!(
        get_calls.load(Ordering::SeqCst),
        1,
        "403 download must not retry"
    );
}

#[tokio::test]
async fn transfer_upload_does_not_arm_download_read_timeout() {
    let dir = TempDir::new("upload-no-read-timeout");
    let src = dir.path().join("slow-upload.bin");
    let payload = vec![0xABu8; 2048];
    fs::write(&src, &payload).unwrap();
    let (expected_sha, _) = sha256_file(&src).await.unwrap();

    // Server delays 450ms before sending response headers on both PUT and GET.
    // With download read_timeout set to 200ms, streaming PUT must succeed
    // (proving read_timeout is NOT armed on uploads), while stalled GET must
    // time out and report the timeout cause clearly.
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
    let addr = listener.local_addr().unwrap();
    let uploaded = Arc::new(Mutex::new(Vec::new()));
    let uploaded_srv = Arc::clone(&uploaded);

    tokio::spawn(async move {
        loop {
            let Ok((mut stream, _)) = listener.accept().await else {
                break;
            };
            let up = Arc::clone(&uploaded_srv);
            tokio::spawn(async move {
                let Some(req) = read_http_request(&mut stream).await else {
                    return;
                };
                match (req.method.as_str(), req.path.as_str()) {
                    ("POST", "/api/v1/pods/pod-slow/transfers") => {
                        let parsed: Value =
                            serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                        let dir = parsed["direction"].as_str().unwrap_or("upload");
                        let resp = HttpResponse::json(
                            201,
                            json!({
                                "data": {
                                    "id": format!("tr-slow-{dir}"),
                                    "podId": "pod-slow",
                                    "direction": dir,
                                    "workspacePath": "slow.bin",
                                    "state": "pending"
                                }
                            }),
                        );
                        write_http_response(&mut stream, resp).await;
                    }
                    ("PUT", "/api/v1/pods/pod-slow/transfers/tr-slow-upload/content") => {
                        tokio::time::sleep(Duration::from_millis(450)).await;
                        *up.lock().unwrap() = req.body;
                        let resp = HttpResponse::json(200, json!({ "data": { "ok": true } }));
                        write_http_response(&mut stream, resp).await;
                    }
                    ("POST", "/api/v1/pods/pod-slow/transfers/tr-slow-upload/complete") => {
                        let resp = HttpResponse::json(
                            200,
                            json!({
                                "data": {
                                    "id": "tr-slow-upload",
                                    "podId": "pod-slow",
                                    "direction": "upload",
                                    "workspacePath": "slow.bin",
                                    "state": "completed"
                                }
                            }),
                        );
                        write_http_response(&mut stream, resp).await;
                    }
                    ("GET", "/api/v1/pods/pod-slow/transfers/tr-slow-download/content") => {
                        tokio::time::sleep(Duration::from_millis(450)).await;
                        let resp = HttpResponse::bytes(
                            200,
                            "application/octet-stream",
                            b"late-bytes".to_vec(),
                        );
                        write_http_response(&mut stream, resp).await;
                    }
                    _ => {
                        let resp = HttpResponse::json(404, json!({ "error": "not found" }));
                        write_http_response(&mut stream, resp).await;
                    }
                }
            });
        }
    });

    let pods_url = format!("http://{addr}");
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_download_read_timeout(Duration::from_millis(200))
        .unwrap()
        .with_retry_delays(Vec::new());

    let got_sha = pods
        .upload_file_from_path("pod-slow", "slow.bin", &src, None, 128)
        .await
        .expect("streaming PUT must not hit download read_timeout");
    assert_eq!(got_sha, expected_sha);
    assert_eq!(*uploaded.lock().unwrap(), payload);

    let dst = dir.path().join("slow-download.bin");
    let dl_err = pods
        .download_file_to_path("pod-slow", "slow.bin", &dst, None, 128)
        .await
        .unwrap_err();
    let msg = dl_err.to_string().to_ascii_lowercase();
    assert!(
        msg.contains("timeout") || msg.contains("timed out"),
        "expected timeout diagnostic on stalled download, got: {dl_err}"
    );
}

async fn next_request(listener: &TcpListener) -> (tokio::net::TcpStream, HttpRequest) {
    tokio::time::timeout(Duration::from_secs(12), async {
        let (mut conn, _) = listener.accept().await.unwrap();
        let request = read_http_request(&mut conn).await.unwrap();
        (conn, request)
    })
    .await
    .expect("timed out waiting for a request")
}

#[tokio::test]
async fn persistent_rate_limit_has_one_bounded_retry_budget() {
    let count = Arc::new(AtomicUsize::new(0));
    let seen = Arc::clone(&count);
    let url = start_server(move |req| {
        assert_eq!(req.path, "/api/v1/pods/pod/transfers");
        seen.fetch_add(1, Ordering::SeqCst);
        HttpResponse::json(429, json!({"error":"busy"}))
    })
    .await;
    let pods = PodsClient::new(url, None).unwrap();
    let dir = TempDir::new("throttle-budget");
    let src = dir.path().join("upload");
    fs::write(&src, b"payload").unwrap();
    let result = tokio::time::timeout(
        Duration::from_secs(12),
        pods.upload_file_from_path("pod", "x", &src, None, 0),
    )
    .await
    .unwrap();
    assert!(matches!(
        result,
        Err(superschematic_tasks_runner::Error::Http { status: 429, .. })
    ));
    assert_eq!(
        count.load(Ordering::SeqCst),
        7,
        "one initial request and six retries"
    );
}

#[tokio::test]
async fn file_write_cooldown_survives_cancellation_and_does_not_block_reads() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let pods = PodsClient::new(format!("http://{}", listener.local_addr().unwrap()), None)
        .unwrap()
        .with_retry_delays(vec![Duration::from_millis(5)]);
    let first = pods.clone();
    let writer = tokio::spawn(async move { first.put_file("pod", "x", b"one", None).await });
    let (mut conn, req) = next_request(&listener).await;
    assert_eq!(req.method, "PUT");
    let rejected_at = std::time::Instant::now();
    conn.write_all(b"HTTP/1.1 429 Too Many Requests\r\nRetry-After: 2\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").await.unwrap();
    conn.shutdown().await.unwrap();

    // A different operation can finish while this write waits. A server
    // error on this read can be retried, unlike an ambiguous write.
    let other = pods.clone();
    let reader = tokio::spawn(async move { other.get_file("pod", "x").await });
    for status in [503, 200] {
        let (mut conn, req) = next_request(&listener).await;
        assert_eq!(req.method, "GET");
        write_http_response(
            &mut conn,
            HttpResponse::json(
                status,
                json!({
                    "data": {"contentBase64": BASE64.encode(b"old")}
                }),
            ),
        )
        .await;
    }
    assert_eq!(reader.await.unwrap().unwrap(), b"old");
    writer.abort();
    assert!(writer.await.unwrap_err().is_cancelled());

    let second = tokio::spawn(async move { pods.put_file("pod", "x", b"two", None).await });
    let (conn, req) = next_request(&listener).await;
    assert_eq!(req.method, "PUT");
    assert!(rejected_at.elapsed() >= Duration::from_secs(2));
    // A dropped reply may mean the server already applied the write.
    drop(conn);
    tokio::select! {
        result = second => assert!(result.unwrap().is_err()),
        _ = listener.accept() => panic!("repeated an unconfirmed write"),
    }
}

#[tokio::test]
async fn transfer_reuses_key_and_body_on_429_and_a_lost_reply() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let pods = PodsClient::new(format!("http://{}", listener.local_addr().unwrap()), None)
        .unwrap()
        .with_retry_delays(vec![Duration::from_millis(5); 3]);
    let dir = TempDir::new("transfer-throttled");
    let src = dir.path().join("upload");
    fs::write(&src, b"payload").unwrap();
    let task =
        tokio::spawn(async move { pods.upload_file_from_path("pod", "x", &src, None, 0).await });
    let mut expected = None;
    for attempt in 0..3 {
        let (mut conn, req) = next_request(&listener).await;
        assert_eq!(req.path, "/api/v1/pods/pod/transfers");
        let key = req.headers["idempotency-key"].clone();
        assert!(!key.is_empty());
        let request = (key, req.body);
        assert_eq!(&request, expected.get_or_insert(request.clone()));
        match attempt {
            0 => {
                conn.write_all(b"HTTP/1.1 429 Too Many Requests\r\nRetry-After: 1\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").await.unwrap();
            }
            1 => drop(conn),
            _ => {
                write_http_response(
                    &mut conn,
                    HttpResponse::json(
                        201,
                        json!({
                            "data": {"id":"tr","direction":"upload","state":"completed"}
                        }),
                    ),
                )
                .await
            }
        }
    }
    assert_eq!(task.await.unwrap().unwrap(), hex_sha256(b"payload"));
}

#[tokio::test]
async fn execution_log_read_restarts_only_at_the_last_complete_cursor() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let pods = PodsClient::new(format!("http://{}", listener.local_addr().unwrap()), None)
        .unwrap()
        .with_retry_delays(vec![Duration::from_millis(5)]);
    let task =
        tokio::spawn(async move { pods.read_execution_events_since("pod", "exec", 7).await });
    for attempt in 0..2 {
        let (mut conn, req) = next_request(&listener).await;
        assert_eq!(req.method, "GET");
        assert_eq!(req.path, "/api/v1/pods/pod/executions/exec/events?cursor=7");
        if attempt == 0 {
            conn.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nX-Last-Event-Seq: 9\r\nContent-Length: 500\r\nConnection: close\r\n\r\nid: 8\ndata: partial").await.unwrap();
        } else {
            write_http_response(
                &mut conn,
                HttpResponse::bytes(
                    200,
                    "text/event-stream",
                    b"id: 8\ndata: complete\n\nid: 9\ndata: tail\n\n".to_vec(),
                ),
            )
            .await;
        }
    }
    assert_eq!(task.await.unwrap().unwrap(), ("complete\ntail\n".into(), 9));
}

fn pod_input() -> superschematic_tasks_runner::pods::CreatePodInput {
    serde_json::from_value(json!({"templateId":"tpl-1","labels":{"check":"schema"}})).unwrap()
}

// Reserve a port without listening. The first TCP connection is refused,
// but no other process can bind the port while this test waits for retry.
fn unavailable_pods() -> (tokio::net::TcpSocket, PodsClient) {
    let socket = tokio::net::TcpSocket::new_v4().unwrap();
    socket.bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let pods = PodsClient::new(format!("http://{}", socket.local_addr().unwrap()), None).unwrap();
    (socket, pods)
}

#[tokio::test]
async fn provision_retries_refusal_then_obeys_sdk_retry_after_with_same_body_key_and_trace() {
    let (socket, pods) = unavailable_pods();
    let start = std::time::Instant::now();
    let mut task = tokio::spawn(async move {
        pods.create_pod_with_trace("check-42", pod_input(), Some("trace-42"))
            .await
    });
    assert!(tokio::time::timeout(Duration::from_millis(150), &mut task)
        .await
        .is_err());
    let listener = socket.listen(4).unwrap();
    let (mut conn, first) = next_request(&listener).await;
    assert!(start.elapsed() >= Duration::from_millis(500));
    assert_eq!(first.method, "POST");
    assert_eq!(first.path, "/api/v1/pods");
    assert_eq!(first.headers["idempotency-key"], "check-42");
    assert_eq!(first.headers["traceparent"], "trace-42");

    let limited = std::time::Instant::now();
    conn.write_all(b"HTTP/1.1 429 Too Many Requests\r\nRetry-After: 1\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").await.unwrap();
    drop(conn);
    let (mut conn, second) = next_request(&listener).await;
    assert!(limited.elapsed() >= Duration::from_secs(1));
    assert_eq!(second.body, first.body);
    assert_eq!(second.headers["idempotency-key"], "check-42");
    assert_eq!(second.headers["traceparent"], "trace-42");
    write_http_response(
        &mut conn,
        HttpResponse::json(201, json!({"data":{"podId":"pod-42"}})),
    )
    .await;
    assert_eq!(task.await.unwrap().unwrap(), "pod-42");
}

#[tokio::test]
async fn submissions_never_replay_ambiguous_failure_or_follow_redirect() {
    for endpoint in [
        "/api/v1/pods",
        "/api/v1/pods/pod/executions",
        "/api/v1/pods/pod/files",
    ] {
        for status in [None, Some(408), Some(409), Some(503), Some(307)] {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            let addr = listener.local_addr().unwrap();
            let pods = PodsClient::new(format!("http://{addr}"), None).unwrap();
            let task = tokio::spawn(async move {
                match endpoint {
                    "/api/v1/pods" => pods.create_pod("check-x", pod_input()).await.map(drop),
                    "/api/v1/pods/pod/executions" => pods
                        .start_execution(
                            "pod",
                            serde_json::from_value(json!({"shell":"true"})).unwrap(),
                        )
                        .await
                        .map(drop),
                    _ => pods.put_file("pod", "x", b"data", None).await,
                }
            });
            let (mut conn, first) = next_request(&listener).await;
            assert_eq!(first.path, endpoint);
            if let Some(code) = status {
                let response = format!("HTTP/1.1 {code} Error\r\nLocation: http://{addr}/elsewhere\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
                conn.write_all(response.as_bytes()).await.unwrap();
            }
            drop(conn);
            tokio::select! {
                result = task => assert!(result.unwrap().is_err()),
                _ = listener.accept() => panic!("repeated {endpoint} after {status:?}"),
            }
        }
    }
}

#[tokio::test]
async fn provision_cancellation_during_backoff_sends_no_post() {
    let (socket, pods) = unavailable_pods();
    let call = pods.create_pod("check-cancelled", pod_input());
    assert!(tokio::time::timeout(Duration::from_millis(150), call)
        .await
        .is_err());
    let listener = socket.listen(4).unwrap();
    assert!(
        tokio::time::timeout(Duration::from_millis(600), listener.accept())
            .await
            .is_err()
    );
}

#[tokio::test]
async fn provision_refusal_exhausts_one_bounded_backoff() {
    let (_socket, pods) = unavailable_pods();
    let start = std::time::Instant::now();
    let result = tokio::time::timeout(
        Duration::from_secs(26),
        pods.create_pod("check-refused", pod_input()),
    )
    .await
    .unwrap();
    assert!(result.is_err());
    assert!(start.elapsed() >= Duration::from_secs(12));
}

#[tokio::test]
async fn provision_retry_excludes_empty_keys() {
    let (_socket, pods) = unavailable_pods();
    let result = tokio::time::timeout(Duration::from_millis(400), pods.create_pod("", pod_input()))
        .await
        .expect("unkeyed creation cannot enter provisioning backoff");
    assert!(result.is_err());
}

#[tokio::test]
async fn writes_starts_reads_and_keyed_completion_survive_a_service_restart() {
    let (socket, pods) = unavailable_pods();
    let mut task = tokio::spawn(async move {
        let sha = "a".repeat(64);
        tokio::try_join!(
            pods.put_file("pod", "x", b"data", Some("0644")),
            pods.start_execution_with_trace(
                "pod",
                serde_json::from_value(json!({"shell":"true"})).unwrap(),
                Some("trace-start"),
            ),
            pods.get_execution("pod", "exec"),
            pods.complete_transfer("pod", "tr", &sha),
        )
    });
    // Keep refusing for longer than the old 5s budget and a typical API restart.
    assert!(tokio::time::timeout(Duration::from_secs(12), &mut task)
        .await
        .is_err());
    let listener = socket.listen(8).unwrap();
    let mut seen = std::collections::HashSet::new();
    for _ in 0..4 {
        let (mut conn, req) = next_request(&listener).await;
        assert!(
            seen.insert(req.path.clone()),
            "duplicate delivery: {}",
            req.path
        );
        let data = match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/v1/pods/pod/executions") => {
                assert_eq!(req.headers["traceparent"], "trace-start");
                assert_eq!(
                    serde_json::from_slice::<Value>(&req.body).unwrap()["shell"],
                    "true"
                );
                json!({"id":"exec","state":"running"})
            }
            ("PUT", "/api/v1/pods/pod/files") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                assert_eq!(body["contentBase64"], BASE64.encode(b"data"));
                assert_eq!(body["mode"], "0644");
                json!({"path":"x"})
            }
            ("GET", "/api/v1/pods/pod/executions/exec") => json!({"id":"exec","state":"exited"}),
            ("POST", "/api/v1/pods/pod/transfers/tr/complete") => {
                assert_eq!(req.headers["idempotency-key"], "complete-tr");
                json!({"id":"tr","direction":"upload","state":"completed"})
            }
            _ => panic!("unexpected request: {} {}", req.method, req.path),
        };
        write_http_response(&mut conn, HttpResponse::json(200, json!({"data":data}))).await;
    }
    let ((), started, status, transfer) = task.await.unwrap().unwrap();
    assert_eq!(started, "exec");
    assert_eq!(status.state, "exited");
    assert_eq!(transfer.state.as_deref(), Some("completed"));
}
