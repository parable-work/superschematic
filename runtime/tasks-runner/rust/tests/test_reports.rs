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
use superschematic_tasks::{TestReport, TEST_REPORT_JUNIT};
use superschematic_tasks_runner::{
    evaluate_test_reports_in_dir, format_test_report_summary, parse_junit_xml, ExecutorMode,
    ForgeClient, GitMode, LocalFileStore, PodsClient, Runner, RunnerConfig, TestReportSummary,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-junit-{prefix}-{}-{n}",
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
    body: Vec<u8>,
}

impl HttpResponse {
    fn json(status: u16, mut val: Value) -> Self {
        if (200..300).contains(&status) {
            if let Some(obj) = val.as_object_mut() {
                obj.entry("meta".to_string())
                    .or_insert_with(|| json!({ "requestId": "req-junit" }));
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
    let mut content_length = 0usize;
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            if k.eq_ignore_ascii_case("content-length") {
                content_length = v.trim().parse().unwrap_or(0);
            }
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

fn init_repo(root: &Path, task_file_json: &Value) -> (PathBuf, String) {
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

#[test]
fn parse_junit_xml_handles_nested_suites_outcomes_entities_and_cdata() {
    let xml = br#"<?xml version="1.0" encoding="UTF-8"?>
<testsuites name="root" time="2.50">
  <testsuite name="suite-a" tests="5" failures="1" errors="1" skipped="2" time="1.5">
    <testcase classname="pkg.Math" name="adds" time="0.250"/>
    <testcase classname="pkg.Math" name="divides" time="0.100">
      <failure message="expected 2">assertion failed</failure>
    </testcase>
    <testcase classname="pkg.Net" name="connects" time="0.050">
      <error message="panic">nil pointer</error>
    </testcase>
    <testcase classname="pkg.Db" name="migrates" time="0.000">
      <skipped message="DB &amp; docker unavailable"/>
    </testcase>
    <testcase classname="pkg.Auth" name="oauth" time="0.000">
      <skipped><![CDATA[skipped: missing OAUTH_TOKEN in env]]></skipped>
    </testcase>
  </testsuite>
</testsuites>
"#;
    let parsed = parse_junit_xml(xml).expect("parse valid junit");
    assert_eq!(
        parsed.summary,
        TestReportSummary {
            total: 5,
            passed: 1,
            failed: 1,
            errors: 1,
            skipped: 2,
            duration_ms: 400,
            files_parsed: 1,
        }
    );
    assert_eq!(parsed.skipped_cases.len(), 2);
    assert_eq!(parsed.skipped_cases[0].display_name(), "pkg.Db::migrates");
    assert_eq!(
        parsed.skipped_cases[0].reason_text(),
        "DB & docker unavailable"
    );
    assert_eq!(parsed.skipped_cases[1].display_name(), "pkg.Auth::oauth");
    assert_eq!(
        parsed.skipped_cases[1].reason_text(),
        "skipped: missing OAUTH_TOKEN in env"
    );

    // Suite time fallback when testcases omit `time`.
    let suite_time_xml = br#"<testsuite name="fast" time="1.25"><testcase name="a"/></testsuite>"#;
    let suite_parsed = parse_junit_xml(suite_time_xml).expect("suite time fallback");
    assert_eq!(suite_parsed.summary.duration_ms, 1250);
    assert_eq!(suite_parsed.summary.passed, 1);

    // Non-JUnit XML and malformed XML are rejected cleanly.
    assert!(parse_junit_xml(br#"<html><body>not junit</body></html>"#).is_err());
    assert!(parse_junit_xml(br#"<testsuite><testcase"#).is_err());
}

#[test]
fn evaluate_test_reports_enforces_min_tests_min_passed_forbid_skips_and_missing_files() {
    let dir = TempDir::new("eval-rules");
    fs::create_dir_all(dir.path().join("reports")).unwrap();
    fs::write(
        dir.path().join("reports/a.xml"),
        br#"<testsuite name="s1">
          <testcase classname="s1" name="t1" time="0.1"/>
          <testcase classname="s1" name="t2" time="0.2">
            <skipped message="docker daemon not reachable"/>
          </testcase>
        </testsuite>"#,
    )
    .unwrap();

    // Passing evaluation.
    let ok_eval = evaluate_test_reports_in_dir(
        dir.path(),
        &[TestReport {
            format: TEST_REPORT_JUNIT.into(),
            paths: vec!["reports/*.xml".into()],
            min_tests: 2,
            min_passed: 1,
            forbid_skip_patterns: vec!["credential missing".into()],
        }],
    )
    .expect("eval ok");
    assert!(ok_eval.violations.is_empty(), "{:?}", ok_eval.violations);
    assert_eq!(ok_eval.summary.total, 2);
    assert_eq!(ok_eval.summary.passed, 1);
    assert_eq!(ok_eval.summary.skipped, 1);

    // Failing assertions: minTests, minPassed, forbidSkipPatterns, and missing file.
    let bad_eval = evaluate_test_reports_in_dir(
        dir.path(),
        &[
            TestReport {
                format: TEST_REPORT_JUNIT.into(),
                paths: vec!["reports/*.xml".into()],
                min_tests: 5,
                min_passed: 2,
                forbid_skip_patterns: vec!["docker daemon.*reachable".into()],
            },
            TestReport {
                format: TEST_REPORT_JUNIT.into(),
                paths: vec!["reports/missing.xml".into()],
                min_tests: 1,
                min_passed: 0,
                forbid_skip_patterns: vec![],
            },
        ],
    )
    .expect("eval bad");
    assert_eq!(bad_eval.violations.len(), 4, "{:?}", bad_eval.violations);
    let summary_text = format_test_report_summary(&bad_eval);
    assert!(summary_text.contains("test_reports: total=2 passed=1 failed=0 errors=0 skipped=1"));
    assert!(summary_text.contains("minTests 5"));
    assert!(summary_text.contains("minPassed 2"));
    assert!(summary_text.contains("docker daemon.*reachable"));
    assert!(summary_text.contains("matched no report files"));
}

#[tokio::test]
async fn host_executor_evaluates_junit_reports_and_fails_on_forbidden_skip() {
    let tmp = TempDir::new("host-junit");
    let toolchain = "sha256:5555555555555555555555555555555555555555555555555555555555555555";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "pass-suite": {
                "run": [
                    "sh",
                    "-c",
                    "mkdir -p reports && cat > reports/junit.xml <<'EOF'\n<testsuite name=\"u\"><testcase name=\"a\" time=\"0.1\"/><testcase name=\"b\" time=\"0.2\"/></testsuite>\nEOF\necho ok > \"$TASK_OUTPUTS/stamp\""
                ],
                "hermetic": true,
                "toolchain": toolchain,
                "platform": "darwin/arm64",
                "outputs": [{ "name": "stamp", "kind": "value" }],
                "testReports": [{
                    "format": "junit",
                    "paths": ["reports/junit.xml"],
                    "minTests": 2,
                    "minPassed": 2,
                    "forbidSkipPatterns": ["env missing"]
                }]
            },
            "silent-skip-suite": {
                "run": [
                    "sh",
                    "-c",
                    "mkdir -p reports && cat > reports/junit.xml <<'EOF'\n<testsuite name=\"e2e\"><testcase name=\"live\" time=\"0.0\"><skipped message=\"env missing: API_KEY\"/></testcase></testsuite>\nEOF\necho should-not-upload > \"$TASK_OUTPUTS/stamp\""
                ],
                "hermetic": true,
                "toolchain": toolchain,
                "platform": "darwin/arm64",
                "outputs": [{ "name": "stamp", "kind": "value" }],
                "testReports": [{
                    "format": "junit",
                    "paths": ["reports/junit.xml"],
                    "minTests": 1,
                    "minPassed": 1,
                    "forbidSkipPatterns": ["env missing"]
                }]
            }
        }
    });
    let (repo_dir, sha) = init_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        reports: Vec<(String, Value)>,
    }
    let state = Arc::new(Mutex::new(State::default()));
    {
        let mut st = state.lock().unwrap();
        for (id, name) in [
            ("chk-pass", "pass-suite"),
            ("chk-skip", "silent-skip-suite"),
        ] {
            st.claims.push_back(json!({
                "check": { "id": id, "name": name, "pipelineRunId": "run-j", "sha": sha },
                "repository": "acme/junit-host",
                "gitCloneUrl": clone_url,
                "sha": sha,
                "toolchain": toolchain,
                "platform": "darwin/arm64",
                "uses": [],
                "cores": 1,
                "memoryGb": 1,
                "timeoutSeconds": 60,
                "leaseToken": format!("lease-{id}")
            }));
        }
    }

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-jh" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                st.reports.push((p.to_string(), body));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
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
        name: "host-junit".into(),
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
    let mut runner = Runner::with_forge_and_store(cfg, forge, store);
    let count = runner.run().await.expect("host runner completes both");
    assert_eq!(count, 2);

    let st = state.lock().unwrap();
    assert_eq!(st.reports.len(), 2);

    let pass_rep = &st.reports[0].1;
    assert_eq!(pass_rep["result"], json!("passed"));
    assert_eq!(pass_rep["outputs"].as_array().unwrap().len(), 1);
    assert!(pass_rep["summary"].as_str().unwrap().contains(
        "test_reports: total=2 passed=2 failed=0 errors=0 skipped=0 duration_ms=300 files=1"
    ));

    let skip_rep = &st.reports[1].1;
    assert_eq!(skip_rep["result"], json!("failed"));
    assert!(
        skip_rep["outputs"].as_array().unwrap().is_empty(),
        "failed testReport check must not upload outputs"
    );
    let skip_summary = skip_rep["summary"].as_str().unwrap();
    assert!(skip_summary.contains("test_reports: total=1 passed=0 failed=0 errors=0 skipped=1"));
    assert!(skip_summary.contains("test_report_violation:"));
    assert!(skip_summary.contains("env missing"));
}

#[tokio::test]
async fn sandbox_executor_evaluates_packed_junit_reports_and_fails_on_min_tests() {
    let tmp = TempDir::new("sandbox-junit");
    let img = "sha256:6666666666666666666666666666666666666666666666666666666666666666";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "pod-test": {
                "run": ["go", "test", "./..."],
                "hermetic": true,
                "image": img,
                "platform": "linux/amd64",
                "testReports": [{
                    "format": "junit",
                    "paths": ["reports/junit.xml"],
                    "minTests": 3
                }]
            }
        }
    });
    let (repo_dir, sha) = init_repo(tmp.path(), &task_file);
    let clone_url = format!("file://{}", repo_dir.display());
    let task_file_b64 = BASE64.encode(serde_json::to_vec(&task_file).unwrap());

    // Build a real .tar.gz archive containing reports/junit.xml with only 1 test (< minTests 3).
    let stage = tmp.path().join("stage");
    fs::create_dir_all(stage.join("reports")).unwrap();
    fs::write(
        stage.join("reports/junit.xml"),
        br#"<testsuite name="pod"><testcase name="only-one" time="0.05"/></testsuite>"#,
    )
    .unwrap();
    let archive_path = tmp.path().join("reports.tar.gz");
    let tar_out = Command::new("tar")
        .arg("-czf")
        .arg(&archive_path)
        .arg("-C")
        .arg(&stage)
        .arg("reports/junit.xml")
        .output()
        .expect("tar junit report");
    assert!(tar_out.status.success());
    let archive_bytes = fs::read(&archive_path).unwrap();
    let archive_b64 = BASE64.encode(&archive_bytes);
    let archive_len = archive_bytes.len();

    #[derive(Default)]
    struct State {
        claims: VecDeque<Value>,
        next_exec: usize,
        exec_logs: BTreeMap<String, String>,
        reported: Vec<Value>,
    }
    let state = Arc::new(Mutex::new(State::default()));
    state.lock().unwrap().claims.push_back(json!({
        "check": { "id": "chk-pod-junit", "name": "pod-test", "pipelineRunId": "run-p", "sha": sha },
        "repository": "acme/junit-pod",
        "gitCloneUrl": clone_url,
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-pod-junit"
    }));

    let forge_st = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-jp" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                st.reported.push(body);
                HttpResponse::json(200, json!({ "data": { "id": "chk-pod-junit" } }))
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
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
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
        name: "sandbox-junit".into(),
        trust_class: "ci".into(),
        platform: "linux/amd64".into(),
        labels: Vec::new(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store_dir,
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
    let pods = PodsClient::new(pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let count = runner.run().await.expect("sandbox runner completes");
    assert_eq!(count, 1);

    let st = state.lock().unwrap();
    assert_eq!(st.reported.len(), 1);
    assert_eq!(st.reported[0]["result"], json!("failed"));
    let summary = st.reported[0]["summary"].as_str().unwrap();
    assert!(summary.contains(
        "test_reports: total=1 passed=1 failed=0 errors=0 skipped=0 duration_ms=50 files=1"
    ));
    assert!(summary.contains("test_report_violation:"));
    assert!(summary.contains("total tests 1 < minTests 3"));
}
