use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::{json, Value};
use superschematic_tasks::digest_paths;
use superschematic_tasks_runner::{
    build_host_env, collect_matching_paths, parse_args_with_env, validate_claim_for_host,
    ExecutorMode, ForgeClient, GitMode, HealthServer, LocalFileStore, ParsedArgs, Runner,
    RunnerConfig, TasksRunnerEnvConfig, DEFAULT_INLINE_FILE_LIMIT_BYTES, HOST_SANDBOX_LABEL,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

const MAC_TOOLCHAIN: &str =
    "sha256:1111111111111111111111111111111111111111111111111111111111111111";
const OTHER_TOOLCHAIN: &str =
    "sha256:2222222222222222222222222222222222222222222222222222222222222222";
const LINUX_IMAGE: &str = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OUT_IMAGE_DIGEST: &str =
    "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-host-{prefix}-{}-{n}",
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
    body: Vec<u8>,
}

struct HttpResponse {
    status: u16,
    body: Vec<u8>,
}

impl HttpResponse {
    fn json(status: u16, mut value: Value) -> Self {
        if let Some(obj) = value.as_object_mut() {
            if obj.contains_key("data") && !obj.contains_key("meta") {
                obj.insert("meta".into(), json!({ "requestId": "req-host-test" }));
            }
        }
        Self {
            status,
            body: serde_json::to_vec(&value).expect("serialize json"),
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
    let mut content_len: usize = 0;
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            if k.trim().eq_ignore_ascii_case("content-length") {
                content_len = v.trim().parse().unwrap_or(0);
            }
        }
    }
    let mut body = buf[header_end + 4..].to_vec();
    while body.len() < content_len {
        let n = stream.read(&mut tmp).await.ok()?;
        if n == 0 {
            break;
        }
        body.extend_from_slice(&tmp[..n]);
    }
    body.truncate(content_len);
    Some(HttpRequest { method, path, body })
}

async fn start_server<F>(handler: F) -> String
where
    F: Fn(HttpRequest) -> HttpResponse + Send + Sync + 'static,
{
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
    let addr = listener.local_addr().expect("local_addr");
    let handler = Arc::new(handler);
    tokio::spawn(async move {
        while let Ok((mut stream, _)) = listener.accept().await {
            let h = Arc::clone(&handler);
            tokio::spawn(async move {
                let Some(req) = read_http_request(&mut stream).await else {
                    return;
                };
                let resp = h(req);
                let reason = match resp.status {
                    200 => "OK",
                    201 => "Created",
                    400 => "Bad Request",
                    404 => "Not Found",
                    _ => "Error",
                };
                let head = format!(
                    "HTTP/1.1 {} {reason}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    resp.status,
                    resp.body.len()
                );
                let _ = stream.write_all(head.as_bytes()).await;
                let _ = stream.write_all(&resp.body).await;
            });
        }
    });
    format!("http://{addr}")
}

fn run_git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .current_dir(dir)
        .args(args)
        .output()
        .expect("run git");
    assert!(
        out.status.success(),
        "git {args:?} in {} failed: {}",
        dir.display(),
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

/// Initializes a local bare repository with a `main` base commit and a `feature`
/// head commit containing `ci/tasks.json`. Returns `(bare_dir, base_sha, head_sha)`.
fn init_test_repo(root: &Path, tasks_json: &str) -> (PathBuf, String, String) {
    let bare = root.join("origin.git");
    let work = root.join("seed");
    fs::create_dir_all(&bare).unwrap();
    fs::create_dir_all(&work).unwrap();
    run_git(&bare, &["init", "--bare", "-q", "-b", "main"]);
    run_git(&work, &["init", "-q", "-b", "main"]);
    run_git(&work, &["config", "user.email", "ci@example.com"]);
    run_git(&work, &["config", "user.name", "CI Bot"]);

    fs::write(work.join("README.md"), "base\n").unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "base commit"]);
    let base_sha = run_git(&work, &["rev-parse", "HEAD"]);
    run_git(
        &work,
        &["remote", "add", "origin", bare.to_string_lossy().as_ref()],
    );
    run_git(&work, &["push", "-q", "origin", "main"]);

    run_git(&work, &["checkout", "-q", "-b", "feature"]);
    fs::create_dir_all(work.join("ci")).unwrap();
    fs::write(work.join("ci/tasks.json"), tasks_json).unwrap();
    fs::write(work.join("src.txt"), "feature-payload\n").unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "feature commit"]);
    let head_sha = run_git(&work, &["rev-parse", "HEAD"]);
    run_git(&work, &["push", "-q", "origin", "feature"]);

    (bare, base_sha, head_sha)
}

fn empty_env_config() -> TasksRunnerEnvConfig {
    TasksRunnerEnvConfig {
        tasks_runner_executor: "sandbox".into(),
        tasks_runner_forge_url: String::new(),
        tasks_runner_forge_token: String::new(),
        tasks_runner_pods_url: String::new(),
        tasks_runner_pods_token: String::new(),
        tasks_runner_pods_template_id: String::new(),
        tasks_runner_pods_image_ref: "local:shell".into(),
        tasks_runner_pods_trust_class: "untrusted".into(),
        tasks_runner_toolchain_digest: String::new(),
        tasks_runner_host_workdir: String::new(),
        tasks_runner_host_env_allow: String::new(),
        tasks_runner_name: "tasks-runner-1".into(),
        tasks_runner_trust_class: "untrusted-ci".into(),
        tasks_runner_platform: String::new(),
        tasks_runner_section: "runner".into(),
        tasks_runner_task_file: "ci/tasks.json".into(),
        tasks_runner_plan_bin: "superschematic".into(),
        tasks_runner_plan_image_digest: String::new(),
        tasks_runner_output_store: String::new(),
        tasks_runner_output_store_url: String::new(),
        tasks_runner_output_store_token: String::new(),
        tasks_runner_gcs_metadata_url: String::new(),
        tasks_runner_listen_addr: String::new(),
        tasks_runner_inline_file_limit_bytes: i64::try_from(DEFAULT_INLINE_FILE_LIMIT_BYTES)
            .unwrap(),
        tasks_runner_pods_base_id: String::new(),
        tasks_runner_cache_mounts: String::new(),
        tasks_runner_git_mode: "bundle".into(),
        tasks_runner_pod_ready_timeout_secs: 240,
        tasks_runner_cores: 4,
        tasks_runner_memory_gb: 8,
        tasks_runner_hardware_class: String::new(),
        tasks_runner_runtime_class: String::new(),
        tasks_runner_storage_tier: String::new(),
        tasks_runner_max_concurrency: 4,
        tasks_runner_workspace_dir: "/workspace".into(),
        tasks_runner_image_map: String::new(),
        tasks_runner_poll_interval_ms: 500,
    }
}

fn host_runner_config(
    forge_url: String,
    store_dir: &Path,
    work_dir: &Path,
    plan_bin: String,
    toolchain_digest: Option<String>,
) -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Host,
        forge_url,
        forge_token: None,
        pods_url: String::new(),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest,
        host_workdir: Some(work_dir.to_path_buf()),
        host_env_allow: Vec::new(),
        name: "macos-host-runner".into(),
        trust_class: "macos-ci".into(),
        platform: "darwin/arm64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin,
        plan_image_digest: None,
        output_store: store_dir.to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        workspace_dir: "/workspace".into(),
        image_map: BTreeMap::new(),
        cores: 8,
        memory_gb: 16,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 2,
        labels: vec!["macos".into()],
        poll_interval_ms: 10,
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 30,
        once: true,
    }
}

#[test]
fn host_mode_cli_allows_omitting_pods_url_and_validates_flags() {
    let env_cfg = empty_env_config();

    // Sandbox mode still requires --pods-url.
    let err = parse_args_with_env(["--forge-url", "http://forge.local"], &env_cfg)
        .expect_err("sandbox mode requires --pods-url");
    assert!(err.to_string().contains("--pods-url"));

    // Host mode does NOT require --pods-url.
    let ParsedArgs::Run(cfg) = parse_args_with_env(
        [
            "--executor",
            "host",
            "--forge-url",
            "http://forge.local",
            "--platform",
            "darwin/arm64",
            "--toolchain-digest",
            MAC_TOOLCHAIN,
            "--host-workdir",
            "/tmp/host-work",
            "--host-env-allow",
            "CUSTOM_SDK,EXTRA_BIN",
        ],
        &env_cfg,
    )
    .expect("host mode parse") else {
        panic!("expected Run");
    };
    assert_eq!(cfg.executor, ExecutorMode::Host);
    assert_eq!(cfg.pods_url, "");
    assert_eq!(cfg.platform, "darwin/arm64");
    assert_eq!(cfg.toolchain_digest.as_deref(), Some(MAC_TOOLCHAIN));
    assert_eq!(cfg.host_workdir, Some(PathBuf::from("/tmp/host-work")));
    assert_eq!(cfg.host_env_allow, vec!["CUSTOM_SDK", "EXTRA_BIN"]);

    // Reject invalid executor mode, toolchain digest, and env allowlist name.
    assert!(parse_args_with_env(
        ["--executor", "vm", "--forge-url", "http://forge.local"],
        &env_cfg
    )
    .is_err());
    assert!(parse_args_with_env(
        [
            "--executor",
            "host",
            "--forge-url",
            "http://forge.local",
            "--toolchain-digest",
            "not-a-digest",
        ],
        &env_cfg
    )
    .is_err());
    assert!(parse_args_with_env(
        [
            "--executor",
            "host",
            "--forge-url",
            "http://forge.local",
            "--host-env-allow",
            "BAD=VALUE",
        ],
        &env_cfg
    )
    .is_err());
}

#[test]
fn host_env_sanitization_strips_secrets_and_allows_explicit_vars() {
    let dir = TempDir::new("env");
    let mut task_env = BTreeMap::new();
    task_env.insert("TASK_CUSTOM".into(), "hello".into());
    task_env.insert("SOURCE_DATE_EPOCH".into(), "42".into());

    let env = build_host_env(dir.path(), &["PATH".into()], &task_env);
    assert_eq!(
        env.get("TMPDIR").map(String::as_str),
        Some(dir.path().join("tmp").to_string_lossy().as_ref())
    );
    assert_eq!(
        env.get("TASK_OUTPUTS").map(String::as_str),
        Some(dir.path().join(".task-outputs").to_string_lossy().as_ref())
    );
    assert_eq!(
        env.get("TASK_USES").map(String::as_str),
        Some(dir.path().join(".task-uses").to_string_lossy().as_ref())
    );
    assert_eq!(env.get("SOURCE_DATE_EPOCH").map(String::as_str), Some("42"));
    assert_eq!(env.get("TASK_CUSTOM").map(String::as_str), Some("hello"));
    assert!(!env.contains_key("TASKS_RUNNER_FORGE_TOKEN"));
    assert!(!env.contains_key("CARGO_TARGET_DIR"));
}

#[test]
fn collect_matching_paths_handles_recursive_globs_and_symlinks() {
    let dir = TempDir::new("paths");
    fs::create_dir_all(dir.path().join("dist/a/b")).unwrap();
    fs::write(dir.path().join("dist/a/b/out.txt"), "nested").unwrap();
    fs::write(dir.path().join("dist/root.txt"), "root").unwrap();
    fs::write(dir.path().join("dist/skip.log"), "ignored").unwrap();

    #[cfg(unix)]
    std::os::unix::fs::symlink("a/b/out.txt", dir.path().join("dist/latest.txt")).unwrap();

    let patterns = vec!["dist/**/*.txt".to_string()];
    let matched = collect_matching_paths(dir.path(), &patterns).expect("collect paths");
    assert!(matched.contains(&"dist/a/b/out.txt".to_string()));
    assert!(matched.contains(&"dist/root.txt".to_string()));
    #[cfg(unix)]
    assert!(matched.contains(&"dist/latest.txt".to_string()));
    assert!(!matched.contains(&"dist/skip.log".to_string()));

    // Matches superschematic_tasks::digest_paths without error.
    let digest = digest_paths(dir.path(), &patterns).expect("digest paths");
    assert_eq!(digest.len(), 64);
}

#[derive(Default)]
struct MockForgeState {
    registered: Vec<Value>,
    claims: VecDeque<Value>,
    plan_reports: Vec<(String, Value)>,
    check_reports: Vec<(String, Value)>,
    heartbeats: Vec<String>,
}

#[tokio::test]
async fn host_executor_end_to_end_plan_build_and_consumer_with_uses_and_outputs() {
    let root = TempDir::new("e2e");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    let tasks_json = json!({
        "version": 2,
        "image": LINUX_IMAGE,
        "platform": "linux/amd64",
        "platforms": {
            "linux/amd64": { "image": LINUX_IMAGE },
            "darwin/arm64": { "toolchain": MAC_TOOLCHAIN }
        },
        "tasks": {
            "linux-build": {
                "run": ["echo", "linux"],
                "hermetic": true,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            },
            "mac-produce": {
                "run": [
                    "sh", "-c",
                    "set -e; mkdir -p dist/sub; printf 'mac-bin' > dist/sub/app.bin; ln -s sub/app.bin dist/latest.bin; printf 'v1.2.3\\n' > \"$TASK_OUTPUTS/ver\"; printf '%s\\n' \"$IMG_DIGEST\" > \"$TASK_OUTPUTS/img\""
                ],
                "env": { "IMG_DIGEST": OUT_IMAGE_DIGEST },
                "platform": "darwin/arm64",
                "toolchain": MAC_TOOLCHAIN,
                "hermetic": true,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }],
                "outputs": [
                    { "name": "bundle", "kind": "paths", "paths": ["dist/**/*.bin"], "keyBy": "content" },
                    { "name": "ver", "kind": "value", "keyBy": "content" },
                    { "name": "img", "kind": "image" }
                ]
            },
            "mac-consume": {
                "run": [
                    "sh", "-c",
                    "set -e; test \"$(cat dist/sub/app.bin)\" = 'mac-bin'; test -L dist/latest.bin; test \"$(cat \"$TASK_USES/mac-produce/ver\")\" = 'v1.2.3'; test \"$SOURCE_DATE_EPOCH\" = '0'; test -z \"${TASKS_RUNNER_FORGE_TOKEN:-}\"; test -z \"${CARGO_TARGET_DIR:-}\"; git rev-parse --verify refs/remotes/origin/main >/dev/null; echo consumed-ok"
                ],
                "platform": "darwin/arm64",
                "toolchain": MAC_TOOLCHAIN,
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }],
                "uses": [
                    { "task": "mac-produce", "output": "bundle" },
                    { "task": "mac-produce", "output": "ver" }
                ]
            }
        }
    })
    .to_string();

    let (bare_repo, base_sha, head_sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    // Write a fake `plan_bin` executable that emits a valid v2 Plan JSON for head_sha.
    let plan_bin_path = root.path().join("fake-plan-bin");
    let plan_payload = json!({
        "version": 2,
        "commit": head_sha,
        "keyVersion": "4:sha1",
        "order": ["linux-build", "mac-produce", "mac-consume"],
        "tasks": {
            "linux-build": {
                "workHash": "a".repeat(64),
                "key": "b".repeat(64),
                "platform": "linux/amd64",
                "image": LINUX_IMAGE,
                "inputs": []
            },
            "mac-produce": {
                "workHash": "c".repeat(64),
                "key": "d".repeat(64),
                "platform": "darwin/arm64",
                "toolchain": MAC_TOOLCHAIN,
                "inputs": []
            },
            "mac-consume": {
                "workHash": "e".repeat(64),
                "key": null,
                "platform": "darwin/arm64",
                "toolchain": MAC_TOOLCHAIN,
                "inputs": [],
                "uses": [
                    { "task": "mac-produce", "output": "bundle" },
                    { "task": "mac-produce", "output": "ver" }
                ]
            }
        }
    })
    .to_string();
    let plan_script = format!("#!/bin/sh\ncat <<'EOF'\n{plan_payload}\nEOF\n");
    fs::write(&plan_bin_path, plan_script).unwrap();
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(&plan_bin_path, fs::Permissions::from_mode(0o755)).unwrap();
    }

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    {
        let mut st = state.lock().unwrap();
        // 1. Plan check (runs with pinned host toolchain, no image)
        st.claims.push_back(json!({
            "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-1", "sha": head_sha },
            "repository": "demo-repo",
            "gitCloneUrl": clone_url,
            "sha": head_sha,
            "baseRef": "main",
            "baseSha": base_sha,
            "tier": "rc",
            "imageDigest": null,
            "toolchain": MAC_TOOLCHAIN,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 2,
            "memoryGb": 4,
            "timeoutSeconds": 60,
            "leaseToken": "lease-plan"
        }));
        // 2. Producer task on darwin/arm64
        st.claims.push_back(json!({
            "check": { "id": "chk-produce", "name": "mac-produce", "pipelineRunId": "run-1", "sha": head_sha },
            "repository": "demo-repo",
            "gitCloneUrl": clone_url,
            "sha": head_sha,
            "baseRef": "main",
            "baseSha": base_sha,
            "tier": "rc",
            "imageDigest": null,
            "toolchain": MAC_TOOLCHAIN,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 2,
            "memoryGb": 4,
            "timeoutSeconds": 60,
            "leaseToken": "lease-produce"
        }));
    }

    let st_srv = Arc::clone(&state);
    let clone_url_srv = clone_url.clone();
    let head_sha_srv = head_sha.clone();
    let base_sha_srv = base_sha.clone();
    let forge_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        let body_json: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                st.registered.push(body_json);
                HttpResponse::json(201, json!({ "data": { "id": "runner-mac-1" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/plan") => {
                st.plan_reports.push((p.to_string(), body_json));
                HttpResponse::json(
                    200,
                    json!({ "data": { "reusedCount": 0, "queuedCount": 2 } }),
                )
            }
            ("POST", p) if p.ends_with("/report") => {
                // Once `chk-produce` reports its outputs, enqueue `chk-consume` using those outputs.
                if p.contains("chk-produce") {
                    let outs = body_json["outputs"].as_array().cloned().unwrap_or_default();
                    let bundle_val = outs
                        .iter()
                        .find(|o| o["name"] == "bundle")
                        .and_then(|o| o["value"].as_str())
                        .unwrap_or("")
                        .to_string();
                    let ver_val = outs
                        .iter()
                        .find(|o| o["name"] == "ver")
                        .and_then(|o| o["value"].as_str())
                        .unwrap_or("")
                        .to_string();
                    st.claims.push_back(json!({
                        "check": { "id": "chk-consume", "name": "mac-consume", "pipelineRunId": "run-1", "sha": head_sha_srv },
                        "repository": "demo-repo",
                        "gitCloneUrl": clone_url_srv,
                        "sha": head_sha_srv,
                        "baseRef": "main",
                        "baseSha": base_sha_srv,
                        "tier": "rc",
                        "imageDigest": null,
                        "toolchain": MAC_TOOLCHAIN,
                        "platform": "darwin/arm64",
                        "uses": [
                            { "task": "mac-produce", "output": "bundle", "value": bundle_val },
                            { "task": "mac-produce", "output": "ver", "value": ver_val }
                        ],
                        "cores": 2,
                        "memoryGb": 4,
                        "timeoutSeconds": 60,
                        "leaseToken": "lease-consume"
                    }));
                }
                st.check_reports.push((p.to_string(), body_json));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                st.heartbeats.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let mut cfg = host_runner_config(
        forge_url.clone(),
        &store_dir,
        &work_dir,
        plan_bin_path.to_string_lossy().into_owned(),
        Some(MAC_TOOLCHAIN.into()),
    );
    // Run sequentially so chk-produce completes before chk-consume claims.
    cfg.max_concurrency = 1;

    let mut runner = Runner::new(cfg).expect("Runner::new without pods_url");
    let health = HealthServer::bind("127.0.0.1:0", runner.state_handle())
        .await
        .expect("bind health");
    let status_url = format!("http://{}/status", health.local_addr());

    let processed = runner.run().await.expect("run host executor");
    assert_eq!(processed, 3);

    // Verify /status reports host executor with no pod template.
    let status_body: Value = reqwest::Client::new()
        .get(&status_url)
        .send()
        .await
        .unwrap()
        .json()
        .await
        .unwrap();
    assert_eq!(status_body["executor"], "host");
    assert_eq!(status_body["sandboxProfileId"], HOST_SANDBOX_LABEL);
    assert!(status_body["templateId"].is_null());
    assert_eq!(status_body["healthy"], true);
    assert_eq!(status_body["processedChecks"], 3);
    health.shutdown().await;

    let st = state.lock().unwrap();
    assert_eq!(st.registered.len(), 1);
    assert_eq!(st.registered[0]["platforms"], json!(["darwin/arm64"]));

    // Plan report must preserve Linux task's imageDigest AND macOS task's toolchain.
    assert_eq!(st.plan_reports.len(), 1);
    let plan_report = &st.plan_reports[0].1;
    assert!(plan_report["imageDigest"].is_null());
    assert_eq!(plan_report["toolchain"], MAC_TOOLCHAIN);
    assert_eq!(plan_report["platform"], "darwin/arm64");
    assert_eq!(plan_report["evidence"]["sandbox"], HOST_SANDBOX_LABEL);
    assert_eq!(plan_report["evidence"]["fetchedSha"], head_sha);
    let planned_tasks = plan_report["plan"]["tasks"].as_array().unwrap();
    let linux_task = planned_tasks
        .iter()
        .find(|t| t["name"] == "linux-build")
        .unwrap();
    assert_eq!(linux_task["imageDigest"], LINUX_IMAGE);
    assert!(linux_task["toolchain"].is_null());
    let mac_task = planned_tasks
        .iter()
        .find(|t| t["name"] == "mac-produce")
        .unwrap();
    assert!(mac_task["imageDigest"].is_null());
    assert_eq!(mac_task["toolchain"], MAC_TOOLCHAIN);

    // Check reports: produce + consume both passed with host evidence & outputs.
    assert_eq!(st.check_reports.len(), 2);
    let produce_rep = &st.check_reports[0].1;
    assert_eq!(produce_rep["result"], "passed");
    assert!(produce_rep["imageDigest"].is_null());
    assert_eq!(produce_rep["toolchain"], MAC_TOOLCHAIN);
    assert_eq!(produce_rep["evidence"]["sandbox"], HOST_SANDBOX_LABEL);
    let outs = produce_rep["outputs"].as_array().unwrap();
    assert_eq!(outs.len(), 3);
    assert!(outs[0]["value"].as_str().unwrap().starts_with("blob:"));
    assert_eq!(outs[0]["contentDigest"].as_str().unwrap().len(), 64);
    assert_eq!(outs[1]["value"], "v1.2.3");
    assert_eq!(outs[2]["value"], OUT_IMAGE_DIGEST);

    let consume_rep = &st.check_reports[1].1;
    assert_eq!(consume_rep["result"], "passed");
    assert!(consume_rep["summary"]
        .as_str()
        .unwrap()
        .contains("consumed-ok"));

    // All per-check temporary workspaces must be removed after completion.
    let leftovers: Vec<_> = fs::read_dir(&work_dir)
        .unwrap()
        .map(|e| e.unwrap().file_name())
        .collect();
    assert!(
        leftovers.is_empty(),
        "expected no leftover host workspaces, found {leftovers:?}"
    );
}

#[tokio::test]
async fn host_executor_fails_closed_on_ineligible_claims_and_reports_errored() {
    let root = TempDir::new("fail-closed");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    let st_srv = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        let body_json: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "runner-fc" } }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.check_reports.push((p.to_string(), body_json));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let cfg = host_runner_config(
        forge_url.clone(),
        &store_dir,
        &work_dir,
        "superschematic".into(),
        Some(MAC_TOOLCHAIN.into()),
    );
    let base_claim = superschematic_tasks_runner::forge::CheckClaim {
        check: superschematic_tasks_runner::forge::ClaimedCheck {
            id: "chk-1".into(),
            name: "task-a".into(),
            pipeline_run_id: Some("run-1".into()),
            change_id: None,
            sha: Some("a".repeat(40)),
        },
        repository: "demo".into(),
        git_clone_url: "file:///nonexistent".into(),
        sha: "a".repeat(40),
        base_ref: None,
        base_sha: None,
        tier: Some("rc".into()),
        image_digest: None,
        toolchain: Some(MAC_TOOLCHAIN.into()),
        platform: Some("darwin/arm64".into()),
        uses: None,
        services: None,
        credential_bindings: None,
        cores: Some(2),
        memory_gb: Some(4),
        timeout_seconds: Some(30),
        lease_token: "tok-1".into(),
        traceparent: None,
        test_timings: None,
        task_name: None,
        shard_index: None,
        shard_total: None,
    };

    // Valid host claim passes preflight.
    validate_claim_for_host(&cfg, &base_claim).expect("valid host claim");

    // 1. Container image claim rejected.
    let mut img_claim = base_claim.clone();
    img_claim.toolchain = None;
    img_claim.image_digest = Some(LINUX_IMAGE.into());
    assert!(validate_claim_for_host(&cfg, &img_claim).is_err());

    // 2. Mismatched toolchain digest rejected.
    let mut bad_tc_claim = base_claim.clone();
    bad_tc_claim.toolchain = Some(OTHER_TOOLCHAIN.into());
    assert!(validate_claim_for_host(&cfg, &bad_tc_claim).is_err());

    // 3. Missing --toolchain-digest on runner when claim pins toolchain rejected.
    let mut no_tc_cfg = cfg.clone();
    no_tc_cfg.toolchain_digest = None;
    assert!(validate_claim_for_host(&no_tc_cfg, &base_claim).is_err());

    // 4. Mismatched platform rejected.
    let mut bad_plat_claim = base_claim.clone();
    bad_plat_claim.platform = Some("linux/amd64".into());
    assert!(validate_claim_for_host(&cfg, &bad_plat_claim).is_err());

    // 5. Container sidecar services rejected.
    let mut svc_claim = base_claim.clone();
    svc_claim.services = Some(vec![superschematic_tasks_runner::ServiceSpec {
        name: "postgres".into(),
        image: LINUX_IMAGE.into(),
        command: None,
        env: None,
        ports: Some(vec![5432]),
        tmpfs_mount: None,
        rootless_builder: None,
        privileged: None,
        run_as_user: None,
        run_as_group: None,
        ephemeral_mounts: None,
        resources: None,
    }]);
    assert!(validate_claim_for_host(&cfg, &svc_claim).is_err());

    // 6. Proxy credential bindings rejected.
    let mut cred_claim = base_claim.clone();
    cred_claim.credential_bindings = Some(vec!["signing-key".into()]);
    assert!(validate_claim_for_host(&cfg, &cred_claim).is_err());

    // Execute an ineligible container-image claim through Runner and verify it
    // reports Errored with the claim's imageDigest preserved so the forge accepts it.
    let forge = ForgeClient::new(forge_url, None).unwrap();
    let store = Arc::new(LocalFileStore::new(&store_dir));
    let mut runner = Runner::with_forge_and_store(cfg, forge, store);
    runner.bootstrap().await.unwrap();
    let exec_err = runner
        .execute_claimed_check(&img_claim)
        .await
        .expect_err("container image claim must fail");
    assert!(exec_err.to_string().contains("container image"));

    let st = state.lock().unwrap();
    assert_eq!(st.check_reports.len(), 1);
    assert_eq!(st.check_reports[0].1["result"], "errored");
    assert_eq!(st.check_reports[0].1["imageDigest"], LINUX_IMAGE);
    assert_eq!(
        st.check_reports[0].1["evidence"]["sandbox"],
        HOST_SANDBOX_LABEL
    );
}

#[tokio::test]
async fn host_executor_timeout_kills_process_group_and_cleans_workspace() {
    let root = TempDir::new("timeout");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");
    let pid_file = root.path().join("child.pid");

    let tasks_json = json!({
        "version": 2,
        "toolchain": MAC_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "slow-task": {
                "run": [
                    "sh", "-c",
                    format!("sleep 30 & echo $! > {}; wait", pid_file.display())
                ],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, _base_sha, head_sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    {
        let mut st = state.lock().unwrap();
        st.claims.push_back(json!({
            "check": { "id": "chk-timeout", "name": "slow-task", "pipelineRunId": "run-t", "sha": head_sha },
            "repository": "timeout-repo",
            "gitCloneUrl": clone_url,
            "sha": head_sha,
            "tier": "rc",
            "imageDigest": null,
            "toolchain": MAC_TOOLCHAIN,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 1,
            "leaseToken": "lease-timeout"
        }));
    }

    let st_srv = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        let body_json: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "runner-timeout" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.check_reports.push((p.to_string(), body_json));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                st.heartbeats.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let cfg = host_runner_config(
        forge_url,
        &store_dir,
        &work_dir,
        "superschematic".into(),
        Some(MAC_TOOLCHAIN.into()),
    );
    let mut runner = Runner::new(cfg).unwrap();
    let start = Instant::now();
    let processed = runner.run().await.expect("run timeout check");
    assert_eq!(processed, 1);
    assert!(
        start.elapsed() < Duration::from_secs(10),
        "timed out check took too long: {:?}",
        start.elapsed()
    );

    {
        let st = state.lock().unwrap();
        assert_eq!(st.check_reports.len(), 1);
        assert_eq!(st.check_reports[0].1["result"], "errored");
        assert!(st.check_reports[0].1["summary"]
            .as_str()
            .unwrap()
            .contains("state=timed_out"));
    }

    // Verify background grandchild in the process group was terminated.
    #[cfg(unix)]
    if let Ok(raw) = fs::read_to_string(&pid_file) {
        if let Ok(pid) = raw.trim().parse::<i32>() {
            tokio::time::sleep(Duration::from_millis(100)).await;
            let alive = unsafe { libc::kill(pid, 0) } == 0;
            assert!(
                !alive,
                "expected background child pid {pid} in timed-out process group to be terminated"
            );
        }
    }

    let leftovers: Vec<_> = fs::read_dir(&work_dir)
        .unwrap()
        .map(|e| e.unwrap().file_name())
        .collect();
    assert!(leftovers.is_empty(), "leftover workspaces: {leftovers:?}");
}

#[tokio::test]
async fn host_executor_renews_lease_and_reports_nonzero_exit_as_failed() {
    let root = TempDir::new("failed");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    let tasks_json = json!({
        "version": 2,
        "toolchain": MAC_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "failing-task": {
                "run": ["sh", "-c", "sleep 0.15; echo boom-stderr >&2; exit 42"],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, _base_sha, head_sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    {
        let mut st = state.lock().unwrap();
        st.claims.push_back(json!({
            "check": { "id": "chk-fail", "name": "failing-task", "pipelineRunId": "run-f", "sha": head_sha },
            "repository": "fail-repo",
            "gitCloneUrl": clone_url,
            "sha": head_sha,
            "tier": "rc",
            "imageDigest": null,
            "toolchain": MAC_TOOLCHAIN,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 30,
            "leaseToken": "lease-fail"
        }));
    }

    let st_srv = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        let body_json: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "runner-fail" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.check_reports.push((p.to_string(), body_json));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                st.heartbeats.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let cfg = host_runner_config(
        forge_url,
        &store_dir,
        &work_dir,
        "superschematic".into(),
        Some(MAC_TOOLCHAIN.into()),
    );
    let mut runner = Runner::new(cfg)
        .unwrap()
        .with_lease_renew_interval(Duration::from_millis(30));
    let processed = runner.run().await.expect("run failing check");
    assert_eq!(processed, 1);

    let st = state.lock().unwrap();
    assert!(
        !st.heartbeats.is_empty(),
        "expected at least one lease heartbeat while host task executed"
    );
    assert_eq!(st.check_reports.len(), 1);
    let rep = &st.check_reports[0].1;
    assert_eq!(rep["result"], "failed");
    let summary = rep["summary"].as_str().unwrap();
    assert!(summary.contains("exit_code=42"), "summary: {summary}");
    assert!(summary.contains("boom-stderr"), "summary: {summary}");
}

#[tokio::test]
async fn host_executor_runs_concurrent_checks_on_same_repo_in_isolated_workspaces() {
    let root = TempDir::new("concurrent");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    let tasks_json = json!({
        "version": 2,
        "toolchain": MAC_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "parallel-task": {
                "run": ["sh", "-c", "set -e; test -f src.txt; pwd; sleep 0.08"],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, _base_sha, head_sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    {
        let mut st = state.lock().unwrap();
        for idx in 1..=3 {
            st.claims.push_back(json!({
                "check": { "id": format!("chk-par-{idx}"), "name": "parallel-task", "pipelineRunId": "run-p", "sha": head_sha },
                "repository": "shared-repo",
                "gitCloneUrl": clone_url,
                "sha": head_sha,
                "tier": "rc",
                "imageDigest": null,
                "toolchain": MAC_TOOLCHAIN,
                "platform": "darwin/arm64",
                "uses": [],
                "cores": 2,
                "memoryGb": 4,
                "timeoutSeconds": 30,
                "leaseToken": format!("lease-par-{idx}")
            }));
        }
    }

    let st_srv = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        let body_json: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "runner-par" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.check_reports.push((p.to_string(), body_json));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                st.heartbeats.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let mut cfg = host_runner_config(
        forge_url,
        &store_dir,
        &work_dir,
        "superschematic".into(),
        Some(MAC_TOOLCHAIN.into()),
    );
    cfg.max_concurrency = 3;
    cfg.cores = 8;
    cfg.memory_gb = 16;

    let mut runner = Runner::new(cfg).unwrap();
    let processed = runner.run().await.expect("run 3 concurrent host checks");
    assert_eq!(processed, 3);

    let st = state.lock().unwrap();
    assert_eq!(st.check_reports.len(), 3);
    let mut snapshots = std::collections::BTreeSet::new();
    for (_path, rep) in &st.check_reports {
        assert_eq!(rep["result"], "passed");
        assert_eq!(rep["evidence"]["sandbox"], HOST_SANDBOX_LABEL);
        let snap = rep["evidence"]["snapshot"].as_str().unwrap().to_string();
        assert!(
            snapshots.insert(snap),
            "duplicate snapshot id across concurrent checks"
        );
    }
    assert_eq!(snapshots.len(), 3);

    let leftovers: Vec<_> = fs::read_dir(&work_dir)
        .unwrap()
        .map(|e| e.unwrap().file_name())
        .collect();
    assert!(leftovers.is_empty(), "leftover workspaces: {leftovers:?}");
}

#[tokio::test]
async fn host_executor_interleaves_stdout_and_stderr_chronologically_in_summary() {
    let root = TempDir::new("interleaved-logs");
    let store_dir = root.path().join("store");
    let work_dir = root.path().join("work");

    // Emit more than 60 early progress lines to stderr, then failure details
    // to stdout, then a final error line to stderr (matching `cargo test`
    // output). The 60-line failure summary tail must retain the late stdout
    // failure lines in chronological order rather than burying them behind
    // early stderr lines.
    let script = concat!(
        "i=1; while [ \"$i\" -le 65 ]; do printf 'compiling-step-%02d\\n' \"$i\" >&2; i=$((i + 1)); done; ",
        "echo 'failures:'; ",
        "echo 'test my_failing_case ... FAILED'; ",
        "echo 'assertion left == right failed'; ",
        "echo 'error: test failed' >&2; ",
        "exit 101"
    );

    let tasks_json = json!({
        "version": 2,
        "toolchain": MAC_TOOLCHAIN,
        "platform": "darwin/arm64",
        "tasks": {
            "interleaved-fail": {
                "run": ["sh", "-c", script],
                "hermetic": false,
                "inputs": [{ "kind": "path", "spec": { "paths": ["src.txt"] } }]
            }
        }
    })
    .to_string();

    let (bare_repo, _base_sha, head_sha) = init_test_repo(root.path(), &tasks_json);
    let clone_url = format!("file://{}", bare_repo.display());

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    {
        let mut st = state.lock().unwrap();
        st.claims.push_back(json!({
            "check": { "id": "chk-interleave", "name": "interleaved-fail", "pipelineRunId": "run-i", "sha": head_sha },
            "repository": "interleave-repo",
            "gitCloneUrl": clone_url,
            "sha": head_sha,
            "tier": "rc",
            "imageDigest": null,
            "toolchain": MAC_TOOLCHAIN,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 30,
            "leaseToken": "lease-interleave"
        }));
    }

    let st_srv = Arc::clone(&state);
    let forge_url = start_server(move |req| {
        let mut st = st_srv.lock().unwrap();
        let body_json: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "runner-interleave" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.check_reports.push((p.to_string(), body_json));
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                st.heartbeats.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let cfg = host_runner_config(
        forge_url,
        &store_dir,
        &work_dir,
        "superschematic".into(),
        Some(MAC_TOOLCHAIN.into()),
    );
    let mut runner = Runner::new(cfg).unwrap();
    let processed = runner.run().await.expect("run interleaved check");
    assert_eq!(processed, 1);

    let st = state.lock().unwrap();
    assert_eq!(st.check_reports.len(), 1);
    let rep = &st.check_reports[0].1;
    assert_eq!(rep["result"], "failed");
    let summary = rep["summary"].as_str().unwrap();
    assert!(summary.contains("exit_code=101"), "summary: {summary}");
    assert!(
        !summary.contains("compiling-step-01"),
        "early stderr should be trimmed from 60-line failure summary tail: {summary}"
    );
    let pos_stderr_early = summary
        .find("compiling-step-65")
        .unwrap_or_else(|| panic!("expected late stderr progress line in summary: {summary}"));
    let pos_stdout_fail = summary
        .find("test my_failing_case ... FAILED")
        .unwrap_or_else(|| panic!("expected stdout failure line in summary: {summary}"));
    let pos_stdout_assert = summary
        .find("assertion left == right failed")
        .unwrap_or_else(|| panic!("expected stdout assertion line in summary: {summary}"));
    let pos_stderr_final = summary
        .find("error: test failed")
        .unwrap_or_else(|| panic!("expected final stderr error line in summary: {summary}"));
    assert!(
        pos_stderr_early < pos_stdout_fail
            && pos_stdout_fail < pos_stdout_assert
            && pos_stdout_assert < pos_stderr_final,
        "expected chronological stdout/stderr ordering in summary: {summary}"
    );
}
