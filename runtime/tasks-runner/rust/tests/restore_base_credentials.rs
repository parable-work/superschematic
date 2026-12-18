use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use superschematic_tasks::{File, Plan};
use superschematic_tasks_runner::{
    forge, translate_plan, ExecutorMode, ForgeClient, GitMode, LocalFileStore, OutputStore,
    PodsClient, Runner, RunnerConfig, ServiceContainerSpec, ServiceSpec,
    DEFAULT_INLINE_FILE_LIMIT_BYTES,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-w5a-{prefix}-{}-{n}",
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
                    400 => "Bad Request",
                    404 => "Not Found",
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

fn run_git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .current_dir(dir)
        .args(args)
        .output()
        .expect("run git");
    assert!(
        out.status.success(),
        "git {args:?} failed: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

fn base_config(
    forge_url: String,
    pods_url: String,
    store_dir: &Path,
    git_mode: GitMode,
) -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url,
        forge_token: None,
        pods_url,
        pods_token: None,
        pods_template_id: Some("tpl-w5a".into()),
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "w5a-runner".into(),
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
        cores: 4,
        memory_gb: 8,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        labels: vec![],
        poll_interval_ms: 5,
        git_mode,
        pod_ready_timeout_secs: 30,
        once: true,
    }
}

#[derive(Default)]
struct Wave5MockState {
    queue: VecDeque<Value>,
    create_bodies: Vec<(String, Value)>,
    uploaded_files: Vec<(String, Vec<u8>)>,
    exec_shells: Vec<String>,
    reject_credentials_once: bool,
    reject_resources_once: bool,
    pod_seq: usize,
    exec_seq: usize,
}

async fn start_w5a_pods_server(
    state: Arc<Mutex<Wave5MockState>>,
    task_file_bytes: Vec<u8>,
) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "w5a-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let idem = req
                    .headers
                    .get("idempotency-key")
                    .cloned()
                    .unwrap_or_default();
                st.create_bodies.push((idem, body.clone()));
                let rejected =
                    if st.reject_credentials_once && body.get("credentialBindings").is_some() {
                        st.reject_credentials_once = false;
                        Some("credentialBindings")
                    } else if st.reject_resources_once && body.get("resources").is_some() {
                        st.reject_resources_once = false;
                        Some("resources")
                    } else {
                        None
                    };
                if let Some(field) = rejected {
                    return HttpResponse::json(
                        400,
                        json!({
                            "title": "Bad Request",
                            "status": 400,
                            "detail": "Request body does not match the declared input",
                            "code": "bad_request",
                            "details": {
                                "location": "body",
                                "reason": format!("unknown fields: {field}")
                            }
                        }),
                    );
                }
                st.pod_seq += 1;
                let id = format!("pod-w5a-{}", st.pod_seq);
                HttpResponse::json(201, json!({ "data": { "podId": id } }))
            }
            ("GET", p)
                if p.starts_with("/api/v1/pods/pod-w5a-")
                    && !p.contains("/executions")
                    && !p.contains("/files") =>
            {
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "podId": p.trim_start_matches("/api/v1/pods/"),
                            "state": "running",
                            "runtimeEpoch": 1,
                            "readiness": { "commands_ready": true }
                        }
                    }),
                )
            }
            ("DELETE", p) if p.starts_with("/api/v1/pods/pod-w5a-") => {
                HttpResponse::json(200, json!({ "data": { "terminated": true } }))
            }
            ("PUT", p) if p.ends_with("/files") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let path = body["path"].as_str().unwrap().to_string();
                let raw = BASE64
                    .decode(body["contentBase64"].as_str().unwrap())
                    .unwrap();
                st.uploaded_files.push((path, raw));
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("GET", p) if p.contains("/files?") => HttpResponse::json(
                200,
                json!({ "data": { "contentBase64": BASE64.encode(&task_file_bytes) } }),
            ),
            ("POST", p) if p.ends_with("/executions") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                st.exec_shells
                    .push(body["shell"].as_str().unwrap_or_default().to_string());
                st.exec_seq += 1;
                let id = format!("exec-w5a-{}", st.exec_seq);
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                HttpResponse::bytes(200, "text/event-stream", Vec::new())
            }
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "id": "exec-w5a",
                        "state": "exited",
                        "exitCode": 0,
                        "attestation": { "jwt": "signed.jwt" }
                    }
                }),
            ),
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

async fn start_w5a_forge_server(state: Arc<Mutex<Wave5MockState>>) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-w5a" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.queue.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.starts_with("/api/checks/") && p.ends_with("/report") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

#[tokio::test]
async fn sandbox_command_reads_only_accepted_hints_and_preserves_explicit_env() {
    let img = format!("sha256:{}", "7".repeat(64));
    let sha = "a".repeat(40);
    for (cores, memory, explicit, reject, expected) in [
        (Some(3), Some(7), json!({}), false, "3 7168"),
        (None, Some(2), json!({}), false, "unset 2048"),
        (Some(1), None, json!({}), false, "1 unset"),
        (None, None, json!({}), false, "unset unset"),
        (
            Some(3),
            Some(7),
            json!({"TASK_CPU_CORES":"2","TASK_MEMORY_MIB":"512"}),
            false,
            "2 512",
        ),
        (Some(3), Some(7), json!({}), true, "unset unset"),
    ] {
        let store = TempDir::new("task-hints");
        let shared = Arc::new(Mutex::new(Wave5MockState {
            reject_resources_once: reject,
            ..Default::default()
        }));
        let task_file = json!({"version": 2, "tasks": {"show": {
            "image":img, "platform":"linux/amd64", "hermetic":true,
            "run":["sh", "-c", r#"echo "${TASK_CPU_CORES-unset} ${TASK_MEMORY_MIB-unset}""#],
            "env": explicit
        }}});
        shared.lock().unwrap().queue.push_back(json!({
            "check":{"id":"chk-env","name":"show","pipelineRunId":"run-env","sha":sha},
            "repository":"acme/env", "gitCloneUrl":"https://example.invalid/repo.git",
            "sha":sha, "imageDigest":img, "platform":"linux/amd64", "uses":[],
            "cores":cores, "memoryGb":memory, "timeoutSeconds":60, "leaseToken":"lease-env"
        }));
        let pods_url =
            start_w5a_pods_server(shared.clone(), serde_json::to_vec(&task_file).unwrap()).await;
        let forge_url = start_w5a_forge_server(shared.clone()).await;
        let cfg = base_config(
            forge_url.clone(),
            pods_url.clone(),
            store.path(),
            GitMode::Clone,
        );
        let forge = ForgeClient::new(&forge_url, None).unwrap();
        let pods = PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5));
        let mut runner = Runner::with_clients(cfg, forge, pods);
        assert_eq!(runner.run().await.unwrap(), 1);

        // Execute the emitted task script in a clean workspace. Skip the mock checkout.
        fs::create_dir(store.path().join("repo")).unwrap();
        let state = shared.lock().unwrap();
        let command = state.exec_shells.last().expect("task script");
        let out = Command::new("sh")
            .args(["-c", command])
            .current_dir(store.path())
            .env_clear()
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "{}",
            String::from_utf8_lossy(&out.stderr)
        );
        assert_eq!(String::from_utf8(out.stdout).unwrap().trim(), expected);
    }
}

#[tokio::test]
async fn parallel_restore_uses_deduplicates_blobs_and_runs_single_unpack_exec() {
    let img = "sha256:7777777777777777777777777777777777777777777777777777777777777777";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "consumer": {
                "run": ["echo", "consume"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64"
            }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file).unwrap();
    let sha = "abcdef0123456789abcdef0123456789abcdef01";

    let store_dir = TempDir::new("parallel-restore");
    let store = LocalFileStore::new(store_dir.path());
    let mut digests = Vec::new();
    for (idx, content) in [b"blob-alpha".as_slice(), b"blob-beta", b"blob-gamma"]
        .iter()
        .enumerate()
    {
        let digest = hex_sha256(content);
        let tmp = store_dir.path().join(format!("seed-{idx}.tar.gz"));
        fs::write(&tmp, content).unwrap();
        store.put_blob_from_file(&digest, &tmp).await.unwrap();
        let _ = fs::remove_file(&tmp);
        digests.push(digest);
    }

    let shared = Arc::new(Mutex::new(Wave5MockState::default()));
    // 4 blob uses (with digests[0] duplicated!) + 1 scalar value use.
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-restore", "name": "consumer", "pipelineRunId": "run-r", "sha": sha },
        "repository": "acme/restore",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [
            { "task": "gen-a", "output": "dist", "value": format!("blob:{}", digests[0]) },
            { "task": "gen-b", "output": "dist", "value": format!("blob:{}", digests[1]) },
            { "task": "gen-a-dup", "output": "dist", "value": format!("blob:{}", digests[0]) },
            { "task": "gen-c", "output": "dist", "value": format!("blob:{}", digests[2]) },
            { "task": "meta", "output": "version", "value": "v1.2.3" }
        ],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-restore"
    }));

    let pods_url = start_w5a_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_w5a_forge_server(Arc::clone(&shared)).await;

    let cfg = base_config(
        forge_url.clone(),
        pods_url.clone(),
        store_dir.path(),
        GitMode::Clone,
    );
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let processed = runner.run().await.expect("consumer check passes");
    assert_eq!(processed, 1);

    let st = shared.lock().unwrap();
    let mut restore_paths: Vec<String> = st
        .uploaded_files
        .iter()
        .map(|(p, _)| p.clone())
        .filter(|p| p.starts_with(".restore-"))
        .collect();
    restore_paths.sort();
    assert_eq!(
        restore_paths,
        vec![
            ".restore-0.tar.gz",
            ".restore-1.tar.gz",
            ".restore-2.tar.gz",
        ],
        "expected exactly 3 deduplicated blob uploads"
    );
    assert!(
        st.uploaded_files
            .iter()
            .any(|(p, bytes)| p == ".task-uses/meta/version" && bytes == b"v1.2.3\n"),
        "expected scalar use to be staged"
    );

    // Exactly 3 executions total: checkout, ONE coalesced unpack, and the task command.
    assert_eq!(
        st.exec_shells.len(),
        3,
        "expected exactly 1 unpack exec between checkout and task run, got {:?}",
        st.exec_shells
    );
    let unpack_shell = &st.exec_shells[1];
    for rel in [
        ".restore-0.tar.gz",
        ".restore-1.tar.gz",
        ".restore-2.tar.gz",
    ] {
        assert!(
            unpack_shell.contains(rel),
            "unpack script missing {rel}: {unpack_shell}"
        );
    }
    assert!(
        unpack_shell.contains("rm -f"),
        "unpack script should clean up temporary archives: {unpack_shell}"
    );
}

#[tokio::test]
async fn bundle_mode_with_base_ref_and_base_sha_populates_origin_base_offline() {
    exercise_checkout(2, false, false).await;
}

#[tokio::test]
async fn warm_bundle_checkout_preserves_the_workspace_and_bounds_parallelism() {
    exercise_checkout(8, true, false).await;
}

#[tokio::test]
async fn bundle_checkout_is_serial_if_pods_drops_the_cpu_request() {
    exercise_checkout(2, false, true).await;
}

async fn exercise_checkout(cores: u32, warm: bool, reject_resources: bool) {
    let origin_dir = TempDir::new("origin-repo");
    run_git(origin_dir.path(), &["init", "-q", "-b", "main"]);
    run_git(origin_dir.path(), &["config", "user.name", "Test"]);
    run_git(
        origin_dir.path(),
        &["config", "user.email", "test@example.com"],
    );
    fs::write(origin_dir.path().join("README.md"), "base\n").unwrap();
    // Git only starts parallel workers for a sufficiently large checkout.
    let files = origin_dir.path().join("files");
    fs::create_dir(&files).unwrap();
    for i in 0..512 {
        fs::write(files.join(format!("input-{i}")), format!("payload {i}")).unwrap();
    }
    run_git(origin_dir.path(), &["add", "README.md", "files"]);
    run_git(origin_dir.path(), &["commit", "-q", "-m", "base commit"]);
    let base_sha = run_git(origin_dir.path(), &["rev-parse", "HEAD"]);

    run_git(origin_dir.path(), &["checkout", "-q", "-b", "feat/demo"]);
    fs::write(origin_dir.path().join("feature.txt"), "added on branch\n").unwrap();
    run_git(origin_dir.path(), &["add", "feature.txt"]);
    run_git(origin_dir.path(), &["commit", "-q", "-m", "feature commit"]);
    let head_sha = run_git(origin_dir.path(), &["rev-parse", "HEAD"]);

    let img = "sha256:8888888888888888888888888888888888888888888888888888888888888888";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "diffcheck": {
                "run": ["git", "diff", "--name-only", "origin/main...HEAD"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64"
            }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file).unwrap();

    let shared = Arc::new(Mutex::new(Wave5MockState {
        reject_resources_once: reject_resources,
        ..Default::default()
    }));
    let clone_url = format!("file://{}", origin_dir.path().display());
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-base-bundle", "name": "diffcheck", "pipelineRunId": "run-b", "sha": head_sha },
        "repository": "acme/base-demo",
        "gitCloneUrl": clone_url,
        "sha": head_sha,
        "baseRef": "main",
        "baseSha": base_sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": cores,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-base"
    }));

    let pods_url = start_w5a_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_w5a_forge_server(Arc::clone(&shared)).await;

    let store_dir = TempDir::new("base-bundle-store");
    let mut cfg = base_config(
        forge_url.clone(),
        pods_url.clone(),
        store_dir.path(),
        GitMode::Bundle,
    );
    cfg.cores = cores;
    if warm {
        cfg.pods_base_id = Some("warm-base".into());
    }
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let processed = runner.run().await.expect("base-ref bundle check passes");
    assert_eq!(processed, 1);

    let (bundle_bytes, checkout_shell) = {
        let st = shared.lock().unwrap();
        let bundle = st
            .uploaded_files
            .iter()
            .find(|(p, _)| p == ".repo.bundle")
            .map(|(_, b)| b.clone())
            .expect("uploaded .repo.bundle");
        (bundle, st.exec_shells[0].clone())
    };
    assert!(
        !checkout_shell.contains(&clone_url),
        "bundle checkout must stay air-gapped"
    );

    // Execute the exact pod checkout script offline in a fresh workspace.
    let pod_ws = TempDir::new("offline-pod-ws");
    fs::write(pod_ws.path().join(".repo.bundle"), &bundle_bytes).unwrap();
    let repo_dir = pod_ws.path().join("repo");
    if warm {
        run_git(pod_ws.path(), &["init", "-q", "repo"]);
        fs::write(repo_dir.join("keep"), "warm state").unwrap();
    }
    let trace = pod_ws.path().join("trace.jsonl");
    let status = Command::new("sh")
        .env("GIT_TRACE2_EVENT", &trace)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .env("GIT_ALLOW_PROTOCOL", "file")
        .current_dir(pod_ws.path())
        .args(["-c", &checkout_shell])
        .status()
        .expect("run checkout script offline");
    assert!(status.success(), "offline checkout script failed");

    // Inspect the actual Git processes. In serial mode the checkout runs in-process.
    let workers = fs::read_to_string(trace)
        .unwrap()
        .lines()
        .map(|line| serde_json::from_str::<Value>(line).unwrap())
        .filter(|event| event["event"] == "cmd_name" && event["name"] == "checkout--worker")
        .count();
    if reject_resources {
        assert_eq!(workers, 0);
    } else {
        assert!(workers > 1 && workers <= 4 && workers <= cores as usize);
    }
    if warm {
        assert_eq!(
            fs::read_to_string(repo_dir.join("keep")).unwrap(),
            "warm state"
        );
    }
    assert_eq!(
        run_git(&repo_dir, &["write-tree"]),
        run_git(origin_dir.path(), &["rev-parse", "HEAD^{tree}"])
    );
    run_git(&repo_dir, &["diff", "--exit-code", "HEAD"]);
    assert_eq!(
        run_git(&repo_dir, &["rev-parse", "--abbrev-ref", "HEAD"]),
        "HEAD"
    );
    assert_eq!(run_git(&repo_dir, &["rev-parse", "HEAD"]), head_sha);
    assert_eq!(run_git(&repo_dir, &["rev-parse", "origin/main"]), base_sha);
    assert_eq!(
        run_git(&repo_dir, &["diff", "--name-only", "origin/main...HEAD"]),
        "feature.txt"
    );
}

#[tokio::test]
async fn provision_pod_forwards_credential_bindings_and_falls_back_on_400() {
    let img = "sha256:9999999999999999999999999999999999999999999999999999999999999999";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "publish": { "run": ["echo", "pub"], "hermetic": true, "image": img, "platform": "linux/amd64" }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file).unwrap();
    let sha = "abcdef0123456789abcdef0123456789abcdef01";

    let shared = Arc::new(Mutex::new(Wave5MockState::default()));
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-cred-1", "name": "publish", "pipelineRunId": "run-c", "sha": sha },
        "repository": "acme/creds",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "credentialBindings": ["reg-cache", "pkg-mirror"],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-c1"
    }));

    let pods_url = start_w5a_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_w5a_forge_server(Arc::clone(&shared)).await;

    let store_dir = TempDir::new("creds-store");
    let cfg = base_config(
        forge_url.clone(),
        pods_url.clone(),
        store_dir.path(),
        GitMode::Clone,
    );
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    assert_eq!(runner.run().await.expect("check 1 passes"), 1);

    // Queue a second check against a server that rejects unknown field credentialBindings once.
    {
        let mut st = shared.lock().unwrap();
        st.reject_credentials_once = true;
        st.queue.push_back(json!({
            "check": { "id": "chk-cred-2", "name": "publish", "pipelineRunId": "run-c", "sha": sha },
            "repository": "acme/creds",
            "gitCloneUrl": "https://example.invalid/repo.git",
            "sha": sha,
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "credentialBindings": ["reg-cache"],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "lease-c2"
        }));
    }
    assert_eq!(runner.run().await.expect("check 2 fallback passes"), 1);

    let bodies = shared.lock().unwrap().create_bodies.clone();
    assert_eq!(bodies.len(), 3);

    // Check 1: forwards policy-ref bindings without any secret values.
    assert!(bodies[0].0.starts_with("check-chk-cred-1-"));
    assert_eq!(
        bodies[0].1["credentialBindings"],
        json!([
            {
                "name": "reg-cache",
                "deliveryMode": "proxy",
                "sourceKind": "identity_ref",
                "sourceRef": "reg-cache",
                "policyRef": "reg-cache"
            },
            {
                "name": "pkg-mirror",
                "deliveryMode": "proxy",
                "sourceKind": "identity_ref",
                "sourceRef": "pkg-mirror",
                "policyRef": "pkg-mirror"
            }
        ])
    );

    // Check 2: first attempt sends credentialBindings; retry strips it cleanly.
    assert!(bodies[1].0.starts_with("check-chk-cred-2-"));
    assert!(bodies[1].1.get("credentialBindings").is_some());
    assert_eq!(bodies[2].0, format!("{}-compat-1", bodies[1].0));
    assert!(bodies[2].1.get("credentialBindings").is_none());
}

#[test]
fn service_spec_rootless_builder_json_roundtrip_and_omits_unset_fields() {
    let full_forge = ServiceSpec {
        name: String::from("buildkit"),
        image: String::from("moby/buildkit:v0.18.2-rootless"),
        command: None,
        env: Some(std::collections::HashMap::from([(
            String::from("BUILDKITD_FLAGS"),
            String::from("--oci-worker-no-process-sandbox"),
        )])),
        ports: Some(vec![1234]),
        tmpfs_mount: None,
        rootless_builder: Some(true),
        privileged: None,
        run_as_user: Some(1000),
        run_as_group: Some(1000),
        ephemeral_mounts: Some(vec![forge::EphemeralMountSpec {
            mount_path: String::from("/var/lib/buildkit"),
            size_limit_gib: Some(20),
        }]),
        resources: Some(forge::ServiceResourcesSpec {
            vcpu_millis: None,
            memory_mib: None,
            cpu_request_millicores: Some(1000),
            cpu_limit_millicores: Some(4000),
            memory_request_mib: Some(2048),
            memory_limit_mib: Some(8192),
            disk_gib: Some(20),
        }),
    };

    let full_val = serde_json::to_value(&full_forge).expect("serialize full ServiceSpec");
    assert_eq!(
        full_val,
        json!({
            "name": "buildkit",
            "image": "moby/buildkit:v0.18.2-rootless",
            "env": { "BUILDKITD_FLAGS": "--oci-worker-no-process-sandbox" },
            "ports": [1234],
            "rootlessBuilder": true,
            "runAsUser": 1000,
            "runAsGroup": 1000,
            "ephemeralMounts": [{ "mountPath": "/var/lib/buildkit", "sizeLimitGib": 20 }],
            "resources": {
                "cpuRequestMillicores": 1000,
                "cpuLimitMillicores": 4000,
                "memoryRequestMib": 2048,
                "memoryLimitMib": 8192,
                "diskGib": 20
            }
        })
    );
    let decoded_forge: ServiceSpec =
        serde_json::from_value(full_val.clone()).expect("deserialize ServiceSpec");
    assert_eq!(
        serde_json::to_value(&decoded_forge).unwrap(),
        full_val,
        "ServiceSpec round-trip must preserve all fields"
    );

    let decoded_pod: ServiceContainerSpec =
        serde_json::from_value(full_val.clone()).expect("deserialize ServiceContainerSpec");
    assert_eq!(
        serde_json::to_value(&decoded_pod).unwrap(),
        full_val,
        "ServiceContainerSpec wire format must match ServiceSpec"
    );

    let minimal_pod = ServiceContainerSpec {
        name: String::from("db"),
        image: String::from("postgres:16"),
        command: None,
        env: None,
        ports: Some(vec![5432]),
        tmpfs_mount: Some(String::from("/var/lib/postgresql/data")),
        rootless_builder: None,
        privileged: None,
        run_as_user: None,
        run_as_group: None,
        ephemeral_mounts: None,
        resources: None,
    };
    let min_val = serde_json::to_value(&minimal_pod).expect("serialize minimal service");
    let min_obj = min_val.as_object().expect("JSON object");
    for absent in [
        "rootlessBuilder",
        "privileged",
        "runAsUser",
        "runAsGroup",
        "ephemeralMounts",
        "resources",
    ] {
        assert!(
            !min_obj.contains_key(absent),
            "unset optional field {absent} should be omitted: {min_val}"
        );
    }
}

#[tokio::test]
async fn translate_plan_and_runner_forward_rootless_builder_sidecar_fields() {
    let img = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    let sha = "1111111111111111111111111111111111111111";
    let task_file_json = json!({
        "version": 2,
        "tasks": {
            "build-image": {
                "run": ["buildctl", "build"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64",
                "sections": {
                    "runner": {
                        "services": [
                            {
                                "name": "buildkit",
                                "image": "moby/buildkit:v0.18.2-rootless",
                                "ports": [1234],
                                "rootlessBuilder": true,
                                "runAsUser": 1000,
                                "runAsGroup": 1000,
                                "ephemeralMounts": [
                                    { "mountPath": "/var/lib/buildkit", "sizeLimitGib": 25 }
                                ],
                                "resources": {
                                    "cpuRequestMillicores": 1000,
                                    "cpuLimitMillicores": 4000,
                                    "memoryRequestMib": 2048,
                                    "memoryLimitMib": 8192,
                                    "diskGib": 25
                                }
                            },
                            {
                                "name": "cache",
                                "image": "redis:7",
                                "ports": [6379]
                            }
                        ]
                    }
                }
            }
        }
    });
    let plan_json = json!({
        "version": 2,
        "commit": sha,
        "keyVersion": "v2",
        "order": ["build-image"],
        "tasks": {
            "build-image": {
                "workHash": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                "key": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
                "inputs": []
            }
        }
    });

    let file: File = serde_json::from_value(task_file_json.clone()).expect("decode task file");
    let plan: Plan = serde_json::from_value(plan_json).expect("decode plan");
    let store_dir = TempDir::new("rootless-builder-store");
    let dummy_claim: forge::CheckClaim = serde_json::from_value(json!({
        "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-rb", "sha": sha },
        "repository": "acme/builder",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "uses": [],
        "leaseToken": "lease-plan"
    }))
    .expect("decode dummy claim");

    let dummy_cfg = base_config(
        String::from("http://127.0.0.1:1"),
        String::from("http://127.0.0.1:2"),
        store_dir.path(),
        GitMode::Clone,
    );
    let submitted = translate_plan(&plan, &file, &dummy_cfg, &dummy_claim).expect("translate plan");
    let planned_services = submitted.tasks[0]
        .services
        .as_ref()
        .expect("planned task has services");
    assert_eq!(planned_services.len(), 2);

    let expected_services = json!([
        {
            "name": "buildkit",
            "image": "moby/buildkit:v0.18.2-rootless",
            "ports": [1234],
            "rootlessBuilder": true,
            "runAsUser": 1000,
            "runAsGroup": 1000,
            "ephemeralMounts": [
                { "mountPath": "/var/lib/buildkit", "sizeLimitGib": 25 }
            ],
            "resources": {
                "cpuRequestMillicores": 1000,
                "cpuLimitMillicores": 4000,
                "memoryRequestMib": 2048,
                "memoryLimitMib": 8192,
                "diskGib": 25
            }
        },
        {
            "name": "cache",
            "image": "redis:7",
            "ports": [6379]
        }
    ]);
    assert_eq!(
        serde_json::to_value(planned_services).unwrap(),
        expected_services
    );

    // Feed the translated ServiceSpec list into a queued CheckClaim and verify
    // Runner forwards every field intact to POST /api/v1/pods.
    let shared = Arc::new(Mutex::new(Wave5MockState::default()));
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-rb-1", "name": "build-image", "pipelineRunId": "run-rb", "sha": sha },
        "repository": "acme/builder",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "services": serde_json::to_value(planned_services).unwrap(),
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-rb-1"
    }));

    let task_file_bytes = serde_json::to_vec(&task_file_json).unwrap();
    let pods_url = start_w5a_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_w5a_forge_server(Arc::clone(&shared)).await;

    let cfg = base_config(
        forge_url.clone(),
        pods_url.clone(),
        store_dir.path(),
        GitMode::Clone,
    );
    let forge_client = ForgeClient::new(&forge_url, None).unwrap();
    let pods_client = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge_client, pods_client);
    assert_eq!(
        runner.run().await.expect("rootless builder check passes"),
        1
    );

    let bodies = shared.lock().unwrap().create_bodies.clone();
    assert_eq!(bodies.len(), 1);
    assert_eq!(bodies[0].1["services"], expected_services);
}

#[tokio::test]
async fn translate_plan_and_runner_forward_privileged_sidecar_only_when_true() {
    let img = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    let sha = "2222222222222222222222222222222222222222";
    let task_file_json = json!({
        "version": 2,
        "tasks": {
            "dind-test": {
                "run": ["docker", "info"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64",
                "services": [
                    { "name": "dind", "image": format!("docker@{img}"), "privileged": true },
                    { "name": "db", "image": format!("postgres@{img}") }
                ],
                "sections": {
                    "runner": {
                        "services": [
                            { "name": "dind", "image": "docker:27-dind", "ports": [2375] },
                            { "name": "db", "image": "postgres:16", "ports": [5432], "privileged": false }
                        ]
                    }
                }
            }
        }
    });
    let plan_json = json!({
        "version": 2,
        "commit": sha,
        "keyVersion": "v2",
        "order": ["dind-test"],
        "tasks": {
            "dind-test": {
                "workHash": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                "key": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
                "inputs": []
            }
        }
    });

    let file: File = serde_json::from_value(task_file_json.clone()).expect("decode task file");
    let plan: Plan = serde_json::from_value(plan_json).expect("decode plan");
    let store_dir = TempDir::new("privileged-sidecar-store");
    let dummy_claim: forge::CheckClaim = serde_json::from_value(json!({
        "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-priv", "sha": sha },
        "repository": "acme/dind",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "uses": [],
        "leaseToken": "lease-plan"
    }))
    .expect("decode dummy claim");

    let dummy_cfg = base_config(
        String::from("http://127.0.0.1:1"),
        String::from("http://127.0.0.1:2"),
        store_dir.path(),
        GitMode::Clone,
    );
    let submitted = translate_plan(&plan, &file, &dummy_cfg, &dummy_claim).expect("translate plan");
    let planned_services = submitted.tasks[0]
        .services
        .as_ref()
        .expect("planned task has services");

    let expected_services = json!([
        {
            "name": "dind",
            "image": "docker:27-dind",
            "ports": [2375],
            "privileged": true
        },
        {
            "name": "db",
            "image": "postgres:16",
            "ports": [5432]
        }
    ]);
    assert_eq!(
        serde_json::to_value(planned_services).unwrap(),
        expected_services,
        "privileged: true must be inherited/preserved and false must be omitted"
    );

    // Explicitly include privileged: false on the queued claim's db sidecar as
    // well to prove Runner strips false and forwards privileged ONLY when true.
    let shared = Arc::new(Mutex::new(Wave5MockState::default()));
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-priv-1", "name": "dind-test", "pipelineRunId": "run-priv", "sha": sha },
        "repository": "acme/dind",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "services": [
            { "name": "dind", "image": "docker:27-dind", "ports": [2375], "privileged": true },
            { "name": "db", "image": "postgres:16", "ports": [5432], "privileged": false }
        ],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-priv-1"
    }));

    let task_file_bytes = serde_json::to_vec(&task_file_json).unwrap();
    let pods_url = start_w5a_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_w5a_forge_server(Arc::clone(&shared)).await;

    let cfg = base_config(
        forge_url.clone(),
        pods_url.clone(),
        store_dir.path(),
        GitMode::Clone,
    );
    let forge_client = ForgeClient::new(&forge_url, None).unwrap();
    let pods_client = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge_client, pods_client);
    assert_eq!(
        runner.run().await.expect("privileged sidecar check passes"),
        1
    );

    let bodies = shared.lock().unwrap().create_bodies.clone();
    assert_eq!(bodies.len(), 1);
    assert_eq!(bodies[0].1["services"], expected_services);
}

#[tokio::test]
async fn translate_plan_and_runner_forward_service_command_and_omit_when_empty() {
    let img = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    let sha = "3333333333333333333333333333333333333333";
    let task_file_json = json!({
        "version": 2,
        "tasks": {
            "sidecar-cmd-test": {
                "run": ["redis-cli", "ping"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64",
                "services": [
                    {
                        "name": "cache",
                        "image": format!("redis@{img}"),
                        "command": ["redis-server", "--save", "", "--appendonly", "no"]
                    },
                    {
                        "name": "db",
                        "image": format!("postgres@{img}")
                    }
                ],
                "sections": {
                    "runner": {
                        "services": [
                            { "name": "cache", "image": "redis:7", "ports": [6379] },
                            {
                                "name": "db",
                                "image": "postgres:16",
                                "command": ["postgres", "-c", "fsync=off"],
                                "ports": [5432]
                            },
                            { "name": "plain", "image": "nginx:1", "ports": [80] }
                        ]
                    }
                }
            }
        }
    });
    let plan_json = json!({
        "version": 2,
        "commit": sha,
        "keyVersion": "v2",
        "order": ["sidecar-cmd-test"],
        "tasks": {
            "sidecar-cmd-test": {
                "workHash": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                "key": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
                "inputs": []
            }
        }
    });

    let file: File = serde_json::from_value(task_file_json.clone()).expect("decode task file");
    let plan: Plan = serde_json::from_value(plan_json).expect("decode plan");
    let store_dir = TempDir::new("service-command-store");
    let dummy_claim: forge::CheckClaim = serde_json::from_value(json!({
        "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-cmd", "sha": sha },
        "repository": "acme/cmd",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "uses": [],
        "leaseToken": "lease-plan"
    }))
    .expect("decode dummy claim");

    let dummy_cfg = base_config(
        String::from("http://127.0.0.1:1"),
        String::from("http://127.0.0.1:2"),
        store_dir.path(),
        GitMode::Clone,
    );
    let submitted = translate_plan(&plan, &file, &dummy_cfg, &dummy_claim).expect("translate plan");
    let planned_services = submitted.tasks[0]
        .services
        .as_ref()
        .expect("planned task has services");

    let expected_services = json!([
        {
            "name": "cache",
            "image": "redis:7",
            "command": ["redis-server", "--save", "", "--appendonly", "no"],
            "ports": [6379]
        },
        {
            "name": "db",
            "image": "postgres:16",
            "command": ["postgres", "-c", "fsync=off"],
            "ports": [5432]
        },
        {
            "name": "plain",
            "image": "nginx:1",
            "ports": [80]
        }
    ]);
    assert_eq!(
        serde_json::to_value(planned_services).unwrap(),
        expected_services,
        "command must be inherited from core services, accepted from runner section, and omitted when unset"
    );

    let shared = Arc::new(Mutex::new(Wave5MockState::default()));
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-cmd-1", "name": "sidecar-cmd-test", "pipelineRunId": "run-cmd", "sha": sha },
        "repository": "acme/cmd",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "services": expected_services,
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-cmd-1"
    }));

    let task_file_bytes = serde_json::to_vec(&task_file_json).unwrap();
    let pods_url = start_w5a_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_w5a_forge_server(Arc::clone(&shared)).await;

    let cfg = base_config(
        forge_url.clone(),
        pods_url.clone(),
        store_dir.path(),
        GitMode::Clone,
    );
    let forge_client = ForgeClient::new(&forge_url, None).unwrap();
    let pods_client = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge_client, pods_client);
    assert_eq!(runner.run().await.expect("command sidecar check passes"), 1);

    let bodies = shared.lock().unwrap().create_bodies.clone();
    assert_eq!(bodies.len(), 1);
    assert_eq!(bodies[0].1["services"], expected_services);
}

// Use the same fixture on the parent commit for a wall-clock comparison.
// Two 40 ms object-store slots model a busy remote backend. Pods still
// receive independent copies, and every check must unpack and run.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "manual loopback benchmark for overlapping sandbox restores"]
async fn benchmark_sandbox_restore_fanout() {
    const CHECKS: usize = 12;
    let bytes = vec![42u8; 128 * 1024];
    let digest = hex_sha256(&bytes);
    let reads = Arc::new(AtomicUsize::new(0));
    let slots = Arc::new(tokio::sync::Semaphore::new(2));
    let app = axum::Router::new().route(
        &format!("/blobs/{digest}.tar.gz"),
        axum::routing::get({
            let reads = reads.clone();
            let bytes = bytes.clone();
            move || async move {
                let _slot = slots.acquire().await.unwrap();
                reads.fetch_add(1, Ordering::Relaxed);
                tokio::time::sleep(Duration::from_millis(40)).await;
                bytes
            }
        }),
    );
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server = tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });

    let shared = Arc::new(Mutex::new(Wave5MockState::default()));
    let sha = "00112233445566778899aabbccddeeff00112233";
    let img = format!("sha256:{}", "f".repeat(64));
    for i in 0..CHECKS {
        shared.lock().unwrap().queue.push_back(json!({
            "check":{"id":format!("check-{i}"),"name":"build","pipelineRunId":"run","sha":sha},
            "repository":"acme/restore", "gitCloneUrl":"https://example.invalid/repo.git",
            "sha":sha, "imageDigest":img, "platform":"linux/amd64",
            "uses":[{"task":"compile","output":"dist","value":format!("blob:{digest}")}],
            "cores":1, "memoryGb":1, "timeoutSeconds":60, "leaseToken":format!("lease-{i}")
        }));
    }
    let task = json!({"version":2,"tasks":{
        "build":{"run":["echo","ok"],"hermetic":true,"image":img,"platform":"linux/amd64"}
    }});
    let pods = start_w5a_pods_server(shared.clone(), serde_json::to_vec(&task).unwrap()).await;
    let forge = start_w5a_forge_server(shared.clone()).await;
    let dir = TempDir::new("fanout");
    let mut cfg = base_config(forge, pods, dir.path(), GitMode::Clone);
    cfg.output_store_url = Some(format!("http://{addr}"));
    cfg.max_concurrency = CHECKS;
    cfg.cores = CHECKS as u32;
    cfg.memory_gb = CHECKS as u32;
    cfg.inline_file_limit_bytes = bytes.len() as u64;
    let mut runner = Runner::new(cfg).unwrap();
    let start = std::time::Instant::now();
    assert_eq!(runner.run().await.unwrap(), CHECKS);
    let elapsed = start.elapsed();
    server.abort();
    let state = shared.lock().unwrap();
    assert_eq!(state.uploaded_files.len(), CHECKS);
    assert!(state
        .uploaded_files
        .iter()
        .all(|(p, b)| p == ".restore-0.tar.gz" && b == &bytes));
    assert_eq!(state.exec_shells.len(), CHECKS * 3);
    let gets = reads.load(Ordering::Relaxed);
    println!(
        "checks={CHECKS} gets={gets} downloaded={} elapsed_ms={}",
        gets * bytes.len(),
        elapsed.as_millis()
    );
}
