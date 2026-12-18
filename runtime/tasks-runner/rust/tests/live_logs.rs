use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use superschematic_tasks_runner::{
    tail_lines_capped, ExecutorMode, ForgeClient, GitMode, PodsClient, Runner, RunnerConfig,
    DEFAULT_INLINE_FILE_LIMIT_BYTES, FAILURE_SUMMARY_MAX_BYTES, FAILURE_SUMMARY_MAX_LINES,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

const TEST_TOOLCHAIN: &str =
    "sha256:4444444444444444444444444444444444444444444444444444444444444444";

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-live-logs-{prefix}-{}-{n}",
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
    body: Vec<u8>,
}

struct HttpResponse {
    status: u16,
    content_type: String,
    extra_headers: Vec<(String, String)>,
    body: Vec<u8>,
}

impl HttpResponse {
    fn json(status: u16, mut val: Value) -> Self {
        if (200..300).contains(&status) {
            if let Some(obj) = val.as_object_mut() {
                obj.entry("meta".to_string())
                    .or_insert_with(|| json!({ "requestId": "req-live-test" }));
            }
        }
        Self {
            status,
            content_type: String::from("application/json"),
            extra_headers: Vec::new(),
            body: serde_json::to_vec(&val).unwrap(),
        }
    }

    fn sse(body: impl Into<String>, last_seq: Option<i64>) -> Self {
        let mut extra_headers = Vec::new();
        if let Some(seq) = last_seq {
            extra_headers.push((String::from("X-Last-Event-Seq"), seq.to_string()));
        }
        Self {
            status: 200,
            content_type: String::from("text/event-stream"),
            extra_headers,
            body: body.into().into_bytes(),
        }
    }
}

async fn start_server<F>(handler: F) -> String
where
    F: Fn(HttpRequest) -> HttpResponse + Send + Sync + 'static,
{
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind mock");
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
    let mut content_length = 0usize;
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            if k.eq_ignore_ascii_case("content-length") {
                content_length = v.trim().parse().unwrap_or(0);
            }
        }
    }
    let body_start = header_end + 4;
    let mut body = buf[body_start..].to_vec();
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
    let mut head = format!(
        "HTTP/1.1 {} {}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n",
        resp.status,
        reason,
        resp.content_type,
        resp.body.len()
    );
    for (k, v) in &resp.extra_headers {
        head.push_str(&format!("{k}: {v}\r\n"));
    }
    head.push_str("\r\n");
    let _ = stream.write_all(head.as_bytes()).await;
    let _ = stream.write_all(&resp.body).await;
    let _ = stream.shutdown().await;
}

fn query_i64(query: &str, key: &str) -> Option<i64> {
    for pair in query.split('&') {
        if let Some((k, v)) = pair.split_once('=') {
            if k == key {
                return v.parse::<i64>().ok();
            }
        }
    }
    None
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

fn init_test_repo(root: &Path, tasks_json: &str) -> (PathBuf, String) {
    let work = root.join("src-repo");
    fs::create_dir_all(work.join("ci")).unwrap();
    run_git(&work, &["init", "-q", "-b", "main"]);
    run_git(&work, &["config", "user.name", "Test"]);
    run_git(&work, &["config", "user.email", "test@example.com"]);
    fs::write(work.join("ci/tasks.json"), tasks_json).unwrap();
    fs::write(work.join("src.txt"), "hello\n").unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "initial"]);
    let sha = run_git(&work, &["rev-parse", "HEAD"]);

    let bare = root.join("origin.git");
    run_git(
        root,
        &[
            "clone",
            "--bare",
            "-q",
            work.to_str().unwrap(),
            bare.to_str().unwrap(),
        ],
    );
    (bare, sha)
}

#[derive(Debug, Clone)]
struct RecordedLogChunk {
    offset: i64,
    chunk: String,
    is_final: Option<bool>,
    received_at: Instant,
}

#[derive(Default)]
struct LiveForgeState {
    claims: VecDeque<Value>,
    log_chunks: Vec<RecordedLogChunk>,
    log_buffer: String,
    log_complete: bool,
    log_404: bool,
    reports: Vec<(String, Value, Instant)>,
}

fn handle_forge_request(
    st: &mut LiveForgeState,
    req: &HttpRequest,
    on_non_final_log: Option<&Arc<AtomicBool>>,
) -> HttpResponse {
    let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
    match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => {
            HttpResponse::json(201, json!({ "data": { "id": "runner-live-1" } }))
        }
        ("POST", "/api/runners/claim") => {
            let next = st.claims.pop_front().unwrap_or(Value::Null);
            HttpResponse::json(200, json!({ "data": next }))
        }
        ("POST", p) if p.ends_with("/heartbeat") => {
            HttpResponse::json(200, json!({ "data": { "ok": true } }))
        }
        ("POST", p) if p.ends_with("/log") => {
            if st.log_404 {
                st.log_chunks.push(RecordedLogChunk {
                    offset: body["offset"].as_i64().unwrap_or(-1),
                    chunk: body["chunk"].as_str().unwrap_or("").to_string(),
                    is_final: body["final"].as_bool(),
                    received_at: Instant::now(),
                });
                return HttpResponse::json(404, json!({ "error": "not found" }));
            }
            let offset = body["offset"].as_i64().unwrap_or(0);
            let chunk = body["chunk"].as_str().unwrap_or("").to_string();
            let is_final = body["final"].as_bool();
            let current_len = i64::try_from(st.log_buffer.len()).unwrap_or(0);
            if offset == current_len {
                st.log_buffer.push_str(&chunk);
            }
            if is_final == Some(true) {
                st.log_complete = true;
            } else if is_final == Some(false) && !chunk.is_empty() {
                if let Some(flag) = on_non_final_log {
                    flag.store(true, Ordering::SeqCst);
                }
            }
            let next_offset = i64::try_from(st.log_buffer.len()).unwrap_or(0);
            st.log_chunks.push(RecordedLogChunk {
                offset,
                chunk,
                is_final,
                received_at: Instant::now(),
            });
            HttpResponse::json(
                200,
                json!({
                    "data": {
                        "nextOffset": next_offset,
                        "bytesStored": next_offset
                    }
                }),
            )
        }
        ("GET", p) if p.ends_with("/log") => {
            let offset = query_i64(&req.query, "offset").unwrap_or(0).max(0) as usize;
            let limit = query_i64(&req.query, "limit").map(|v| v.max(0) as usize);
            let total = st.log_buffer.len();
            let start = offset.min(total);
            let end = limit.map_or(total, |l| (start + l).min(total));
            let slice = &st.log_buffer[start..end];
            HttpResponse::json(
                200,
                json!({
                    "data": {
                        "checkId": "chk-live-pod",
                        "offset": start,
                        "nextOffset": end,
                        "content": slice,
                        "complete": st.log_complete,
                        "totalBytes": total
                    }
                }),
            )
        }
        ("POST", p) if p.ends_with("/report") => {
            st.reports.push((p.to_string(), body, Instant::now()));
            HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
        }
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    }
}

fn sandbox_config(forge_url: String, pods_url: String, store_dir: &Path) -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url,
        forge_token: None,
        pods_url,
        pods_token: None,
        pods_template_id: Some(String::from("tpl-live")),
        pods_base_id: None,
        pods_image_ref: String::from("local:shell"),
        pods_trust_class: String::from("untrusted"),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: String::from("live-runner"),
        trust_class: String::from("untrusted-ci"),
        platform: String::from("linux/amd64"),
        section: String::from("runner"),
        task_file: String::from("ci/tasks.json"),
        plan_bin: String::from("superschematic"),
        plan_image_digest: None,
        labels: vec![String::from("linux/amd64")],
        cores: 2,
        memory_gb: 4,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        workspace_dir: String::from("/workspace"),
        image_map: BTreeMap::new(),
        output_store: store_dir.to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        poll_interval_ms: 10,
        listen_addr: None,
        once: true,
    }
}

fn host_config(forge_url: String, store_dir: &Path, work_dir: &Path) -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Host,
        forge_url,
        forge_token: None,
        pods_url: String::new(),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: String::new(),
        pods_trust_class: String::from("untrusted"),
        cache_mounts: Vec::new(),
        toolchain_digest: Some(TEST_TOOLCHAIN.to_string()),
        host_workdir: Some(work_dir.to_path_buf()),
        host_env_allow: Vec::new(),
        name: String::from("live-host-runner"),
        trust_class: String::from("trusted-host"),
        platform: String::from("darwin/arm64"),
        section: String::from("runner"),
        task_file: String::from("ci/tasks.json"),
        plan_bin: String::from("superschematic"),
        plan_image_digest: None,
        labels: vec![String::from("darwin/arm64")],
        cores: 2,
        memory_gb: 4,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        workspace_dir: String::from("/workspace"),
        image_map: BTreeMap::new(),
        output_store: store_dir.to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 30,
        poll_interval_ms: 10,
        listen_addr: None,
        once: true,
    }
}

fn passed_execution() -> Value {
    json!({"state":"exited", "exitCode":0, "attestation":{"jwt":"signed-live-jwt"}})
}

fn summary_header(report: &Value) -> &str {
    let mut lines = report["summary"].as_str().unwrap().lines();
    let header = lines.next().unwrap();
    assert_eq!(lines.next(), Some("pod-line-1"));
    header
}

#[tokio::test]
async fn pod_executor_streams_incremental_sse_logs_live_before_termination() {
    let report = run_streaming_check(passed_execution()).await;
    assert_eq!(report["result"], "passed");
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=0 attestation=present"
    );
}

#[tokio::test]
async fn terminal_task_price_and_usage_precede_log_text() {
    let mut task = passed_execution();
    task["cost"] = json!({
        "currency":"USD", "ratePerSecond":"0.000000012340",
        "durationMs":1000, "cost":"0.000000012", "isFinal":true
    });
    task["attestation"]["memoryPeakBytes"] = json!(5_368_709_120_i64);
    task["attestation"]["cpuUsageUsec"] = json!(9_000_123);
    task["attestation"]["elapsedUsec"] = json!(3_000_000);
    let report = run_streaming_check(task).await;
    assert_eq!(report["result"], "passed");
    assert_eq!(
        summary_header(&report),
        concat!(
            "state=exited exit_code=0 attestation=present",
            " rate_per_second=0.00000001234 currency=USD",
            " memory_peak_bytes=5368709120 cpu_usage_usec=9000123 elapsed_usec=3000000"
        )
    );
}

#[tokio::test]
async fn task_rate_without_usage_is_exact_and_only_reported_on_success() {
    let mut task = passed_execution();
    task["cost"] = json!({"currency":"USD", "ratePerSecond":"0.000000000001"});
    let report = run_streaming_check(task.clone()).await;
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=0 attestation=present rate_per_second=0.000000000001 currency=USD"
    );

    task["exitCode"] = json!(137);
    let report = run_streaming_check(task).await;
    assert_eq!(report["result"], "failed");
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=137 attestation=present"
    );
}

#[tokio::test]
async fn absent_or_invalid_task_rates_do_not_fall_back_to_checkout() {
    for cost in [
        json!({"currency":"USD"}),
        json!({"ratePerSecond":"0.5"}),
        json!({"currency":"USD", "ratePerSecond":"0.000"}),
        json!({"currency":"USD", "ratePerSecond":"-0.01"}),
        json!({"currency":"usd", "ratePerSecond":"0.01"}),
    ] {
        let mut task = passed_execution();
        task["cost"] = cost;
        let report = run_streaming_check(task).await;
        assert_eq!(
            summary_header(&report),
            "state=exited exit_code=0 attestation=present"
        );
    }
}

#[tokio::test]
async fn peak_and_cpu_measurements_are_independent_and_require_positive_integers() {
    let mut task = passed_execution();
    task["cost"] = json!({"currency":"EUR", "ratePerSecond":"0.01"});
    task["attestation"]["memoryPeakBytes"] = json!(8192);
    task["attestation"]["cpuUsageUsec"] = json!(500);
    let report = run_streaming_check(task).await;
    assert_eq!(
        summary_header(&report),
        concat!(
            "state=exited exit_code=0 attestation=present",
            " rate_per_second=0.01 currency=EUR memory_peak_bytes=8192"
        )
    );

    let mut task = passed_execution();
    task["attestation"]["memoryPeakBytes"] = json!("8192");
    task["attestation"]["cpuUsageUsec"] = json!(500);
    task["attestation"]["elapsedUsec"] = json!(200);
    let report = run_streaming_check(task).await;
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=0 attestation=present cpu_usage_usec=500 elapsed_usec=200"
    );

    let mut task = passed_execution();
    task["attestation"]["memoryPeakBytes"] = json!(-1);
    task["attestation"]["cpuUsageUsec"] = json!(0);
    task["attestation"]["elapsedUsec"] = json!(200);
    let report = run_streaming_check(task).await;
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=0 attestation=present"
    );
}

#[tokio::test]
async fn failed_execution_keeps_the_oom_marker_directly_after_attestation() {
    let mut task = passed_execution();
    task["exitCode"] = json!(2);
    task["oomKilled"] = json!(true);
    task["cost"] = json!({"currency":"USD", "ratePerSecond":"0.01"});
    task["attestation"]["memoryPeakBytes"] = json!(8192);
    let report = run_streaming_check(task).await;
    assert_eq!(report["result"], "failed");
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=2 attestation=present oom_killed=true"
    );
}

#[tokio::test]
async fn lost_execution_is_reported_with_logs_and_never_started_again() {
    let report = run_streaming_check(json!({"state":"lost"})).await;
    let summary = uncertain_summary(&report);
    assert!(summary.contains("state=lost"));
    assert!(!summary.contains("oom_killed"));
}

#[tokio::test]
async fn oom_is_visible_in_the_report_without_replaying_the_execution() {
    for state in ["lost", "timed_out"] {
        let report = run_streaming_check(json!({"state":state, "oomKilled":true})).await;
        let summary = uncertain_summary(&report);
        assert!(summary.contains(&format!("state={state}")));
        assert!(summary.contains("oom_killed=true"));
    }
}

#[tokio::test]
async fn timeout_preserves_the_execution_id_and_timeout_budget() {
    let report = run_streaming_check(json!({"state":"timed_out","oomKilled":false})).await;
    let summary = uncertain_summary(&report);
    assert!(summary.contains("state=timed_out"));
    assert!(summary.contains("timeout_seconds=60"));
    assert!(!summary.contains("oom_killed"));
}

fn uncertain_summary(report: &Value) -> &str {
    assert_eq!(report["result"], "errored");
    let summary = report["summary"].as_str().unwrap();
    assert!(summary.contains("execution=exec-2 outcome=unknown replay_suppressed=true"));
    summary
}

#[tokio::test]
async fn rust_cache_hint_comes_from_the_probe_and_stays_out_of_live_logs() {
    let mut task = passed_execution();
    task["attestation"]["memoryPeakBytes"] = json!(8192);
    let report = stream_check(task, Some(Probe::Output("[13,6]"))).await;
    assert_eq!(report["result"], "passed");
    assert_eq!(
        summary_header(&report),
        concat!(
            "state=exited exit_code=0 attestation=present memory_peak_bytes=8192",
            " compiler_cache_hits=13 compiler_cache_misses=6"
        )
    );
    assert!(!report["summary"].as_str().unwrap().contains("[13,6]"));
}

#[tokio::test]
async fn scratch_measurement_is_independent_of_rust_cache_activity() {
    for (output, expected) in [
        (
            r#"{"counts":[0,0],"scratch_bytes":8192}"#,
            " scratch_bytes=8192",
        ),
        (
            r#"{"counts":[0,6],"scratch_bytes":8192}"#,
            " compiler_cache_hits=0 compiler_cache_misses=6 scratch_bytes=8192",
        ),
        (
            r#"{"counts":[2,1],"scratch_bytes":0}"#,
            " compiler_cache_hits=2 compiler_cache_misses=1 scratch_bytes=0",
        ),
        (r#"{"counts":[0,0],"scratch_bytes":0}"#, " scratch_bytes=0"),
    ] {
        let report = stream_check(passed_execution(), Some(Probe::Output(output))).await;
        assert_eq!(
            summary_header(&report),
            format!("state=exited exit_code=0 attestation=present{expected}")
        );
        assert!(!report["summary"].as_str().unwrap().contains(output));
    }
}

#[tokio::test]
async fn unavailable_rust_cache_evidence_never_changes_the_task_result() {
    for probe in [
        Probe::Output("[0,0]"),
        Probe::Output("compiler_cache_hits=50 compiler_cache_misses=9"),
        Probe::Failed,
        Probe::Unattested,
        Probe::ReusedExecution,
        Probe::SharedEndpoint,
        Probe::Sidecar,
    ] {
        let report = stream_check(passed_execution(), Some(probe)).await;
        assert_eq!(report["result"], "passed");
        assert_eq!(
            summary_header(&report),
            "state=exited exit_code=0 attestation=present"
        );
    }

    let task = json!({"state":"exited", "exitCode":0});
    let report = stream_check(task, Some(Probe::Skip)).await;
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=0 attestation=none"
    );
    let mut failed = passed_execution();
    failed["exitCode"] = json!(1);
    let report = stream_check(failed, Some(Probe::Skip)).await;
    assert_eq!(report["result"], "failed");
}

#[tokio::test]
async fn a_probe_can_wait_over_a_second_in_the_pods_queue() {
    let report = stream_check(passed_execution(), Some(Probe::Queued)).await;
    assert_eq!(report["result"], "passed");
    assert!(summary_header(&report).ends_with("compiler_cache_hits=15 compiler_cache_misses=7"));
}

#[tokio::test]
async fn a_stalled_probe_does_not_hold_the_lease_or_repeat_the_task() {
    let report = tokio::time::timeout(
        Duration::from_secs(6),
        stream_check(passed_execution(), Some(Probe::Stalled)),
    )
    .await
    .expect("the advisory probe must have its own deadline");
    assert_eq!(report["result"], "passed");
    assert_eq!(
        summary_header(&report),
        "state=exited exit_code=0 attestation=present"
    );
}

#[derive(Clone, Copy)]
enum Probe {
    Output(&'static str),
    Failed,
    Queued,
    Stalled,
    Unattested,
    ReusedExecution,
    SharedEndpoint,
    Sidecar,
    Skip,
}

async fn run_streaming_check(terminal: Value) -> Value {
    stream_check(terminal, None).await
}

async fn stream_check(mut terminal: Value, probe: Option<Probe>) -> Value {
    terminal["id"] = json!("exec-2");
    let img = "sha256:5555555555555555555555555555555555555555555555555555555555555555";
    let sha = "abcdef0123456789abcdef0123456789abcdef01";
    let mut task = json!({
        "run": ["echo", "stream"],
        "hermetic": true,
        "image": img,
        "platform": "linux/amd64"
    });
    if probe.is_some() {
        task["inputs"] = json!([{ "kind": "rust-crate", "spec": {"dir": "demo"} }]);
    }
    if matches!(probe, Some(Probe::SharedEndpoint)) {
        task["env"] = json!({"SCCACHE_SERVER_PORT":"5000"});
    }
    let task_file_bytes = serde_json::to_vec(&json!({
        "version": 2,
        "tasks": { "stream-demo": task }
    }))
    .unwrap();

    let forge_state = Arc::new(Mutex::new(LiveForgeState::default()));
    let mut claim = json!({
        "check": { "id": "chk-live-pod", "name": "stream-demo", "pipelineRunId": "run-lp", "sha": sha },
        "repository": "acme/live",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-live-pod"
    });
    if matches!(probe, Some(Probe::Sidecar)) {
        claim["services"] = json!([{"name":"db", "image":"postgres:16"}]);
    }
    forge_state.lock().unwrap().claims.push_back(claim);

    let saw_live_chunk = Arc::new(AtomicBool::new(false));
    let forge_st_srv = Arc::clone(&forge_state);
    let live_flag_forge = Arc::clone(&saw_live_chunk);
    let forge_url = start_server(move |req| {
        let mut st = forge_st_srv.lock().unwrap();
        handle_forge_request(&mut st, &req, Some(&live_flag_forge))
    })
    .await;

    let exec_counter = Arc::new(AtomicUsize::new(0));
    let task_terminated_at: Arc<Mutex<Option<Instant>>> = Arc::new(Mutex::new(None));
    let live_flag_pods = Arc::clone(&saw_live_chunk);
    let term_at_pods = Arc::clone(&task_terminated_at);
    let exec_counter_pods = Arc::clone(&exec_counter);
    let task_file_b64 = BASE64.encode(&task_file_bytes);
    let probe_window = OnceLock::new();

    let pods_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => {
            HttpResponse::json(200, json!({ "data": { "defaultProfile": "mock-live" } }))
        }
        ("POST", "/api/v1/pods") => {
            HttpResponse::json(202, json!({ "data": { "podId": "pod-live-1" } }))
        }
        ("GET", "/api/v1/pods/pod-live-1") => HttpResponse::json(
            200,
            json!({
                "data": {
                    "id": "pod-live-1",
                    "state": "running",
                    "runtimeEpoch": 1,
                    "readiness": { "commands_ready": true }
                }
            }),
        ),
        ("DELETE", "/api/v1/pods/pod-live-1") => HttpResponse::json(
            200,
            json!({ "data": { "podId": "pod-live-1", "state": "terminated" } }),
        ),
        ("GET", "/api/v1/pods/pod-live-1/files") => {
            HttpResponse::json(200, json!({ "data": { "contentBase64": task_file_b64 } }))
        }
        ("POST", "/api/v1/pods/pod-live-1/executions") => {
            let n = exec_counter_pods.fetch_add(1, Ordering::SeqCst) + 1;
            if n == 3 {
                let command: Value = serde_json::from_slice(&req.body).unwrap();
                assert_eq!(command["expectedRuntimeEpoch"], 1);
                let budget = Duration::from_secs(command["timeoutSeconds"].as_u64().unwrap());
                assert!(budget < Duration::from_secs(60));
                probe_window.set((Instant::now(), budget)).unwrap();
            }
            HttpResponse::json(
                201,
                json!({ "data": { "id": format!("exec-{n}"), "state": "running" } }),
            )
        }
        ("GET", "/api/v1/pods/pod-live-1/executions/exec-1") => HttpResponse::json(
            200,
            json!({ "data": {
                "id": "exec-1", "state": "exited", "exitCode": 0,
                "cost":{"currency":"USD", "ratePerSecond":"99"}
            } }),
        ),
        ("GET", "/api/v1/pods/pod-live-1/executions/exec-1/events") => {
            HttpResponse::sse("id: 1\ndata: {\"payload\":\"checkout ok\\n\"}\n\n", Some(1))
        }
        ("GET", "/api/v1/pods/pod-live-1/executions/exec-2") => {
            if live_flag_pods.load(Ordering::SeqCst) {
                let mut t = term_at_pods.lock().unwrap();
                if t.is_none() {
                    *t = Some(Instant::now());
                }
                HttpResponse::json(200, json!({ "data": terminal }))
            } else {
                HttpResponse::json(
                    200,
                    json!({ "data": { "id": "exec-2", "state": "running" } }),
                )
            }
        }
        ("GET", "/api/v1/pods/pod-live-1/executions/exec-3") => {
            let mut status = passed_execution();
            status["id"] = json!("exec-3");
            match probe {
                Some(Probe::Failed) => status["exitCode"] = json!(1),
                Some(Probe::Queued) => {
                    // Pods starts the deadline on acceptance, before dispatch.
                    let (accepted, budget) = probe_window.get().unwrap();
                    let wait = Duration::from_millis(1100);
                    if accepted.elapsed() < wait {
                        status = json!({"id":"exec-3", "state":"running"});
                    } else if *budget < wait {
                        status = json!({"id":"exec-3", "state":"timed_out"});
                    }
                }
                Some(Probe::Stalled) => status = json!({"id":"exec-3", "state":"running"}),
                Some(Probe::Unattested) => status["attestation"] = Value::Null,
                Some(Probe::ReusedExecution) => status["id"] = json!("exec-2"),
                _ => {}
            }
            HttpResponse::json(200, json!({"data":status}))
        }
        ("GET", "/api/v1/pods/pod-live-1/executions/exec-3/events") => {
            let payload = match probe {
                Some(Probe::Output(output)) => output,
                _ => "[15,7]",
            };
            let message = json!({"payload":payload, "encoding":"utf8"});
            HttpResponse::sse(format!("id: 1\ndata: {message}\n\n"), Some(1))
        }
        ("GET", "/api/v1/pods/pod-live-1/executions/exec-2/events") => {
            let cursor = query_i64(&req.query, "cursor").unwrap_or(0);
            let done = live_flag_pods.load(Ordering::SeqCst);
            let mut body = String::new();
            let mut last_seq = cursor;
            if cursor < 1 {
                body.push_str(
                    "id: 1\ndata: {\"payload\":\"pod-line-1\\n\",\"encoding\":\"utf8\"}\n\n",
                );
                last_seq = 1;
            }
            if cursor < 2 {
                body.push_str(&format!(
                    "id: 2\ndata: {{\"payload\":\"{}\",\"encoding\":\"base64\"}}\n\n",
                    BASE64.encode(b"pod-line-2\n")
                ));
                last_seq = 2;
            }
            if done && cursor < 3 {
                body.push_str(
                    "id: 3\ndata: {\"payload\":\"pod-line-3\\n\",\"encoding\":\"utf8\"}\n\n",
                );
                last_seq = 3;
            }
            HttpResponse::sse(body, Some(last_seq))
        }
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    })
    .await;

    let store_dir = TempDir::new("pod-live-store");
    let cfg = sandbox_config(forge_url.clone(), pods_url.clone(), store_dir.path());
    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(10));
    let mut runner = Runner::with_clients(cfg, forge.clone(), pods)
        .with_log_flush_interval(Duration::from_millis(15));

    let processed = runner.run().await.expect("pod live streaming check passes");
    assert_eq!(processed, 1);

    let terminated_at = task_terminated_at
        .lock()
        .unwrap()
        .expect("task execution transitioned to exited");

    {
        let st = forge_state.lock().unwrap();
        assert_eq!(
            exec_counter.load(Ordering::SeqCst),
            match probe {
                None | Some(Probe::SharedEndpoint | Probe::Sidecar | Probe::Skip) => 2,
                _ => 3,
            },
            "one checkout, one task execution and at most one eligible probe"
        );
        assert_eq!(st.reports.len(), 1);
        assert!(
            st.log_chunks.len() >= 2,
            "expected incremental + final log chunks, got {:?}",
            st.log_chunks
        );
        let non_final = st
            .log_chunks
            .iter()
            .find(|c| c.is_final == Some(false) && !c.chunk.is_empty())
            .expect("expected non-final live chunk before termination");
        assert!(
            non_final.received_at <= terminated_at,
            "expected live chunk before pod termination"
        );
        assert_eq!(
            st.log_chunks.last().and_then(|c| c.is_final),
            Some(true),
            "expected final: true on last log chunk"
        );

        // Verify monotonic byte offsets and exact deduplicated concatenation.
        let mut expected_offset = 0i64;
        let mut combined = String::new();
        for chunk in &st.log_chunks {
            assert_eq!(chunk.offset, expected_offset, "monotonic offset mismatch");
            expected_offset += i64::try_from(chunk.chunk.len()).unwrap();
            combined.push_str(&chunk.chunk);
        }
        assert_eq!(combined, "pod-line-1\npod-line-2\npod-line-3\n");
        assert_eq!(st.log_buffer, "pod-line-1\npod-line-2\npod-line-3\n");
        assert!(st.log_complete);
    }

    // Verify GET /api/checks/{id}/log SDK method round-trips stored content.
    let view = forge
        .read_check_log("chk-live-pod", Some(0), Some(1024))
        .await
        .expect("read_check_log");
    assert_eq!(view.content, "pod-line-1\npod-line-2\npod-line-3\n");
    assert!(view.complete);
    assert_eq!(view.total_bytes, 33);
    let report = forge_state.lock().unwrap().reports[0].1.clone();
    report
}

#[tokio::test]
async fn host_executor_streams_live_logs_before_command_exits() {
    let root = TempDir::new("host-live");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    let tasks_json = json!({
        "version": 2,
        "toolchain": TEST_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "host-stream": {
                "run": [
                    "sh",
                    "-c",
                    "printf 'host-live-1\\n'; sleep 1.4; printf 'host-live-2\\n'"
                ],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let forge_state = Arc::new(Mutex::new(LiveForgeState::default()));
    forge_state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-live-host", "name": "host-stream", "pipelineRunId": "run-lh", "sha": sha },
        "repository": "acme/host-live",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "toolchain": TEST_TOOLCHAIN,
        "platform": "darwin/arm64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 30,
        "leaseToken": "lease-live-host"
    }));

    let forge_st_srv = Arc::clone(&forge_state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st_srv.lock().unwrap();
        handle_forge_request(&mut st, &req, None)
    })
    .await;

    let cfg = host_config(forge_url, &store_dir, &work_dir);
    // Keep the default 1s live flush interval so line 1 flushes during the 1.4s sleep.
    let mut runner = Runner::new(cfg).unwrap();
    let processed = runner.run().await.expect("host live check passes");
    assert_eq!(processed, 1);

    let st = forge_state.lock().unwrap();
    assert_eq!(st.reports.len(), 1);
    let report_at = st.reports[0].2;

    let first_live = st
        .log_chunks
        .iter()
        .find(|c| c.is_final == Some(false) && c.chunk.contains("host-live-1"))
        .unwrap_or_else(|| {
            panic!(
                "expected live non-final chunk containing host-live-1 before exit, got {:?}",
                st.log_chunks
            )
        });
    assert!(
        first_live.received_at < report_at,
        "expected line 1 to arrive live before command exited and reported"
    );
    assert_eq!(st.log_chunks.last().and_then(|c| c.is_final), Some(true));

    let mut expected_offset = 0i64;
    let mut combined = String::new();
    for chunk in &st.log_chunks {
        assert_eq!(chunk.offset, expected_offset);
        expected_offset += i64::try_from(chunk.chunk.len()).unwrap();
        combined.push_str(&chunk.chunk);
    }
    assert_eq!(combined, "host-live-1\nhost-live-2\n");
    assert!(st.log_complete);
}

#[tokio::test]
async fn live_log_streaming_degrades_gracefully_on_404() {
    let root = TempDir::new("host-404");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    let tasks_json = json!({
        "version": 2,
        "toolchain": TEST_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "legacy-forge": {
                "run": ["sh", "-c", "printf 'line-a\\n'; sleep 0.15; printf 'line-b\\n'"],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let forge_state = Arc::new(Mutex::new(LiveForgeState {
        log_404: true,
        ..LiveForgeState::default()
    }));
    forge_state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-404", "name": "legacy-forge", "pipelineRunId": "run-404", "sha": sha },
        "repository": "acme/legacy",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "toolchain": TEST_TOOLCHAIN,
        "platform": "darwin/arm64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 30,
        "leaseToken": "lease-404"
    }));

    let forge_st_srv = Arc::clone(&forge_state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st_srv.lock().unwrap();
        handle_forge_request(&mut st, &req, None)
    })
    .await;

    let cfg = host_config(forge_url, &store_dir, &work_dir);
    let mut runner = Runner::new(cfg)
        .unwrap()
        .with_log_flush_interval(Duration::from_millis(25));
    let processed = runner.run().await.expect("check succeeds despite 404 /log");
    assert_eq!(processed, 1);

    let st = forge_state.lock().unwrap();
    assert_eq!(st.reports.len(), 1);
    assert_eq!(st.reports[0].1["result"], "passed");
    let summary = st.reports[0].1["summary"].as_str().unwrap();
    assert!(summary.contains("line-a"), "summary: {summary}");
    assert!(summary.contains("line-b"), "summary: {summary}");
    assert_eq!(
        st.log_chunks.len(),
        1,
        "runner should stop posting log chunks after first 404"
    );
}

#[test]
fn tail_lines_capped_enforces_line_and_byte_limits_with_header() {
    // Small log fits without truncation header.
    let small = "line-1\nline-2\nline-3";
    assert_eq!(tail_lines_capped(small, 60, 8192), small);

    // 80 short lines keep the last 60 lines and prepend the truncation header.
    let eighty: String = (1..=80).map(|i| format!("row-{i:02}\n")).collect();
    let capped = tail_lines_capped(
        &eighty,
        FAILURE_SUMMARY_MAX_LINES,
        FAILURE_SUMMARY_MAX_BYTES,
    );
    let expected_header = format!("... (truncated; full log: {} bytes)\n", eighty.len());
    assert!(
        capped.starts_with(&expected_header),
        "missing truncation header: {capped}"
    );
    assert!(!capped.contains("row-20"));
    assert!(capped.contains("row-21"));
    assert!(capped.contains("row-80"));
    assert!(capped.len() <= FAILURE_SUMMARY_MAX_BYTES);

    // Wide lines that exceed 8192 bytes stay strictly within the 8192-byte cap.
    let wide: String = (1..=40)
        .map(|i| format!("wide-{i:02}-{}\n", "x".repeat(400)))
        .collect();
    let capped_wide =
        tail_lines_capped(&wide, FAILURE_SUMMARY_MAX_LINES, FAILURE_SUMMARY_MAX_BYTES);
    assert!(capped_wide.starts_with(&format!(
        "... (truncated; full log: {} bytes)\n",
        wide.len()
    )));
    assert!(capped_wide.len() <= FAILURE_SUMMARY_MAX_BYTES);
    assert!(capped_wide.contains("wide-40-"));
    assert!(!capped_wide.contains("wide-01-"));
}

#[tokio::test]
async fn failure_summary_preserves_up_to_60_lines_with_truncation_header() {
    let root = TempDir::new("diag-summary");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    // Emit 80 lines with a real error marker on line 30 (50 lines above EOF,
    // which would be lost under a 20-line tail) and exit non-zero.
    let script = concat!(
        "i=1; while [ \"$i\" -le 80 ]; do ",
        "if [ \"$i\" -eq 30 ]; then echo 'ROOT_CAUSE_ERROR: expected 42 got 7'; ",
        "else printf 'trace-line-%02d\\n' \"$i\"; fi; ",
        "i=$((i + 1)); done; exit 1"
    );
    let tasks_json = json!({
        "version": 2,
        "toolchain": TEST_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "failing-diag": {
                "run": ["sh", "-c", script],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let forge_state = Arc::new(Mutex::new(LiveForgeState::default()));
    forge_state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-diag", "name": "failing-diag", "pipelineRunId": "run-diag", "sha": sha },
        "repository": "acme/diag",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "toolchain": TEST_TOOLCHAIN,
        "platform": "darwin/arm64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 30,
        "leaseToken": "lease-diag"
    }));

    let forge_st_srv = Arc::clone(&forge_state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st_srv.lock().unwrap();
        handle_forge_request(&mut st, &req, None)
    })
    .await;

    let cfg = host_config(forge_url, &store_dir, &work_dir);
    let mut runner = Runner::new(cfg).unwrap();
    let processed = runner.run().await.expect("failing check still reports");
    assert_eq!(processed, 1);

    let st = forge_state.lock().unwrap();
    assert_eq!(st.reports.len(), 1);
    assert_eq!(st.reports[0].1["result"], "failed");
    let summary = st.reports[0].1["summary"].as_str().unwrap();
    assert!(
        summary.contains("... (truncated; full log:"),
        "summary: {summary}"
    );
    assert!(
        summary.contains("ROOT_CAUSE_ERROR: expected 42 got 7"),
        "expected line 30 to survive in 60-line failure summary: {summary}"
    );
    assert!(summary.contains("trace-line-80"), "summary: {summary}");
    assert!(!summary.contains("trace-line-10"), "summary: {summary}");
    let tail_only = summary.split_once('\n').map_or("", |(_, rest)| rest);
    assert!(
        tail_only.len() <= FAILURE_SUMMARY_MAX_BYTES,
        "tail exceeded 8192 bytes: {}",
        tail_only.len()
    );
}
