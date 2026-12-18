use std::collections::{BTreeMap, BTreeSet, HashMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use superschematic_tasks_runner::{
    parse_otel_kv_list, parse_traceparent, ExecutorMode, ForgeClient, GitMode, LocalFileStore,
    MetricTemporality, PodsClient, Runner, RunnerConfig, Telemetry, TelemetryConfig,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-otel-{prefix}-{}-{n}",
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

#[derive(Debug)]
struct HttpRequest {
    method: String,
    path: String,
    query: String,
    headers: HashMap<String, String>,
    body: Vec<u8>,
}

struct HttpResponse {
    status: u16,
    content_type: String,
    body: Vec<u8>,
}

impl HttpResponse {
    fn json(status: u16, mut val: Value) -> Self {
        if (200..300).contains(&status) {
            if let Some(obj) = val.as_object_mut() {
                obj.entry("meta".to_string())
                    .or_insert_with(|| json!({ "requestId": "req-otel" }));
            }
        }
        Self {
            status,
            content_type: String::from("application/json"),
            body: serde_json::to_vec(&val).unwrap(),
        }
    }

    fn text(status: u16, content_type: &str, text: impl Into<String>) -> Self {
        Self {
            status,
            content_type: content_type.to_string(),
            body: text.into().into_bytes(),
        }
    }
}

async fn start_server<F>(handler: F) -> String
where
    F: Fn(HttpRequest) -> HttpResponse + Send + Sync + 'static,
{
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
    let addr = listener.local_addr().unwrap();
    let handler = Arc::new(handler);
    tokio::spawn(async move {
        loop {
            let Ok((mut stream, _)) = listener.accept().await else {
                break;
            };
            let h = Arc::clone(&handler);
            tokio::spawn(async move {
                if let Some(req) = read_http_request(&mut stream).await {
                    let resp = h(req);
                    write_http_response(&mut stream, resp).await;
                }
            });
        }
    });
    format!("http://{addr}")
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
    let head = String::from_utf8_lossy(&buf[..header_end]).into_owned();
    let mut lines = head.lines();
    let req_line = lines.next()?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next()?.to_string();
    let target = parts.next()?.to_string();
    let (path, query) = match target.split_once('?') {
        Some((p, q)) => (p.to_string(), q.to_string()),
        None => (target, String::new()),
    };
    let mut headers = HashMap::new();
    let mut content_length = 0usize;
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            let key = k.trim().to_ascii_lowercase();
            let val = v.trim().to_string();
            if key == "content-length" {
                content_length = val.parse().unwrap_or(0);
            }
            headers.insert(key, val);
        }
    }
    let mut body = buf[header_end + 4..].to_vec();
    while body.len() < content_length {
        let n = stream.read(&mut tmp).await.ok()?;
        if n == 0 {
            break;
        }
        body.extend_from_slice(&tmp[..n]);
    }
    body.truncate(content_length);
    Some(HttpRequest {
        method,
        path,
        query,
        headers,
        body,
    })
}

async fn write_http_response(stream: &mut tokio::net::TcpStream, resp: HttpResponse) {
    let reason = match resp.status {
        200 => "OK",
        201 => "Created",
        202 => "Accepted",
        404 => "Not Found",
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

fn init_simple_repo(root: &Path, task_file_json: &Value) -> (PathBuf, String) {
    let work = root.join("src-repo");
    fs::create_dir_all(work.join("ci")).unwrap();
    run_git(&work, &["init", "-q", "-b", "main"]);
    run_git(&work, &["config", "user.name", "Test"]);
    run_git(&work, &["config", "user.email", "test@example.com"]);
    fs::write(
        work.join("ci/tasks.json"),
        serde_json::to_vec_pretty(task_file_json).unwrap(),
    )
    .unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "initial"]);
    let sha = run_git(&work, &["rev-parse", "HEAD"]);
    (work, sha)
}

#[derive(Default)]
struct OtlpCapture {
    trace_requests: Vec<(HashMap<String, String>, Value)>,
    metric_requests: Vec<(HashMap<String, String>, Value)>,
}

async fn start_otlp_receiver() -> (String, Arc<Mutex<OtlpCapture>>) {
    let capture = Arc::new(Mutex::new(OtlpCapture::default()));
    let cap_clone = Arc::clone(&capture);
    let url = start_server(move |req| {
        let mut st = cap_clone.lock().unwrap();
        let val: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/v1/traces") => {
                st.trace_requests.push((req.headers, val));
                HttpResponse::json(200, json!({}))
            }
            ("POST", "/v1/metrics") => {
                st.metric_requests.push((req.headers, val));
                HttpResponse::json(200, json!({}))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;
    (url, capture)
}

fn find_attr<'a>(attrs: &'a [Value], key: &str) -> Option<&'a Value> {
    attrs
        .iter()
        .find(|a| a.get("key").and_then(Value::as_str) == Some(key))
        .and_then(|a| a.get("value"))
}

fn attr_str<'a>(attrs: &'a [Value], key: &str) -> Option<&'a str> {
    find_attr(attrs, key)?.get("stringValue")?.as_str()
}

fn attr_int(attrs: &[Value], key: &str) -> Option<i64> {
    find_attr(attrs, key)?
        .get("intValue")?
        .as_str()?
        .parse()
        .ok()
}

fn attr_bool(attrs: &[Value], key: &str) -> Option<bool> {
    find_attr(attrs, key)?.get("boolValue")?.as_bool()
}

fn collect_spans(cap: &OtlpCapture) -> Vec<Value> {
    let mut out = Vec::new();
    for (_, payload) in &cap.trace_requests {
        if let Some(rs) = payload.get("resourceSpans").and_then(Value::as_array) {
            for r in rs {
                if let Some(ss) = r.get("scopeSpans").and_then(Value::as_array) {
                    for s in ss {
                        if let Some(spans) = s.get("spans").and_then(Value::as_array) {
                            out.extend(spans.iter().cloned());
                        }
                    }
                }
            }
        }
    }
    out
}

fn collect_metrics(cap: &OtlpCapture) -> Vec<Value> {
    let mut out = Vec::new();
    for (_, payload) in &cap.metric_requests {
        if let Some(rm) = payload.get("resourceMetrics").and_then(Value::as_array) {
            for r in rm {
                if let Some(sm) = r.get("scopeMetrics").and_then(Value::as_array) {
                    for s in sm {
                        if let Some(metrics) = s.get("metrics").and_then(Value::as_array) {
                            out.extend(metrics.iter().cloned());
                        }
                    }
                }
            }
        }
    }
    out
}

fn sandbox_runner_config(forge_url: String, pods_url: String, store_dir: &Path) -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url,
        forge_token: None,
        pods_url,
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        image_map: BTreeMap::new(),
        workspace_dir: "/workspace".into(),
        pod_ready_timeout_secs: 30,
        inline_file_limit_bytes: 1_048_576,
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "runner-otel-1".into(),
        trust_class: "ci-pool-a".into(),
        platform: "linux/amd64".into(),
        labels: vec!["pool=linux-default".into()],
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store_dir.to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        cores: 4,
        memory_gb: 8,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        poll_interval_ms: 10,
        git_mode: GitMode::Bundle,
        once: true,
    }
}

#[test]
fn otel_config_and_traceparent_parsing() {
    let valid = parse_traceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
        .expect("valid traceparent");
    assert_eq!(valid.trace_id, "4bf92f3577b34da6a3ce929d0e0e4736");
    assert_eq!(valid.span_id, "00f067aa0ba902b7");
    assert_eq!(valid.trace_flags, 0x01);
    assert_eq!(
        valid.format_traceparent(),
        "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
    );

    assert!(parse_traceparent("ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01").is_none());
    assert!(parse_traceparent("00-00000000000000000000000000000000-00f067aa0ba902b7-01").is_none());
    assert!(parse_traceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01").is_none());
    assert!(parse_traceparent("00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01").is_none());
    assert!(parse_traceparent("not-a-traceparent").is_none());

    let kv = parse_otel_kv_list("Authorization=Bearer%20tok%3D1, X-Team = ci%2Cops , malformed");
    assert_eq!(
        kv,
        vec![
            ("Authorization".to_string(), "Bearer tok=1".to_string()),
            ("X-Team".to_string(), "ci,ops".to_string()),
        ]
    );

    let default_cfg = TelemetryConfig::from_env_lookup(|_| None);
    assert!(default_cfg.endpoint.is_none());
    assert!(default_cfg.traces_url().is_none());
    assert!(default_cfg.metrics_url().is_none());
    assert_eq!(default_cfg.service_name, "superschematic-tasks-runner");
    assert_eq!(default_cfg.temporality, MetricTemporality::Delta);

    let env_map: HashMap<&str, &str> = HashMap::from([
        ("OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4318/"),
        ("OTEL_EXPORTER_OTLP_HEADERS", "x-api-key=abc%20123"),
        ("OTEL_SERVICE_NAME", "custom-runner"),
        ("OTEL_RESOURCE_ATTRIBUTES", "env=staging,region=us-east-1"),
        (
            "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE",
            "cumulative",
        ),
        (
            "TASKS_RUNNER_TASK_OTEL_ENDPOINT",
            "http://task-proxy.local:4318",
        ),
    ]);
    let cfg = TelemetryConfig::from_env_lookup(|k| env_map.get(k).map(|v| (*v).to_string()));
    assert_eq!(
        cfg.traces_url().as_deref(),
        Some("http://localhost:4318/v1/traces")
    );
    assert_eq!(
        cfg.metrics_url().as_deref(),
        Some("http://localhost:4318/v1/metrics")
    );
    assert_eq!(cfg.service_name, "custom-runner");
    assert_eq!(cfg.temporality, MetricTemporality::Cumulative);
    assert_eq!(
        cfg.headers,
        vec![("x-api-key".to_string(), "abc 123".to_string())]
    );
    assert_eq!(
        cfg.resource_attributes,
        vec![
            ("env".to_string(), "staging".to_string()),
            ("region".to_string(), "us-east-1".to_string()),
        ]
    );
    assert_eq!(
        cfg.task_otel_endpoint.as_deref(),
        Some("http://task-proxy.local:4318")
    );
}

#[tokio::test]
async fn disabled_telemetry_sends_zero_requests() {
    let (_otlp_url, otlp_cap) = start_otlp_receiver().await;
    let tmp = TempDir::new("disabled");
    let img = "sha256:1111111111111111111111111111111111111111111111111111111111111111";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "lint": {
                "run": ["echo", "ok"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64"
            }
        }
    });
    let (repo_dir, sha) = init_simple_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());
    let task_file_b64 = BASE64.encode(serde_json::to_vec(&task_file).unwrap());

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        pod_create_headers: Vec<HashMap<String, String>>,
        exec_shells: Vec<String>,
        reported: Vec<String>,
    }
    let state = Arc::new(Mutex::new(State::default()));
    state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-disabled", "name": "lint", "pipelineRunId": "run-1", "sha": sha },
        "repository": "acme/demo",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "tier": "pr",
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-disabled"
    }));

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-dis" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.reported.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "id": "chk-disabled" } }))
            }
            ("POST", p) if p.ends_with("/log") => HttpResponse::json(
                200,
                json!({ "data": { "nextOffset": 0, "bytesStored": 0 } }),
            ),
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let pods_st = Arc::clone(&state);
    let pods_url = start_server(move |req| {
        let mut st = pods_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                HttpResponse::json(200, json!({ "data": { "profiles": [{ "profileId": "mock" }] } }))
            }
            ("POST", "/api/v1/templates") => {
                HttpResponse::json(201, json!({ "data": { "id": "tpl-1", "name": "n", "digest": "d", "imageRef": "i" } }))
            }
            ("POST", "/api/v1/pods") => {
                st.pod_create_headers.push(req.headers);
                HttpResponse::json(202, json!({ "data": { "podId": "pod-1" } }))
            }
            ("GET", "/api/v1/pods/pod-1") => HttpResponse::json(
                200,
                json!({ "data": { "id": "pod-1", "state": "running", "runtimeEpoch": 1, "readiness": { "commandsReady": true } } }),
            ),
            ("DELETE", "/api/v1/pods/pod-1") => {
                HttpResponse::json(200, json!({ "data": { "podId": "pod-1", "state": "terminated" } }))
            }
            ("PUT", "/api/v1/pods/pod-1/files") => {
                HttpResponse::json(200, json!({ "data": { "path": "ok" } }))
            }
            ("GET", "/api/v1/pods/pod-1/files") => {
                HttpResponse::json(200, json!({ "data": { "path": "ci/tasks.json", "contentBase64": task_file_b64 } }))
            }
            ("POST", "/api/v1/pods/pod-1/executions") => {
                let v: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                if let Some(shell) = v.get("shell").and_then(Value::as_str) {
                    st.exec_shells.push(shell.to_string());
                }
                HttpResponse::json(201, json!({ "data": { "id": "exec-1", "state": "running" } }))
            }
            ("GET", "/api/v1/pods/pod-1/executions/exec-1") => {
                HttpResponse::json(200, json!({ "data": { "id": "exec-1", "state": "exited", "exitCode": 0 } }))
            }
            ("GET", "/api/v1/pods/pod-1/executions/exec-1/events") => {
                HttpResponse::text(200, "text/event-stream", "")
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let store_dir = tmp.path().join("store");
    let cfg = sandbox_runner_config(forge_url.clone(), pods_url.clone(), &store_dir);
    let forge = ForgeClient::new(forge_url, None).unwrap();
    let pods = PodsClient::new(pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods)
        .with_telemetry(Telemetry::new(TelemetryConfig::default()));

    let processed = runner.run().await.expect("runner succeeds");
    assert_eq!(processed, 1);

    let cap = otlp_cap.lock().unwrap();
    assert!(cap.trace_requests.is_empty());
    assert!(cap.metric_requests.is_empty());

    let st = state.lock().unwrap();
    assert!(!st.pod_create_headers[0].contains_key("traceparent"));
    assert!(st
        .exec_shells
        .iter()
        .all(|s| !s.contains("TRACEPARENT") && !s.contains("OTEL_EXPORTER_OTLP_ENDPOINT")));
}

#[tokio::test]
async fn sandbox_check_exports_otlp_traces_and_delta_metrics_with_propagation() {
    let (otlp_url, otlp_cap) = start_otlp_receiver().await;
    let tmp = TempDir::new("sandbox-e2e");
    let img = "sha256:2222222222222222222222222222222222222222222222222222222222222222";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "build": {
                "run": ["echo", "building"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64",
                "outputs": [
                    { "name": "digest-val", "kind": "value" }
                ]
            }
        }
    });
    let (repo_dir, sha) = init_simple_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());
    let task_file_b64 = BASE64.encode(serde_json::to_vec(&task_file).unwrap());
    let plan_json_b64 = BASE64.encode(
        serde_json::to_vec(&json!({
            "version": 2,
            "commit": sha,
            "keyVersion": "2:sha256",
            "order": ["build"],
            "tasks": {
                "build": {
                    "workHash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                    "key": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                    "image": img,
                    "platform": "linux/amd64",
                    "inputs": [],
                    "run": ["echo", "building"],
                    "outputs": [{ "name": "digest-val", "kind": "value" }]
                }
            }
        }))
        .unwrap(),
    );
    let output_val_b64 = BASE64.encode(b"v1.2.3\n");

    let parent_trace_id = "4bf92f3577b34da6a3ce929d0e0e4736";
    let parent_span_id = "00f067aa0ba902b7";
    let parent_tp = format!("00-{parent_trace_id}-{parent_span_id}-01");

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        next_pod: usize,
        next_exec: usize,
        pod_traceparents: Vec<Option<String>>,
        exec_calls: Vec<(Option<String>, String)>,
        reported_plans: usize,
        reported_checks: usize,
    }
    let state = Arc::new(Mutex::new(State::default()));
    {
        let mut st = state.lock().unwrap();
        st.claims.push_back(json!({
            "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-e2e", "changeId": "chg-42", "sha": sha },
            "repository": "acme/demo",
            "gitCloneUrl": clone_url,
            "sha": sha,
            "tier": "pr",
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "lease-plan",
            "traceparent": parent_tp
        }));
        st.claims.push_back(json!({
            "check": { "id": "chk-build", "name": "build", "pipelineRunId": "run-e2e", "changeId": "chg-42", "sha": sha },
            "repository": "acme/demo",
            "gitCloneUrl": clone_url,
            "sha": sha,
            "tier": "pr",
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [
                { "task": "upstream", "output": "ver", "value": "1.0.0" }
            ],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "lease-build",
            "traceparent": parent_tp
        }));
    }

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-otel" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/plan") => {
                st.reported_plans += 1;
                HttpResponse::json(
                    200,
                    json!({ "data": { "queuedCount": 1, "reusedCount": 0 } }),
                )
            }
            ("POST", p) if p.ends_with("/report") => {
                st.reported_checks += 1;
                HttpResponse::json(200, json!({ "data": { "id": "chk-build" } }))
            }
            ("POST", p) if p.ends_with("/log") => HttpResponse::json(
                200,
                json!({ "data": { "nextOffset": 0, "bytesStored": 0 } }),
            ),
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let pods_st = Arc::clone(&state);
    let pods_url = start_server(move |req| {
        let mut st = pods_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                HttpResponse::json(200, json!({ "data": { "profiles": [{ "profileId": "mock-pod" }] } }))
            }
            ("POST", "/api/v1/templates") => {
                HttpResponse::json(201, json!({ "data": { "id": "tpl-1", "name": "n", "digest": "d", "imageRef": "i" } }))
            }
            ("POST", "/api/v1/pods") => {
                st.next_pod += 1;
                let pod_id = format!("pod-{}", st.next_pod);
                st.pod_traceparents
                    .push(req.headers.get("traceparent").cloned());
                HttpResponse::json(202, json!({ "data": { "podId": pod_id } }))
            }
            ("GET", p) if p.starts_with("/api/v1/pods/") && !p[13..].contains('/') => {
                let id = p.trim_start_matches("/api/v1/pods/");
                HttpResponse::json(
                    200,
                    json!({ "data": { "id": id, "state": "running", "runtimeEpoch": 1, "readiness": { "commandsReady": true } } }),
                )
            }
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                let id = p.trim_start_matches("/api/v1/pods/");
                HttpResponse::json(200, json!({ "data": { "podId": id, "state": "terminated" } }))
            }
            ("POST", p) if p.ends_with("/transfers") => {
                HttpResponse::json(404, json!({ "error": "transfers unsupported" }))
            }
            ("PUT", p) if p.ends_with("/files") => {
                HttpResponse::json(200, json!({ "data": { "path": "ok" } }))
            }
            ("GET", p) if p.ends_with("/files") => {
                if req.query.contains("plan.json") {
                    HttpResponse::json(
                        200,
                        json!({ "data": { "path": "plan.json", "contentBase64": plan_json_b64 } }),
                    )
                } else if req.query.contains("digest-val") {
                    HttpResponse::json(
                        200,
                        json!({ "data": { "path": ".task-outputs/digest-val", "contentBase64": output_val_b64 } }),
                    )
                } else {
                    HttpResponse::json(
                        200,
                        json!({ "data": { "path": "ci/tasks.json", "contentBase64": task_file_b64 } }),
                    )
                }
            }
            ("POST", p) if p.ends_with("/executions") => {
                st.next_exec += 1;
                let id = format!("exec-{}", st.next_exec);
                let v: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                let shell = v
                    .get("shell")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                st.exec_calls
                    .push((req.headers.get("traceparent").cloned(), shell));
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && !p.ends_with("/events") => {
                let id = p.rsplit('/').next().unwrap_or("exec-1");
                HttpResponse::json(
                    200,
                    json!({ "data": { "id": id, "state": "exited", "exitCode": 0 } }),
                )
            }
            ("GET", p) if p.ends_with("/events") => {
                HttpResponse::text(200, "text/event-stream", "")
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let store_dir = tmp.path().join("store");
    let cfg = sandbox_runner_config(forge_url.clone(), pods_url.clone(), &store_dir);
    let forge = ForgeClient::new(forge_url, None).unwrap();
    let pods = PodsClient::new(pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let telemetry = Telemetry::new(TelemetryConfig {
        endpoint: Some(otlp_url),
        headers: vec![("x-otel-token".into(), "secret-1".into())],
        service_name: "ci-runner-test".into(),
        resource_attributes: vec![("deployment.environment".into(), "test".into())],
        temporality: MetricTemporality::Delta,
        task_otel_endpoint: Some("http://otel-proxy.internal:4318".into()),
    });

    let mut runner = Runner::with_clients(cfg, forge, pods).with_telemetry(telemetry);
    let processed = runner.run().await.expect("runner succeeds");
    assert_eq!(processed, 2);

    let st = state.lock().unwrap();
    assert_eq!(st.reported_plans, 1);
    assert_eq!(st.reported_checks, 1);

    let cap = otlp_cap.lock().unwrap();
    assert!(!cap.trace_requests.is_empty(), "expected /v1/traces posts");
    assert!(
        !cap.metric_requests.is_empty(),
        "expected /v1/metrics posts"
    );

    // Verify custom OTLP headers and resource attributes.
    for (hdrs, payload) in &cap.trace_requests {
        assert_eq!(
            hdrs.get("x-otel-token").map(String::as_str),
            Some("secret-1")
        );
        let res_attrs = payload["resourceSpans"][0]["resource"]["attributes"]
            .as_array()
            .unwrap();
        assert_eq!(attr_str(res_attrs, "service.name"), Some("ci-runner-test"));
        assert_eq!(attr_str(res_attrs, "deployment.environment"), Some("test"));
    }
    for (hdrs, _) in &cap.metric_requests {
        assert_eq!(
            hdrs.get("x-otel-token").map(String::as_str),
            Some("secret-1")
        );
    }

    // Verify spans and W3C traceparent linkage.
    let spans = collect_spans(&cap);
    let span_names: BTreeSet<&str> = spans
        .iter()
        .filter_map(|s| s.get("name").and_then(Value::as_str))
        .collect();
    for required in [
        "ci.plan",
        "ci.check",
        "ci.bundle.fetch",
        "ci.bundle.prepare",
        "ci.pod.provision",
        "ci.outputs.restore",
        "ci.task.execute",
        "ci.outputs.upload",
        "ci.check.report",
    ] {
        assert!(
            span_names.contains(required),
            "missing required span {required:?}; got {span_names:?}"
        );
    }

    let check_span = spans
        .iter()
        .find(|s| s.get("name").and_then(Value::as_str) == Some("ci.check"))
        .expect("ci.check span");
    assert_eq!(
        check_span.get("traceId").and_then(Value::as_str),
        Some(parent_trace_id)
    );
    assert_eq!(
        check_span.get("parentSpanId").and_then(Value::as_str),
        Some(parent_span_id)
    );
    let check_attrs = check_span["attributes"].as_array().unwrap();
    assert_eq!(attr_str(check_attrs, "ci.task.name"), Some("build"));
    assert_eq!(attr_str(check_attrs, "ci.task.tier"), Some("pr"));
    assert_eq!(attr_str(check_attrs, "ci.check.id"), Some("chk-build"));
    assert_eq!(attr_str(check_attrs, "ci.change.id"), Some("chg-42"));
    assert_eq!(attr_str(check_attrs, "ci.sha"), Some(sha.as_str()));
    assert_eq!(
        attr_str(check_attrs, "ci.runner.name"),
        Some("runner-otel-1")
    );
    assert_eq!(
        attr_str(check_attrs, "ci.runner.pool"),
        Some("linux-default")
    );
    assert_eq!(attr_str(check_attrs, "ci.executor"), Some("sandbox"));
    assert_eq!(attr_str(check_attrs, "ci.check.outcome"), Some("passed"));
    assert_eq!(attr_bool(check_attrs, "ci.check.reused"), Some(false));

    // Verify phase span attributes.
    let bundle_spans: Vec<&Value> = spans
        .iter()
        .filter(|s| s.get("name").and_then(Value::as_str) == Some("ci.bundle.fetch"))
        .collect();
    assert_eq!(bundle_spans.len(), 2);
    // First check builds the bundle (cache miss); second reuses it (cache hit).
    let hits: Vec<bool> = bundle_spans
        .iter()
        .map(|s| attr_bool(s["attributes"].as_array().unwrap(), "ci.cache.hit").unwrap())
        .collect();
    assert_eq!(hits, vec![false, true]);
    assert!(
        attr_int(
            bundle_spans[0]["attributes"].as_array().unwrap(),
            "ci.transfer.bytes"
        )
        .unwrap()
            > 0
    );

    let restore_span = spans
        .iter()
        .find(|s| s.get("name").and_then(Value::as_str) == Some("ci.outputs.restore"))
        .unwrap();
    assert_eq!(
        attr_int(
            restore_span["attributes"].as_array().unwrap(),
            "ci.artifact.count"
        ),
        Some(1)
    );
    assert!(
        attr_int(
            restore_span["attributes"].as_array().unwrap(),
            "ci.transfer.bytes"
        )
        .unwrap()
            > 0
    );

    let upload_span = spans
        .iter()
        .find(|s| s.get("name").and_then(Value::as_str) == Some("ci.outputs.upload"))
        .unwrap();
    assert_eq!(
        attr_int(
            upload_span["attributes"].as_array().unwrap(),
            "ci.artifact.count"
        ),
        Some(1)
    );
    assert!(
        attr_int(
            upload_span["attributes"].as_array().unwrap(),
            "ci.transfer.bytes"
        )
        .unwrap()
            > 0
    );

    // Verify HTTP `traceparent` propagation to pods backend and task shell env injection.
    assert_eq!(st.pod_traceparents.len(), 2);
    for tp_opt in &st.pod_traceparents {
        let tp = tp_opt.as_deref().expect("traceparent header on POST /pods");
        let parsed = parse_traceparent(tp).expect("valid traceparent header");
        assert_eq!(parsed.trace_id, parent_trace_id);
        assert!(spans.iter().any(|s| {
            s.get("name").and_then(Value::as_str) == Some("ci.pod.provision")
                && s.get("spanId").and_then(Value::as_str) == Some(parsed.span_id.as_str())
        }));
    }

    let task_exec = st
        .exec_calls
        .iter()
        .find(|(_, shell)| shell.contains("building"))
        .expect("task execution call");
    let exec_tp = task_exec
        .0
        .as_deref()
        .expect("traceparent header on POST /executions");
    let parsed_exec_tp = parse_traceparent(exec_tp).expect("valid exec traceparent");
    assert_eq!(parsed_exec_tp.trace_id, parent_trace_id);
    assert!(task_exec
        .1
        .contains(&format!("export TRACEPARENT='{exec_tp}'")));
    assert!(task_exec
        .1
        .contains("export OTEL_EXPORTER_OTLP_ENDPOINT='http://otel-proxy.internal:4318'"));

    // Verify all 5 standardized metrics, delta temporality (1), and zero high-cardinality labels.
    let metrics = collect_metrics(&cap);
    let metric_names: BTreeSet<&str> = metrics
        .iter()
        .filter_map(|m| m.get("name").and_then(Value::as_str))
        .collect();
    for required in [
        "ci.check.duration",
        "ci.plan.duration",
        "ci.phase.duration",
        "ci.transfer.bytes",
        "ci.checks.total",
    ] {
        assert!(
            metric_names.contains(required),
            "missing required metric {required:?}; got {metric_names:?}"
        );
    }

    let forbidden_labels: BTreeSet<&str> = [
        "ci.check.id",
        "ci.change.id",
        "ci.sha",
        "ci.task.name",
        "ci.runner.name",
    ]
    .into_iter()
    .collect();

    for m in &metrics {
        let name = m["name"].as_str().unwrap();
        let (temp, dps) = if let Some(h) = m.get("histogram") {
            (
                h["aggregationTemporality"].as_u64().unwrap(),
                h["dataPoints"].as_array().unwrap(),
            )
        } else {
            let s = m.get("sum").unwrap();
            (
                s["aggregationTemporality"].as_u64().unwrap(),
                s["dataPoints"].as_array().unwrap(),
            )
        };
        assert_eq!(temp, 1, "expected delta temporality (1) for {name}");
        for dp in dps {
            let attrs = dp["attributes"].as_array().unwrap();
            for a in attrs {
                let k = a["key"].as_str().unwrap();
                assert!(
                    !forbidden_labels.contains(k),
                    "high-cardinality label {k:?} leaked onto metric {name}"
                );
            }
        }
    }
}

#[tokio::test]
async fn host_check_injects_traceparent_and_exports_cumulative_metrics() {
    let (otlp_url, otlp_cap) = start_otlp_receiver().await;
    let tmp = TempDir::new("host-e2e");
    let toolchain = "sha256:3333333333333333333333333333333333333333333333333333333333333333";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "trace-echo": {
                "run": [
                    "sh",
                    "-c",
                    "printf '%s|%s\n' \"$TRACEPARENT\" \"$OTEL_EXPORTER_OTLP_ENDPOINT\" > \"$TASK_OUTPUTS/trace-info\""
                ],
                "hermetic": true,
                "toolchain": toolchain,
                "platform": "darwin/arm64",
                "outputs": [
                    { "name": "trace-info", "kind": "value" }
                ]
            }
        }
    });
    let (repo_dir, sha) = init_simple_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());
    let parent_trace_id = "abcdef0123456789abcdef0123456789";
    let parent_span_id = "1122334455667788";
    let parent_tp = format!("00-{parent_trace_id}-{parent_span_id}-01");

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        reported_outputs: Vec<Value>,
    }
    let state = Arc::new(Mutex::new(State::default()));
    state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-host-otel", "name": "trace-echo", "pipelineRunId": "run-h", "changeId": "chg-h", "sha": sha },
        "repository": "acme/host-demo",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "tier": "rc",
        "toolchain": toolchain,
        "platform": "darwin/arm64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-host-otel",
        "traceparent": parent_tp
    }));

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-host" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                if let Some(outs) = body.get("outputs").and_then(Value::as_array) {
                    st.reported_outputs.extend(outs.iter().cloned());
                }
                HttpResponse::json(200, json!({ "data": { "id": "chk-host-otel" } }))
            }
            ("POST", p) if p.ends_with("/log") => HttpResponse::json(
                200,
                json!({ "data": { "nextOffset": 0, "bytesStored": 0 } }),
            ),
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let store_dir = tmp.path().join("store");
    let work_dir = tmp.path().join("work");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Host,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: String::new(),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        image_map: BTreeMap::new(),
        workspace_dir: "/workspace".into(),
        pod_ready_timeout_secs: 30,
        inline_file_limit_bytes: 1_048_576,
        toolchain_digest: Some(toolchain.into()),
        host_workdir: Some(work_dir),
        host_env_allow: Vec::new(),
        name: "host-otel-1".into(),
        trust_class: "macos-pool".into(),
        platform: "darwin/arm64".into(),
        labels: Vec::new(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store_dir.clone(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        cores: 2,
        memory_gb: 4,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        poll_interval_ms: 10,
        git_mode: GitMode::Bundle,
        once: true,
    };

    let forge = ForgeClient::new(forge_url, None).unwrap();
    let store = Arc::new(LocalFileStore::new(&store_dir));
    let telemetry = Telemetry::new(TelemetryConfig {
        endpoint: Some(otlp_url),
        headers: Vec::new(),
        service_name: "host-runner-test".into(),
        resource_attributes: Vec::new(),
        temporality: MetricTemporality::Cumulative,
        task_otel_endpoint: Some("http://127.0.0.1:4318".into()),
    });

    let mut runner = Runner::with_forge_and_store(cfg, forge, store).with_telemetry(telemetry);
    let processed = runner.run().await.expect("host runner succeeds");
    assert_eq!(processed, 1);

    let st = state.lock().unwrap();
    assert_eq!(st.reported_outputs.len(), 1);
    let val = st.reported_outputs[0]["value"].as_str().unwrap();
    let (injected_tp, injected_ep) = val.split_once('|').expect("pipe-delimited env output");
    let parsed_tp = parse_traceparent(injected_tp).expect("valid TRACEPARENT in host process");
    assert_eq!(parsed_tp.trace_id, parent_trace_id);
    assert_ne!(parsed_tp.span_id, parent_span_id);
    assert_eq!(injected_ep, "http://127.0.0.1:4318");

    let cap = otlp_cap.lock().unwrap();
    let spans = collect_spans(&cap);
    assert!(spans.iter().any(|s| {
        s.get("name").and_then(Value::as_str) == Some("ci.task.execute")
            && s.get("spanId").and_then(Value::as_str) == Some(parsed_tp.span_id.as_str())
    }));

    let metrics = collect_metrics(&cap);
    let check_dur = metrics
        .iter()
        .find(|m| m["name"].as_str() == Some("ci.check.duration"))
        .expect("ci.check.duration metric");
    assert_eq!(check_dur["histogram"]["aggregationTemporality"], json!(2));
    let dp_attrs = check_dur["histogram"]["dataPoints"][0]["attributes"]
        .as_array()
        .unwrap();
    assert_eq!(attr_str(dp_attrs, "ci.executor"), Some("host"));
    assert_eq!(attr_str(dp_attrs, "ci.runner.pool"), Some("macos-pool"));
    assert_eq!(attr_str(dp_attrs, "ci.task.tier"), Some("rc"));
}

#[tokio::test]
async fn unreachable_otlp_endpoint_never_fails_check() {
    // Bind and immediately drop a TCP listener to obtain an unused localhost port.
    let dead_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let dead_addr = dead_listener.local_addr().unwrap();
    drop(dead_listener);

    let tmp = TempDir::new("unreachable");
    let img = "sha256:4444444444444444444444444444444444444444444444444444444444444444";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "smoke": {
                "run": ["echo", "ok"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64"
            }
        }
    });
    let (repo_dir, sha) = init_simple_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());
    let task_file_b64 = BASE64.encode(serde_json::to_vec(&task_file).unwrap());

    let claims = Arc::new(Mutex::new(VecDeque::from([json!({
        "check": { "id": "chk-unreach", "name": "smoke", "pipelineRunId": "run-u", "sha": sha },
        "repository": "acme/demo",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-u"
    })])));
    let reported_ok = Arc::new(AtomicUsize::new(0));

    let claims_f = Arc::clone(&claims);
    let rep_f = Arc::clone(&reported_ok);
    let forge_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => {
            HttpResponse::json(201, json!({ "data": { "id": "r-u" } }))
        }
        ("POST", "/api/runners/claim") => {
            let next = claims_f.lock().unwrap().pop_front().unwrap_or(Value::Null);
            HttpResponse::json(200, json!({ "data": next }))
        }
        ("POST", p) if p.ends_with("/report") => {
            let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
            if body.get("result").and_then(Value::as_str) == Some("passed") {
                rep_f.fetch_add(1, Ordering::Relaxed);
            }
            HttpResponse::json(200, json!({ "data": { "id": "chk-unreach" } }))
        }
        ("POST", p) if p.ends_with("/log") => HttpResponse::json(
            200,
            json!({ "data": { "nextOffset": 0, "bytesStored": 0 } }),
        ),
        ("POST", p) if p.ends_with("/heartbeat") => {
            HttpResponse::json(200, json!({ "data": { "ok": true } }))
        }
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    })
    .await;

    let pods_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => {
            HttpResponse::json(200, json!({ "data": { "profiles": [{ "profileId": "mock" }] } }))
        }
        ("POST", "/api/v1/templates") => {
            HttpResponse::json(201, json!({ "data": { "id": "tpl-1", "name": "n", "digest": "d", "imageRef": "i" } }))
        }
        ("POST", "/api/v1/pods") => {
            HttpResponse::json(202, json!({ "data": { "podId": "pod-1" } }))
        }
        ("GET", "/api/v1/pods/pod-1") => HttpResponse::json(
            200,
            json!({ "data": { "id": "pod-1", "state": "running", "runtimeEpoch": 1, "readiness": { "commandsReady": true } } }),
        ),
        ("DELETE", "/api/v1/pods/pod-1") => {
            HttpResponse::json(200, json!({ "data": { "podId": "pod-1", "state": "terminated" } }))
        }
        ("PUT", "/api/v1/pods/pod-1/files") => {
            HttpResponse::json(200, json!({ "data": { "path": "ok" } }))
        }
        ("GET", "/api/v1/pods/pod-1/files") => {
            HttpResponse::json(200, json!({ "data": { "path": "ci/tasks.json", "contentBase64": task_file_b64 } }))
        }
        ("POST", "/api/v1/pods/pod-1/executions") => {
            HttpResponse::json(201, json!({ "data": { "id": "exec-1", "state": "running" } }))
        }
        ("GET", "/api/v1/pods/pod-1/executions/exec-1") => {
            HttpResponse::json(200, json!({ "data": { "id": "exec-1", "state": "exited", "exitCode": 0 } }))
        }
        ("GET", "/api/v1/pods/pod-1/executions/exec-1/events") => {
            HttpResponse::text(200, "text/event-stream", "")
        }
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    })
    .await;

    let store_dir = tmp.path().join("store");
    let cfg = sandbox_runner_config(forge_url.clone(), pods_url.clone(), &store_dir);
    let forge = ForgeClient::new(forge_url, None).unwrap();
    let pods = PodsClient::new(pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let telemetry = Telemetry::new(TelemetryConfig {
        endpoint: Some(format!("http://{dead_addr}")),
        ..TelemetryConfig::default()
    });

    let mut runner = Runner::with_clients(cfg, forge, pods).with_telemetry(telemetry);
    let processed = runner
        .run()
        .await
        .expect("check succeeds despite dead OTLP");
    assert_eq!(processed, 1);
    assert_eq!(reported_ok.load(Ordering::Relaxed), 1);
}

#[tokio::test]
async fn host_test_reports_export_otel_metrics_and_span_attributes_for_pass_and_fail() {
    let (otlp_url, otlp_cap) = start_otlp_receiver().await;
    let tmp = TempDir::new("host-junit-otel");
    let toolchain = "sha256:5555555555555555555555555555555555555555555555555555555555555555";

    let pass_xml = r#"<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="unit" tests="3" failures="0" errors="0" skipped="1">
  <testcase classname="math" name="add" time="0.125"/>
  <testcase classname="math" name="sub" time="0.200"/>
  <testcase classname="math" name="slow" time="0.100"><skipped message="slow test"/></testcase>
</testsuite>"#;

    let fail_xml = r#"<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="integration" tests="4" failures="1" errors="1" skipped="1">
  <testcase classname="api" name="ok" time="0.250"/>
  <testcase classname="api" name="bad" time="0.500"><failure message="boom"/></testcase>
  <testcase classname="api" name="err" time="0.400"><error message="panic"/></testcase>
  <testcase classname="api" name="skip" time="0.100"><skipped message="missing fixture"/></testcase>
</testsuite>"#;

    let task_file = json!({
        "version": 2,
        "tasks": {
            "unit-pass": {
                "run": [
                    "sh",
                    "-c",
                    format!("mkdir -p reports && cat <<'XML' > reports/junit.xml\n{pass_xml}\nXML")
                ],
                "hermetic": true,
                "toolchain": toolchain,
                "platform": "darwin/arm64",
                "testReports": [
                    {
                        "format": "junit",
                        "paths": ["reports/junit.xml"],
                        "minTests": 2,
                        "minPassed": 2,
                        "forbidSkipPatterns": ["missing fixture"]
                    }
                ]
            },
            "unit-fail-assertion": {
                "run": [
                    "sh",
                    "-c",
                    format!("mkdir -p reports && cat <<'XML' > reports/junit.xml\n{fail_xml}\nXML")
                ],
                "hermetic": true,
                "toolchain": toolchain,
                "platform": "darwin/arm64",
                "testReports": [
                    {
                        "format": "junit",
                        "paths": ["reports/junit.xml"],
                        "minTests": 2,
                        "minPassed": 2,
                        "forbidSkipPatterns": ["missing fixture"]
                    }
                ]
            }
        }
    });
    let (repo_dir, sha) = init_simple_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        reported: Vec<(String, String)>,
    }
    let state = Arc::new(Mutex::new(State::default()));
    {
        let mut st = state.lock().unwrap();
        st.claims.push_back(json!({
            "check": { "id": "chk-pass", "name": "unit-pass", "pipelineRunId": "run-j", "sha": sha },
            "repository": "acme/junit-demo",
            "gitCloneUrl": clone_url,
            "sha": sha,
            "tier": "pr",
            "toolchain": toolchain,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "lease-pass"
        }));
        st.claims.push_back(json!({
            "check": { "id": "chk-fail", "name": "unit-fail-assertion", "pipelineRunId": "run-j", "sha": sha },
            "repository": "acme/junit-demo",
            "gitCloneUrl": clone_url,
            "sha": sha,
            "tier": "pr",
            "toolchain": toolchain,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "lease-fail"
        }));
    }

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-junit" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                let id = p
                    .trim_start_matches("/api/checks/")
                    .trim_end_matches("/report")
                    .to_string();
                let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                let result = body
                    .get("result")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                st.reported.push((id.clone(), result));
                HttpResponse::json(200, json!({ "data": { "id": id } }))
            }
            ("POST", p) if p.ends_with("/log") => HttpResponse::json(
                200,
                json!({ "data": { "nextOffset": 0, "bytesStored": 0 } }),
            ),
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let store_dir = tmp.path().join("store");
    let work_dir = tmp.path().join("work");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Host,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: String::new(),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        image_map: BTreeMap::new(),
        workspace_dir: "/workspace".into(),
        pod_ready_timeout_secs: 30,
        inline_file_limit_bytes: 1_048_576,
        toolchain_digest: Some(toolchain.into()),
        host_workdir: Some(work_dir),
        host_env_allow: Vec::new(),
        name: "host-junit-otel".into(),
        trust_class: "ci".into(),
        platform: "darwin/arm64".into(),
        labels: Vec::new(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store_dir.clone(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        cores: 2,
        memory_gb: 4,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        poll_interval_ms: 10,
        git_mode: GitMode::Bundle,
        once: true,
    };

    let forge = ForgeClient::new(forge_url, None).unwrap();
    let store = Arc::new(LocalFileStore::new(&store_dir));
    let telemetry = Telemetry::new(TelemetryConfig {
        endpoint: Some(otlp_url),
        service_name: "junit-otel-test".into(),
        ..TelemetryConfig::default()
    });
    let mut runner = Runner::with_forge_and_store(cfg, forge, store).with_telemetry(telemetry);
    let processed = runner.run().await.expect("runner completes both checks");
    assert_eq!(processed, 2);

    let st = state.lock().unwrap();
    assert_eq!(
        st.reported,
        vec![
            ("chk-pass".to_string(), "passed".to_string()),
            ("chk-fail".to_string(), "failed".to_string()),
        ]
    );

    let cap = otlp_cap.lock().unwrap();
    let spans = collect_spans(&cap);
    let find_check_span = |check_id: &str| {
        spans
            .iter()
            .find(|s| {
                s.get("name").and_then(Value::as_str) == Some("ci.check")
                    && s.get("attributes")
                        .and_then(Value::as_array)
                        .is_some_and(|a| attr_str(a, "ci.check.id") == Some(check_id))
            })
            .expect("missing ci.check span")
    };

    let pass_attrs = find_check_span("chk-pass")["attributes"]
        .as_array()
        .unwrap();
    assert_eq!(attr_int(pass_attrs, "ci.test.total"), Some(3));
    assert_eq!(attr_int(pass_attrs, "ci.test.passed"), Some(2));
    assert_eq!(attr_int(pass_attrs, "ci.test.failed"), Some(0));
    assert_eq!(attr_int(pass_attrs, "ci.test.errors"), Some(0));
    assert_eq!(attr_int(pass_attrs, "ci.test.skipped"), Some(1));
    assert_eq!(attr_int(pass_attrs, "ci.test.duration_ms"), Some(425));
    assert_eq!(
        attr_bool(pass_attrs, "ci.test.assertion_passed"),
        Some(true)
    );

    let fail_attrs = find_check_span("chk-fail")["attributes"]
        .as_array()
        .unwrap();
    assert_eq!(attr_int(fail_attrs, "ci.test.total"), Some(4));
    assert_eq!(attr_int(fail_attrs, "ci.test.passed"), Some(1));
    assert_eq!(attr_int(fail_attrs, "ci.test.failed"), Some(1));
    assert_eq!(attr_int(fail_attrs, "ci.test.errors"), Some(1));
    assert_eq!(attr_int(fail_attrs, "ci.test.skipped"), Some(1));
    assert_eq!(attr_int(fail_attrs, "ci.test.duration_ms"), Some(1250));
    assert_eq!(
        attr_bool(fail_attrs, "ci.test.assertion_passed"),
        Some(false)
    );

    let metrics = collect_metrics(&cap);
    let mut case_totals: BTreeMap<(String, String), i64> = BTreeMap::new();
    let mut dur_count: u64 = 0;
    let mut dur_sum: f64 = 0.0;
    let mut saw_dur_bounds = false;

    for m in &metrics {
        match m["name"].as_str() {
            Some("superschematic.ci.test.cases") => {
                assert_eq!(m["unit"].as_str(), Some("{test}"));
                let sum = m["sum"].as_object().expect("sum metric");
                assert_eq!(sum["isMonotonic"], json!(true));
                for dp in sum["dataPoints"].as_array().unwrap() {
                    let attrs = dp["attributes"].as_array().unwrap();
                    let keys: BTreeSet<&str> =
                        attrs.iter().map(|a| a["key"].as_str().unwrap()).collect();
                    assert_eq!(
                        keys,
                        BTreeSet::from(["outcome", "format"]),
                        "unexpected metric labels on superschematic.ci.test.cases: {keys:?}"
                    );
                    let outcome = attr_str(attrs, "outcome").unwrap().to_string();
                    let format = attr_str(attrs, "format").unwrap().to_string();
                    let val: i64 = dp["asInt"].as_str().unwrap().parse().unwrap();
                    *case_totals.entry((outcome, format)).or_default() += val;
                }
            }
            Some("superschematic.ci.test.duration") => {
                assert_eq!(m["unit"].as_str(), Some("ms"));
                let hist = m["histogram"].as_object().expect("histogram metric");
                for dp in hist["dataPoints"].as_array().unwrap() {
                    let attrs = dp["attributes"].as_array().unwrap();
                    let keys: BTreeSet<&str> =
                        attrs.iter().map(|a| a["key"].as_str().unwrap()).collect();
                    assert_eq!(
                        keys,
                        BTreeSet::from(["format"]),
                        "unexpected metric labels on superschematic.ci.test.duration: {keys:?}"
                    );
                    assert_eq!(attr_str(attrs, "format"), Some("junit"));
                    dur_count += dp["count"].as_str().unwrap().parse::<u64>().unwrap();
                    dur_sum += dp["sum"].as_f64().unwrap();
                    let bounds = dp["explicitBounds"].as_array().unwrap();
                    assert!(
                        bounds.first().and_then(Value::as_f64) == Some(1.0)
                            && bounds.last().and_then(Value::as_f64) == Some(300_000.0),
                        "expected millisecond bucket bounds, got {bounds:?}"
                    );
                    saw_dur_bounds = true;
                }
            }
            _ => {}
        }
    }

    assert_eq!(
        case_totals,
        BTreeMap::from([
            (("error".into(), "junit".into()), 1),
            (("failed".into(), "junit".into()), 1),
            (("passed".into(), "junit".into()), 3),
            (("skipped".into(), "junit".into()), 2),
        ])
    );
    assert_eq!(dur_count, 2);
    assert!((dur_sum - 1675.0).abs() < 1e-6, "dur_sum={dur_sum}");
    assert!(saw_dur_bounds);
}

#[tokio::test]
async fn sandbox_test_reports_export_otel_metrics_and_span_attributes() {
    let (otlp_url, otlp_cap) = start_otlp_receiver().await;
    let tmp = TempDir::new("sandbox-junit-otel");
    let img = "sha256:6666666666666666666666666666666666666666666666666666666666666666";

    let task_file = json!({
        "version": 2,
        "tasks": {
            "suite": {
                "run": ["echo", "ran"],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64",
                "testReports": [
                    {
                        "format": "junit",
                        "paths": ["reports/junit.xml"],
                        "minTests": 5
                    }
                ]
            }
        }
    });
    let (repo_dir, sha) = init_simple_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());
    let task_file_b64 = BASE64.encode(serde_json::to_vec(&task_file).unwrap());

    // Build a real .tar.gz containing reports/junit.xml to serve from mock pod.
    let stage_dir = tmp.path().join("stage");
    fs::create_dir_all(stage_dir.join("reports")).unwrap();
    fs::write(
        stage_dir.join("reports/junit.xml"),
        r#"<testsuite name="pod" tests="2"><testcase name="a" time="0.075"/><testcase name="b" time="0.025"><skipped message="env"/></testcase></testsuite>"#,
    )
    .unwrap();
    let archive_path = tmp.path().join("reports.tar.gz");
    let tar_status = Command::new("tar")
        .arg("-czf")
        .arg(&archive_path)
        .arg("-C")
        .arg(&stage_dir)
        .arg("reports/junit.xml")
        .status()
        .expect("run tar");
    assert!(tar_status.success());
    let archive_bytes = fs::read(&archive_path).unwrap();
    let archive_len = archive_bytes.len();
    let archive_b64 = BASE64.encode(&archive_bytes);

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        next_exec: usize,
        exec_logs: HashMap<String, String>,
        reported_result: Option<String>,
    }
    let state = Arc::new(Mutex::new(State::default()));
    state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-pod-otel", "name": "suite", "pipelineRunId": "run-po", "sha": sha },
        "repository": "acme/demo",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "tier": "pr",
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-po"
    }));

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-po" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                st.reported_result = body.get("result").and_then(Value::as_str).map(String::from);
                HttpResponse::json(200, json!({ "data": { "id": "chk-pod-otel" } }))
            }
            ("POST", p) if p.ends_with("/log") => HttpResponse::json(
                200,
                json!({ "data": { "nextOffset": 0, "bytesStored": 0 } }),
            ),
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let pods_st = Arc::clone(&state);
    let pods_url = start_server(move |req| {
        let mut st = pods_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                HttpResponse::json(200, json!({ "data": { "profiles": [{ "profileId": "mock" }] } }))
            }
            ("POST", "/api/v1/templates") => {
                HttpResponse::json(201, json!({ "data": { "id": "tpl-1", "name": "n", "digest": "d", "imageRef": "i" } }))
            }
            ("POST", "/api/v1/pods") => {
                HttpResponse::json(202, json!({ "data": { "podId": "pod-1" } }))
            }
            ("GET", "/api/v1/pods/pod-1") => HttpResponse::json(
                200,
                json!({ "data": { "id": "pod-1", "state": "running", "runtimeEpoch": 1, "readiness": { "commandsReady": true } } }),
            ),
            ("DELETE", "/api/v1/pods/pod-1") => {
                HttpResponse::json(200, json!({ "data": { "podId": "pod-1", "state": "terminated" } }))
            }
            ("PUT", "/api/v1/pods/pod-1/files") => {
                HttpResponse::json(200, json!({ "data": { "path": "ok" } }))
            }
            ("GET", "/api/v1/pods/pod-1/files") => {
                if req.query.contains(".test-reports.tar.gz") {
                    HttpResponse::json(
                        200,
                        json!({ "data": { "path": ".test-reports.tar.gz", "contentBase64": archive_b64 } }),
                    )
                } else {
                    HttpResponse::json(
                        200,
                        json!({ "data": { "path": "ci/tasks.json", "contentBase64": task_file_b64 } }),
                    )
                }
            }
            ("POST", "/api/v1/pods/pod-1/executions") => {
                st.next_exec += 1;
                let id = format!("exec-{}", st.next_exec);
                let v: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                let shell = v.get("shell").and_then(Value::as_str).unwrap_or("");
                if shell.contains(".test-reports.tar.gz") {
                    st.exec_logs.insert(
                        id.clone(),
                        format!(
                            "id: 1\ndata: {{\"payload\":\"__TASKS_RUNNER_ARCHIVE_BYTES__={archive_len}\\n\",\"encoding\":\"utf8\"}}\n\n"
                        ),
                    );
                }
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && !p.ends_with("/events") => {
                let id = p.rsplit('/').next().unwrap_or("exec-1");
                HttpResponse::json(
                    200,
                    json!({ "data": { "id": id, "state": "exited", "exitCode": 0 } }),
                )
            }
            ("GET", p) if p.ends_with("/events") => {
                let id = p
                    .trim_end_matches("/events")
                    .rsplit('/')
                    .next()
                    .unwrap_or("");
                let sse = st.exec_logs.get(id).cloned().unwrap_or_default();
                HttpResponse::text(200, "text/event-stream", sse)
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let store_dir = tmp.path().join("store");
    let cfg = sandbox_runner_config(forge_url.clone(), pods_url.clone(), &store_dir);
    let forge = ForgeClient::new(forge_url, None).unwrap();
    let pods = PodsClient::new(pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let telemetry = Telemetry::new(TelemetryConfig {
        endpoint: Some(otlp_url),
        service_name: "sandbox-junit-otel".into(),
        ..TelemetryConfig::default()
    });
    let mut runner = Runner::with_clients(cfg, forge, pods).with_telemetry(telemetry);
    let processed = runner.run().await.expect("sandbox runner completes");
    assert_eq!(processed, 1);
    assert_eq!(
        state.lock().unwrap().reported_result.as_deref(),
        Some("failed")
    );

    let cap = otlp_cap.lock().unwrap();
    let spans = collect_spans(&cap);
    let check_span = spans
        .iter()
        .find(|s| s.get("name").and_then(Value::as_str) == Some("ci.check"))
        .expect("ci.check span");
    let attrs = check_span["attributes"].as_array().unwrap();
    assert_eq!(attr_int(attrs, "ci.test.total"), Some(2));
    assert_eq!(attr_int(attrs, "ci.test.passed"), Some(1));
    assert_eq!(attr_int(attrs, "ci.test.failed"), Some(0));
    assert_eq!(attr_int(attrs, "ci.test.errors"), Some(0));
    assert_eq!(attr_int(attrs, "ci.test.skipped"), Some(1));
    assert_eq!(attr_int(attrs, "ci.test.duration_ms"), Some(100));
    assert_eq!(attr_bool(attrs, "ci.test.assertion_passed"), Some(false));

    let metrics = collect_metrics(&cap);
    let cases = metrics
        .iter()
        .find(|m| m["name"].as_str() == Some("superschematic.ci.test.cases"))
        .expect("superschematic.ci.test.cases metric");
    assert_eq!(cases["unit"].as_str(), Some("{test}"));
    let case_dps = cases["sum"]["dataPoints"].as_array().unwrap();
    assert_eq!(case_dps.len(), 2);

    let dur = metrics
        .iter()
        .find(|m| m["name"].as_str() == Some("superschematic.ci.test.duration"))
        .expect("superschematic.ci.test.duration metric");
    assert_eq!(dur["unit"].as_str(), Some("ms"));
    let dur_dp = &dur["histogram"]["dataPoints"][0];
    assert_eq!(dur_dp["count"].as_str(), Some("1"));
    assert_eq!(dur_dp["sum"].as_f64(), Some(100.0));
}
