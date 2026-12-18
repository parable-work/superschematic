use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::PathBuf;
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use superschematic_tasks_runner::{
    parse_args, parse_args_with_env, ExecutorMode, ForgeClient, GitMode, ParsedArgs, PodsClient,
    Runner, RunnerConfig, TasksRunnerEnvConfig, DEFAULT_INLINE_FILE_LIMIT_BYTES,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

struct TempDir(PathBuf);

impl TempDir {
    fn new(label: &str) -> Self {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-{label}-{}-{id}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).expect("create temp dir");
        Self(dir)
    }

    fn path(&self) -> &std::path::Path {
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
    headers: BTreeMap<String, String>,
    body: String,
}

fn ok_json(data: Value) -> (u16, String, String) {
    (
        200,
        "application/json".into(),
        json!({"data": data, "meta": {"requestId": "req-test"}}).to_string(),
    )
}

fn created_json(data: Value) -> (u16, String, String) {
    (
        201,
        "application/json".into(),
        json!({"data": data, "meta": {"requestId": "req-test"}}).to_string(),
    )
}

async fn start_mock_server<F>(handler: F) -> String
where
    F: Fn(HttpRequest) -> (u16, String, String) + Send + Sync + 'static,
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
                let (status, content_type, body) = h(req);
                let reason = match status {
                    200 => "OK",
                    201 => "Created",
                    204 => "No Content",
                    400 => "Bad Request",
                    404 => "Not Found",
                    409 => "Conflict",
                    _ => "Error",
                };
                let resp = format!(
                    "HTTP/1.1 {status} {reason}\r\nContent-Type: {content_type}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = stream.write_all(resp.as_bytes()).await;
            });
        }
    });
    format!("http://{addr}")
}

async fn read_http_request(stream: &mut tokio::net::TcpStream) -> Option<HttpRequest> {
    let mut buf = Vec::new();
    let mut tmp = [0u8; 4096];
    let header_end;
    loop {
        let n = stream.read(&mut tmp).await.ok()?;
        if n == 0 {
            return None;
        }
        buf.extend_from_slice(&tmp[..n]);
        if let Some(pos) = find_subslice(&buf, b"\r\n\r\n") {
            header_end = pos + 4;
            break;
        }
    }
    let header_str = String::from_utf8_lossy(&buf[..header_end - 4]).to_string();
    let mut lines = header_str.lines();
    let req_line = lines.next()?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next()?.to_string();
    let path = parts.next()?.to_string();

    let mut headers = BTreeMap::new();
    let mut content_len = 0usize;
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            let key = k.trim().to_ascii_lowercase();
            let val = v.trim().to_string();
            if key == "content-length" {
                content_len = val.parse::<usize>().unwrap_or(0);
            }
            headers.insert(key, val);
        }
    }

    while buf.len() < header_end + content_len {
        let n = stream.read(&mut tmp).await.ok()?;
        if n == 0 {
            break;
        }
        buf.extend_from_slice(&tmp[..n]);
    }
    let body = String::from_utf8_lossy(&buf[header_end..header_end + content_len]).to_string();
    Some(HttpRequest {
        method,
        path,
        headers,
        body,
    })
}

fn find_subslice(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    haystack.windows(needle.len()).position(|w| w == needle)
}

#[test]
fn parse_args_supports_all_flags_and_validation() {
    let parsed = parse_args([
        "--forge-url",
        "http://127.0.0.1:4000",
        "--forge-token",
        "ftok",
        "--pods-url",
        "http://127.0.0.1:5000",
        "--pods-token",
        "ptok",
        "--pods-template-id",
        "tpl-1",
        "--pods-image-ref",
        "local:custom",
        "--pods-trust-class",
        "sandbox",
        "--name",
        "runner-a",
        "--trust-class",
        "trusted-ci",
        "--platform",
        "linux/amd64",
        "--section",
        "forge",
        "--task-file",
        "ops/tasks.json",
        "--plan-bin",
        "/usr/local/bin/superschematic",
        "--plan-image-digest",
        "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
        "--output-store",
        "/tmp/out-store",
        "--workspace-dir",
        "/work/custom",
        "--image-map",
        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa=registry.example/ci:a",
        "--image-map",
        "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb=registry.example/ci:b",
        "--cores",
        "8",
        "--memory-gb",
        "16",
        "--max-concurrency",
        "6",
        "--label",
        "gpu",
        "--label",
        "arm64",
        "--poll-interval-ms",
        "100",
        "--git-mode",
        "clone",
        "--pod-ready-timeout-secs",
        "300",
        "--once",
    ])
    .expect("parse valid args");

    let ParsedArgs::Run(cfg) = parsed else {
        panic!("expected Run");
    };
    assert_eq!(cfg.forge_url, "http://127.0.0.1:4000");
    assert_eq!(cfg.forge_token.as_deref(), Some("ftok"));
    assert_eq!(cfg.pods_url, "http://127.0.0.1:5000");
    assert_eq!(cfg.pods_token.as_deref(), Some("ptok"));
    assert_eq!(cfg.pods_template_id.as_deref(), Some("tpl-1"));
    assert_eq!(cfg.pods_image_ref, "local:custom");
    assert_eq!(cfg.pods_trust_class, "sandbox");
    assert_eq!(cfg.name, "runner-a");
    assert_eq!(cfg.trust_class, "trusted-ci");
    assert_eq!(cfg.platform, "linux/amd64");
    assert_eq!(cfg.section, "forge");
    assert_eq!(cfg.task_file, "ops/tasks.json");
    assert_eq!(cfg.plan_bin, "/usr/local/bin/superschematic");
    assert_eq!(cfg.workspace_dir, "/work/custom");
    assert_eq!(cfg.image_map.len(), 2);
    assert_eq!(
        cfg.image_map
            .get("sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
            .map(String::as_str),
        Some("registry.example/ci:a")
    );
    assert_eq!(cfg.cores, 8);
    assert_eq!(cfg.memory_gb, 16);
    assert_eq!(cfg.max_concurrency, 6);
    assert_eq!(cfg.labels, vec!["gpu", "arm64"]);
    assert_eq!(cfg.poll_interval_ms, 100);
    assert_eq!(cfg.git_mode, GitMode::Clone);
    assert_eq!(cfg.pod_ready_timeout_secs, 300);
    assert!(cfg.once);
}

#[test]
fn parse_args_defaults_and_validation() {
    let ParsedArgs::Run(defaults) =
        parse_args(["--forge-url", "http://x", "--pods-url", "http://y"]).unwrap()
    else {
        panic!("expected Run");
    };
    assert_eq!(defaults.git_mode, GitMode::Bundle);
    assert_eq!(defaults.pod_ready_timeout_secs, 240);
    assert_eq!(defaults.max_concurrency, 4);
    assert_eq!(defaults.workspace_dir, "/workspace");
    assert!(defaults.image_map.is_empty());

    assert!(parse_args([
        "--forge-url",
        "http://x",
        "--pods-url",
        "http://y",
        "--max-concurrency",
        "0",
    ])
    .is_err());
    assert!(parse_args([
        "--forge-url",
        "http://x",
        "--pods-url",
        "http://y",
        "--workspace-dir",
        "",
    ])
    .is_err());
    assert!(parse_args([
        "--forge-url",
        "http://x",
        "--pods-url",
        "http://y",
        "--image-map",
        "missing-equals",
    ])
    .is_err());
}

fn assert_redacted_secrets(text: &str, marker: &str) {
    assert!(!text.contains("super-secret-forge-tok"));
    assert!(!text.contains("super-secret-pods-tok"));
    assert!(!text.contains("super-secret-store-tok"));
    assert!(text.contains(marker));
}

#[test]
fn env_config_defaults_mask_secrets_and_allow_cli_overrides() {
    let env_cfg = TasksRunnerEnvConfig {
        tasks_runner_executor: "sandbox".into(),
        tasks_runner_forge_url: "http://env-forge:4000".into(),
        tasks_runner_forge_token: "super-secret-forge-tok".into(),
        tasks_runner_pods_url: "http://env-pods:5000".into(),
        tasks_runner_pods_token: "super-secret-pods-tok".into(),
        tasks_runner_pods_template_id: "tpl-env".into(),
        tasks_runner_pods_base_id: "base-env-1".into(),
        tasks_runner_pods_image_ref: "local:env-shell".into(),
        tasks_runner_pods_trust_class: "untrusted".into(),
        tasks_runner_cache_mounts: "cargo=/cache/cargo:/root/.cargo:ro".into(),
        tasks_runner_toolchain_digest: String::new(),
        tasks_runner_host_workdir: String::new(),
        tasks_runner_host_env_allow: String::new(),
        tasks_runner_name: "env-runner".into(),
        tasks_runner_trust_class: "untrusted-ci".into(),
        tasks_runner_platform: "linux/arm64".into(),
        tasks_runner_section: "ci".into(),
        tasks_runner_task_file: "tasks.json".into(),
        tasks_runner_plan_bin: "/opt/superschematic".into(),
        tasks_runner_plan_image_digest: String::new(),
        tasks_runner_output_store: "/tmp/env-store".into(),
        tasks_runner_output_store_url: "file:///tmp/env-store".into(),
        tasks_runner_output_store_token: "super-secret-store-tok".into(),
        tasks_runner_gcs_metadata_url: "http://127.0.0.1:9999/token".into(),
        tasks_runner_listen_addr: "0.0.0.0:8080".into(),
        tasks_runner_inline_file_limit_bytes: 2048,
        tasks_runner_git_mode: "clone".into(),
        tasks_runner_pod_ready_timeout_secs: 180,
        tasks_runner_cores: 6,
        tasks_runner_memory_gb: 12,
        tasks_runner_hardware_class: String::new(),
        tasks_runner_runtime_class: String::new(),
        tasks_runner_storage_tier: String::new(),
        tasks_runner_max_concurrency: 3,
        tasks_runner_workspace_dir: "/env/work".into(),
        tasks_runner_image_map:
            "sha256:1111111111111111111111111111111111111111111111111111111111111111=img:one".into(),
        tasks_runner_poll_interval_ms: 250,
    };

    // Schema-generated Debug impl redacts Secret<string> fields.
    assert_redacted_secrets(&format!("{env_cfg:?}"), "[secret]");

    let ParsedArgs::Run(cfg) =
        parse_args_with_env(["--name", "cli-override", "--git-mode", "bundle"], &env_cfg)
            .expect("parse with env")
    else {
        panic!("expected Run");
    };
    assert_redacted_secrets(&format!("{cfg:?}"), "[REDACTED]");
    assert_eq!(
        (
            cfg.output_store_token.as_deref(),
            cfg.gcs_metadata_url.as_deref(),
            cfg.listen_addr.as_deref(),
        ),
        (
            Some("super-secret-store-tok"),
            Some("http://127.0.0.1:9999/token"),
            Some("0.0.0.0:8080"),
        )
    );
    assert_eq!(cfg.forge_url, "http://env-forge:4000");
    assert_eq!(cfg.forge_token.as_deref(), Some("super-secret-forge-tok"));
    assert_eq!(cfg.pods_url, "http://env-pods:5000");
    assert_eq!(cfg.pods_token.as_deref(), Some("super-secret-pods-tok"));
    assert_eq!(cfg.pods_template_id.as_deref(), Some("tpl-env"));
    assert_eq!(cfg.pods_base_id.as_deref(), Some("base-env-1"));
    assert_eq!(cfg.cache_mounts.len(), 1);
    assert_eq!(cfg.cache_mounts[0].name, "cargo");
    assert_eq!(cfg.cache_mounts[0].source, "/cache/cargo");
    assert_eq!(cfg.cache_mounts[0].mount_path, "/root/.cargo");
    assert!(cfg.cache_mounts[0].read_only);
    assert_eq!(
        cfg.output_store_url.as_deref(),
        Some("file:///tmp/env-store")
    );
    assert_eq!(cfg.inline_file_limit_bytes, 2048);
    assert_eq!(cfg.name, "cli-override");
    assert_eq!(cfg.git_mode, GitMode::Bundle);
    assert_eq!(cfg.cores, 6);
    assert_eq!(cfg.memory_gb, 12);
    assert_eq!(cfg.max_concurrency, 3);
    assert_eq!(cfg.workspace_dir, "/env/work");
    assert_eq!(
        cfg.image_map
            .get("sha256:1111111111111111111111111111111111111111111111111111111111111111")
            .map(String::as_str),
        Some("img:one")
    );
    assert_eq!(cfg.pod_ready_timeout_secs, 180);
}

#[test]
fn parse_args_help_and_invalid_flags() {
    assert!(matches!(
        parse_args(["--help"]).unwrap(),
        ParsedArgs::Help(_)
    ));
    for bad in [
        vec!["--forge-url", "http://x"],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--cores",
            "0",
        ],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--git-mode",
            "svn",
        ],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--pod-ready-timeout-secs",
            "0",
        ],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--max-concurrency",
            "0",
        ],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--workspace-dir",
            "",
        ],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--image-map",
            "missing-equals",
        ],
        vec![
            "--forge-url",
            "http://x",
            "--pods-url",
            "http://y",
            "--bogus",
        ],
    ] {
        assert!(
            parse_args(bad.clone()).is_err(),
            "expected error for {bad:?}"
        );
    }
}

#[tokio::test]
async fn end_to_end_plan_build_test_and_blob_restore_flow() {
    let sha = "a".repeat(40);
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let work_build = "1".repeat(64);
    let work_test = "2".repeat(64);
    let key_build = "3".repeat(64);
    let pre_test = "4".repeat(64);
    let inp_digest = "5".repeat(64);

    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "darwin/arm64",
        "sections": {
            "runner": { "tier": "pr", "cores": 2, "memoryGb": 4 }
        },
        "tasks": {
            "build": {
                "run": ["sh", "-c", "mkdir -p dist && echo built > dist/app"],
                "inputs": [{ "kind": "path", "spec": { "paths": ["src"] } }],
                "outputs": [{ "name": "bin", "kind": "paths", "paths": ["dist/app"], "keyBy": "content" }],
                "hermetic": true,
                "sections": {
                    "runner": { "runsOn": ["untrusted-ci"], "labels": ["fast"], "timeoutSeconds": 600 }
                }
            },
            "test": {
                "run": ["sh", "-c", "test -f dist/app"],
                "uses": [{ "task": "build", "output": "bin" }],
                "hermetic": true
            }
        }
    })
    .to_string();

    let plan_json = json!({
        "version": 2,
        "keyVersion": "3:sha1",
        "commit": sha,
        "order": ["build", "test"],
        "tasks": {
            "build": {
                "workHash": work_build,
                "key": key_build,
                "inputs": [{ "kind": "path", "digest": inp_digest, "files": 2 }]
            },
            "test": {
                "workHash": work_test,
                "preKey": pre_test,
                "awaits": [{ "task": "build", "output": "bin", "by": "content" }],
                "uses": [{ "task": "build", "output": "bin" }]
            }
        }
    })
    .to_string();

    let archive_stage = TempDir::new("e2e-archive");
    fs::create_dir_all(archive_stage.path().join("dist")).unwrap();
    fs::write(archive_stage.path().join("dist/app"), b"built\n").unwrap();
    let archive_file = archive_stage.path().join("bin.tar.gz");
    let tar_status = Command::new("tar")
        .current_dir(archive_stage.path())
        .args(["-czf"])
        .arg(&archive_file)
        .args(["--", "dist/app"])
        .status()
        .expect("run tar");
    assert!(tar_status.success());
    let fake_archive = fs::read(&archive_file).unwrap();
    let expected_content_digest =
        superschematic_tasks::digest_paths(archive_stage.path(), &["dist/app"]).unwrap();

    // Shared mock state for assertions.
    #[derive(Default)]
    struct ForgeState {
        registered: Vec<Value>,
        plan_reports: Vec<(String, Value)>,
        check_reports: Vec<(String, Value)>,
        queue: VecDeque<Value>,
        last_blob_value: Option<String>,
    }
    let forge_state = Arc::new(Mutex::new(ForgeState::default()));
    {
        let mut st = forge_state.lock().unwrap();
        st.queue.push_back(json!({
            "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-1", "sha": sha, "extraField": true },
            "repository": "demo/repo",
            "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/repo.git",
            "sha": sha,
            "tier": "pr",
            "imageDigest": img,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 300,
            "leaseToken": "lease-plan"
        }));
        st.queue.push_back(json!({
            "check": { "id": "chk-build", "name": "build", "pipelineRunId": "run-1", "sha": sha },
            "repository": "demo/repo",
            "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/repo.git",
            "sha": sha,
            "tier": "pr",
            "imageDigest": img,
            "platform": "darwin/arm64",
            "uses": [],
            "cores": 2,
            "memoryGb": 4,
            "timeoutSeconds": 600,
            "leaseToken": "lease-build"
        }));
    }

    let fs_ref = Arc::clone(&forge_state);
    let sha_for_forge = sha.clone();
    let img_for_forge = img.to_string();
    let forge_url = start_mock_server(move |req| {
        assert_eq!(
            req.headers.get("authorization").map(String::as_str),
            Some("Bearer forge-secret")
        );
        let mut st = fs_ref.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.registered.push(body);
                ok_json(json!({"id": "runner-uuid-1"}))
            }
            ("POST", "/api/runners/claim") => {
                if let Some(next) = st.queue.pop_front() {
                    ok_json(next)
                } else {
                    ok_json(Value::Null)
                }
            }
            ("POST", p) if p.ends_with("/plan") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.plan_reports.push((p.to_string(), body));
                ok_json(json!({"reusedCount": 0, "queuedCount": 2}))
            }
            ("POST", p) if p.ends_with("/report") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                // After build passes, enqueue the downstream `test` check referencing the reported blob.
                if p == "/api/checks/chk-build/report" {
                    let blob_val = body["outputs"][0]["value"].as_str().unwrap().to_string();
                    st.last_blob_value = Some(blob_val.clone());
                    st.queue.push_back(json!({
                        "check": { "id": "chk-test", "name": "test", "pipelineRunId": "run-1", "sha": sha_for_forge },
                        "repository": "demo/repo",
                        "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/repo.git",
                        "sha": sha_for_forge,
                        "tier": "pr",
                        "imageDigest": img_for_forge,
                        "platform": "darwin/arm64",
                        "uses": [{ "task": "build", "output": "bin", "value": blob_val }],
                        "cores": 2,
                        "memoryGb": 4,
                        "timeoutSeconds": 600,
                        "leaseToken": "lease-test"
                    }));
                }
                st.check_reports.push((p.to_string(), body));
                ok_json(json!({"id": "chk-done"}))
            }
            ("POST", p) if p.ends_with("/heartbeat") => ok_json(json!({"ok": true})),
            _ => (
                404,
                "application/json".into(),
                json!({"error": "not found"}).to_string(),
            ),
        }
    })
    .await;

    #[derive(Default)]
    struct PodsState {
        next_pod: u32,
        next_exec: u32,
        templates: Vec<Value>,
        created_pods: Vec<(String, Value)>,
        deleted_pods: Vec<String>,
        uploaded_files: Vec<(String, String, Vec<u8>)>,
        exec_shells: Vec<String>,
    }
    let pods_state = Arc::new(Mutex::new(PodsState::default()));
    let ps_ref = Arc::clone(&pods_state);
    let plan_bytes_b64 = BASE64.encode(plan_json.as_bytes());
    let file_bytes_b64 = BASE64.encode(task_file_json.as_bytes());
    let archive_b64 = BASE64.encode(&fake_archive);

    let pods_url = start_mock_server(move |req| {
        assert_eq!(
            req.headers.get("authorization").map(String::as_str),
            Some("Bearer pods-secret")
        );
        let mut st = ps_ref.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                ok_json(json!({"profiles": [{"profileId": "local-shell-v1"}]}))
            }
            ("POST", "/api/v1/templates") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                let name = body["name"].as_str().unwrap_or_default().to_string();
                let digest = body["digest"].as_str().unwrap_or_default().to_string();
                st.templates.push(body);
                created_json(json!({"id": "tpl-auto-1", "name": name, "digest": digest}))
            }
            ("POST", "/api/v1/pods") => {
                st.next_pod += 1;
                let id = format!("pod-{}", st.next_pod);
                let idem = req
                    .headers
                    .get("idempotency-key")
                    .cloned()
                    .unwrap_or_default();
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.created_pods.push((idem, body));
                created_json(json!({"podId": id}))
            }
            ("GET", p)
                if p.starts_with("/api/v1/pods/")
                    && !p.contains("/executions")
                    && !p.contains("/files") =>
            {
                ok_json(
                    json!({"state": "running", "runtimeEpoch": 7, "readiness": {"commands_ready": true}}),
                )
            }
            ("POST", p) if p.ends_with("/executions") => {
                st.next_exec += 1;
                let id = format!("exec-{}", st.next_exec);
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.exec_shells
                    .push(body["shell"].as_str().unwrap().to_string());
                created_json(json!({"id": id, "state": "running"}))
            }
            ("GET", p) if p.contains("/executions/") && !p.ends_with("/events?cursor=0") => {
                let id = p.rsplit('/').next().unwrap_or("exec-1");
                ok_json(
                    json!({"id": id, "state": "exited", "exitCode": 0, "attestation": {"jwt": "eyJ.mock.jwt"}}),
                )
            }
            ("GET", p) if p.ends_with("/events?cursor=0") => (
                200,
                "text/event-stream".into(),
                "data: {\"chunk\":\"step ok\\n\"}\n\n".into(),
            ),
            ("PUT", p) if p.ends_with("/files") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                let path = body["path"].as_str().unwrap().to_string();
                let raw = BASE64
                    .decode(body["contentBase64"].as_str().unwrap())
                    .unwrap();
                st.uploaded_files.push((p.to_string(), path.clone(), raw));
                ok_json(json!({"path": path}))
            }
            ("GET", p) if p.contains("/files?path=") => {
                if p.ends_with("path=plan.json") {
                    ok_json(json!({"contentBase64": plan_bytes_b64}))
                } else if p.contains("tasks.json") {
                    ok_json(json!({"contentBase64": file_bytes_b64}))
                } else if p.contains(".out-bin.tar.gz") {
                    ok_json(json!({"contentBase64": archive_b64}))
                } else {
                    (
                        404,
                        "application/json".into(),
                        json!({"error": "missing file"}).to_string(),
                    )
                }
            }
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                let pod_id = p.trim_start_matches("/api/v1/pods/").to_string();
                st.deleted_pods.push(pod_id.clone());
                ok_json(json!({"podId": pod_id}))
            }
            _ => (
                404,
                "application/json".into(),
                json!({"error": format!("unhandled {} {}", req.method, req.path)}).to_string(),
            ),
        }
    })
    .await;

    let store = TempDir::new("store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: Some("forge-secret".into()),
        pods_url: pods_url.clone(),
        pods_token: Some("pods-secret".into()),
        pods_template_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "test-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "darwin/arm64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store.path().to_path_buf(),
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
        labels: vec!["fast".into()],
        poll_interval_ms: 10,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let forge_client = ForgeClient::new(&forge_url, cfg.forge_token.clone()).unwrap();
    let pods_client = PodsClient::new(&pods_url, cfg.pods_token.clone())
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge_client, pods_client);

    let count = runner.run().await.expect("runner.run");
    assert_eq!(count, 3, "expected plan + build + test to execute");
    assert!(runner.status().healthy);
    assert_eq!(runner.status().runner_id.as_deref(), Some("runner-uuid-1"));

    let f_st = forge_state.lock().unwrap();
    assert_eq!(f_st.registered.len(), 1);
    assert_eq!(f_st.plan_reports.len(), 1);
    let (plan_path, plan_body) = &f_st.plan_reports[0];
    assert_eq!(plan_path, "/api/checks/chk-plan/plan");
    assert_eq!(plan_body["evidence"]["fetchedSha"], sha);
    assert_eq!(plan_body["evidence"]["snapshot"], "pod-1");
    assert_eq!(plan_body["evidence"]["sandbox"], "local-shell-v1");
    let tasks = plan_body["plan"]["tasks"].as_array().unwrap();
    assert_eq!(tasks.len(), 2);
    assert_eq!(tasks[0]["name"], "build");
    assert_eq!(tasks[0]["inputKey"], key_build);
    assert_eq!(tasks[0]["tier"], "pr");
    assert_eq!(tasks[0]["cores"], 2);
    assert_eq!(tasks[0]["memoryGb"], 4);
    assert_eq!(tasks[0]["timeoutSeconds"], 600);
    assert_eq!(tasks[0]["labels"], json!(["fast"]));
    assert_eq!(tasks[1]["name"], "test");
    assert_eq!(tasks[1]["preKey"], pre_test);
    assert_eq!(tasks[1]["uses"][0]["keyBy"], "content");

    assert_eq!(f_st.check_reports.len(), 2);
    assert_eq!(f_st.check_reports[0].0, "/api/checks/chk-build/report");
    assert_eq!(f_st.check_reports[0].1["result"], "passed");
    assert_eq!(f_st.check_reports[0].1["outputs"][0]["name"], "bin");
    assert_eq!(f_st.check_reports[0].1["outputs"][0]["kind"], "paths");
    assert!(f_st.check_reports[0].1["outputs"][0]["value"]
        .as_str()
        .unwrap()
        .starts_with("blob:"));
    assert_eq!(
        f_st.check_reports[0].1["outputs"][0]["contentDigest"],
        expected_content_digest
    );

    assert_eq!(f_st.check_reports[1].0, "/api/checks/chk-test/report");
    assert_eq!(f_st.check_reports[1].1["result"], "passed");
    assert!(f_st.check_reports[1].1["summary"]
        .as_str()
        .unwrap()
        .contains("attestation=present"));

    let p_st = pods_state.lock().unwrap();
    assert_eq!(p_st.templates.len(), 1);
    assert_eq!(p_st.created_pods.len(), 3);
    assert!(p_st.created_pods[0].0.starts_with("check-chk-plan-"));
    assert!(p_st.created_pods[1].0.starts_with("check-chk-build-"));
    assert!(p_st.created_pods[2].0.starts_with("check-chk-test-"));
    assert_eq!(p_st.deleted_pods, vec!["pod-1", "pod-2", "pod-3"]);
    assert_eq!(p_st.uploaded_files.len(), 1);
    assert_eq!(p_st.uploaded_files[0].1, ".restore-0.tar.gz");
    assert_eq!(p_st.uploaded_files[0].2, fake_archive);
}

#[tokio::test]
async fn failed_task_reports_failed_and_always_terminates_pod() {
    run_lint(Readiness::Normal).await;
}

#[tokio::test]
async fn exhausted_gateway_failure_replaces_only_a_confirmed_terminated_pod() {
    run_lint(Readiness::Replace).await;
}

#[tokio::test]
async fn readiness_recovery_stops_on_repeat_failure_or_lost_authority() {
    for case in [
        Readiness::Services,
        Readiness::Repeat,
        Readiness::Cancelled,
        Readiness::CleanupFailed,
        Readiness::Failed,
        Readiness::Expired,
        Readiness::Revoked,
    ] {
        run_lint(case).await;
    }
}

#[tokio::test]
async fn denied_creation_skips_git_and_bundle_errors_still_clean_up() {
    run_lint(Readiness::Denied).await;
    run_lint(Readiness::MissingBundle).await;
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Readiness {
    Denied,
    MissingBundle,
    Normal,
    Services,
    Replace,
    Repeat,
    Cancelled,
    CleanupFailed,
    Failed,
    Expired,
    Revoked,
}

fn assert_replacement_order(log: &[String]) {
    assert!(log[0].starts_with("check-chk-lint-"));
    let replacement = format!("{}-replacement", log[0]);
    assert_eq!(
        log,
        [
            log[0].as_str(),
            "gateway",
            "gateway",
            "delete",
            "terminating",
            "confirmed",
            "renew",
            replacement.as_str(),
            "ready",
            "renew",
            "/api/v1/pods/pod-fail-1/executions",
            "/api/v1/pods/pod-fail-1/executions"
        ]
    );
}

fn assert_pod_cleanup(case: Readiness, log: &[String], store: &TempDir, deletions: usize) {
    let replaced = matches!(case, Readiness::Repeat | Readiness::Revoked);
    assert_eq!(
        log.iter().filter(|e| e.starts_with("check-")).count(),
        1 + usize::from(replaced),
        "{case:?} {log:?}"
    );
    assert_eq!(log.iter().any(|e| e == "delete"), case != Readiness::Denied);
    if matches!(case, Readiness::Denied | Readiness::MissingBundle) {
        assert_eq!(
            store.path().join("git/bundles").exists(),
            case == Readiness::MissingBundle
        );
    }
    assert_eq!(deletions, usize::from(replaced));
}

async fn run_lint(case: Readiness) {
    let store = TempDir::new("fail-store");
    let missing_repo = format!("file://{}/missing", store.path().display());
    let events = Arc::new(Mutex::new(Vec::<String>::new()));
    let forge_events = events.clone();
    let sha = "b".repeat(40);
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "lint": {
                "run": ["false"],
                "outputs": [{ "name": "report", "kind": "paths", "paths": ["out/report.txt"] }],
                "hermetic": false
            }
        }
    })
    .to_string();

    let reports: Arc<Mutex<Vec<Value>>> = Arc::new(Mutex::new(Vec::new()));
    let claimed_once = Arc::new(Mutex::new(false));
    let r_ref = Arc::clone(&reports);
    let c_ref = Arc::clone(&claimed_once);
    let sha_c = sha.clone();
    let forge_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => ok_json(json!({"id": "runner-fail-1"})),
        ("POST", "/api/runners/claim") => {
            let mut flag = c_ref.lock().unwrap();
            if !*flag {
                *flag = true;
                ok_json(json!({
                    "check": { "id": "chk-lint", "name": "lint", "pipelineRunId": "run-2", "sha": sha_c },
                    "repository": "demo/repo",
                    "gitCloneUrl": missing_repo,
                    "sha": sha_c,
                    "tier": "pr",
                    "imageDigest": null,
                    "platform": "linux/amd64",
                    "uses": [],
                    "cores": 1,
                    "memoryGb": 1,
                    "timeoutSeconds": 120,
                    "services": if case == Readiness::Services {json!([{"name":"db","image":"local:db","command":["start"]}])}else{Value::Null},
                    "leaseToken": "lease-lint"
                }))
            } else {
                ok_json(Value::Null)
            }
        }
        ("POST", "/api/checks/chk-lint/heartbeat") => {
            let body: Value = serde_json::from_str(&req.body).unwrap();
            assert_eq!(body["leaseToken"], "lease-lint");
            let mut log = forge_events.lock().unwrap();
            let renewing_after_ready = log.iter().any(|e| e == "ready");
            log.push("renew".into());
            if case == Readiness::Revoked && renewing_after_ready {
                return ok_json(json!({"ok":false}));
            }
            if case == Readiness::Cancelled {
                (409, "application/json".into(), r#"{"error":"cancelled"}"#.into())
            } else {
                ok_json(json!({"ok":true}))
            }
        }
        ("POST", "/api/checks/chk-lint/report") => {
            let body: Value = serde_json::from_str(&req.body).unwrap();
            r_ref.lock().unwrap().push(body);
            ok_json(json!({"id": "chk-lint"}))
        }
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    let deleted: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let exec_count = Arc::new(Mutex::new(0u32));
    let d_ref = Arc::clone(&deleted);
    let e_ref = Arc::clone(&exec_count);
    let file_b64 = BASE64.encode(task_file_json.as_bytes());
    let pod_events = events.clone();
    let pods_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => {
            ok_json(json!({"profiles": [{"profileId": "sandbox-v1"}]}))
        }
        ("POST", "/api/v1/pods") => {
            let key = req.headers["idempotency-key"].clone();
            let first = !key.ends_with("-replacement");
            pod_events.lock().unwrap().push(key);
            if case == Readiness::Denied {
                return (403, "application/json".into(), r#"{"error":"rejected"}"#.into());
            }
            let id = if first && case != Readiness::Normal { "initial" } else { "pod-fail-1" };
            created_json(json!({"podId": id}))
        }
        ("GET", "/api/v1/pods/initial") => {
            let mut log = pod_events.lock().unwrap();
            if case == Readiness::MissingBundle {
                return ok_json(json!({"state":"running", "runtimeEpoch":1, "readiness":{"commands_ready":true}}));
            }
            if case == Readiness::Failed {
                return ok_json(json!({"state":"failed"}));
            }
            if log.iter().any(|e| e=="delete") {
                if case == Readiness::Expired || !log.iter().any(|e| e == "terminating") {
                    if case != Readiness::Expired { log.push("terminating".into()); }
                    return ok_json(json!({"state":"terminating"}));
                }
                log.push("confirmed".into());
                return ok_json(json!({"state":"terminated"}));
            }
            log.push("gateway".into());
            (503, "application/json".into(), r#"{"error":"unavailable"}"#.into())
        }
        ("DELETE", "/api/v1/pods/initial") => {
            pod_events.lock().unwrap().push("delete".into());
            if case == Readiness::CleanupFailed {
                return (403, "application/json".into(), r#"{"error":"rejected"}"#.into());
            }
            ok_json(json!({"podId":"initial"}))
        }
        ("GET", "/api/v1/pods/pod-fail-1") => {
            if case == Readiness::Repeat {
                return (502, "application/json".into(), r#"{"error":"unavailable"}"#.into());
            }
            pod_events.lock().unwrap().push("ready".into());
            ok_json(json!({"state": "running", "runtimeEpoch": 1, "readiness": {"commands_ready": true}}))
        }
        ("POST", path) if path.ends_with("/executions") => {
            pod_events.lock().unwrap().push(path.into());
            let mut n = e_ref.lock().unwrap();
            *n += 1;
            let id = format!("exec-{}", *n);
            created_json(json!({"id": id, "state": "running"}))
        }
        ("GET", "/api/v1/pods/pod-fail-1/executions/exec-1") => {
            ok_json(json!({"id": "exec-1", "state": "exited", "exitCode": 0}))
        }
        ("GET", "/api/v1/pods/pod-fail-1/executions/exec-2") => {
            ok_json(json!({"id": "exec-2", "state": "exited", "exitCode": 2}))
        }
        ("GET", p) if p.ends_with("/events?cursor=0") => (
            200,
            "text/event-stream".into(),
            "data: {\"line\":\"lint error on line 42\"}\n\n".into(),
        ),
        ("GET", p) if p.contains("tasks.json") => ok_json(json!({"contentBase64": file_b64})),
        ("DELETE", "/api/v1/pods/pod-fail-1") => {
            d_ref.lock().unwrap().push("pod-fail-1".into());
            ok_json(json!({"podId": "pod-fail-1"}))
        }
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("existing-tpl".into()),
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "fail-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store.path().to_path_buf(),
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
        git_mode: if matches!(case, Readiness::Denied | Readiness::MissingBundle) {
            GitMode::Bundle
        } else {
            GitMode::Clone
        },
        pod_ready_timeout_secs: if case == Readiness::Expired { 1 } else { 30 },
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_retry_delays(vec![Duration::ZERO])
            .with_poll_interval(Duration::from_millis(5)),
    );
    let outcome = runner.run().await;
    let log = events.lock().unwrap();
    if case == Readiness::Replace {
        assert_replacement_order(&log);
    }
    if !matches!(case, Readiness::Normal | Readiness::Replace) {
        assert_eq!(outcome.expect("check errors keep the runner alive"), 1);
        assert_pod_cleanup(case, &log, &store, deleted.lock().unwrap().len());
        assert_eq!(*exec_count.lock().unwrap(), 0);
        let reps = reports.lock().unwrap();
        assert_eq!(reps.len(), 1);
        assert_eq!(reps[0]["result"], "errored");
        return;
    }
    assert_eq!(outcome.expect("runner completes"), 1);

    let reps = reports.lock().unwrap();
    assert_eq!(reps.len(), 1);
    assert_eq!(reps[0]["result"], "failed");
    assert!(reps[0]["summary"].as_str().unwrap().contains("exit_code=2"));
    assert!(reps[0]["summary"]
        .as_str()
        .unwrap()
        .contains("lint error on line 42"));
    assert_eq!(reps[0]["outputs"].as_array().unwrap().len(), 0);
    assert_eq!(*deleted.lock().unwrap(), vec!["pod-fail-1"]);
    // Only clone (exec-1) and run (exec-2) executed; output packing was skipped on failure.
    assert_eq!(*exec_count.lock().unwrap(), 2);
}

#[tokio::test]
async fn template_409_reuses_existing_and_sse_decodes_utf8_and_base64_payloads() {
    let sha = "c".repeat(40);
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "darwin/arm64",
        "tasks": {
            "hello": {
                "run": ["echo", "hello"],
                "hermetic": true
            }
        }
    })
    .to_string();

    let reports: Arc<Mutex<Vec<Value>>> = Arc::new(Mutex::new(Vec::new()));
    let claimed_once = Arc::new(Mutex::new(false));
    let r_ref = Arc::clone(&reports);
    let c_ref = Arc::clone(&claimed_once);
    let sha_c = sha.clone();
    let forge_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => ok_json(json!({"id": "runner-restart-1"})),
        ("POST", "/api/runners/claim") => {
            let mut flag = c_ref.lock().unwrap();
            if !*flag {
                *flag = true;
                ok_json(json!({
                    "check": { "id": "chk-hello", "name": "hello", "pipelineRunId": "run-3", "sha": sha_c },
                    "repository": "demo/repo",
                    "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/repo.git",
                    "sha": sha_c,
                    "tier": "pr",
                    "imageDigest": img,
                    "platform": "darwin/arm64",
                    "uses": [],
                    "cores": 1,
                    "memoryGb": 1,
                    "timeoutSeconds": 120,
                    "leaseToken": "lease-hello"
                }))
            } else {
                ok_json(Value::Null)
            }
        }
        ("POST", "/api/checks/chk-hello/report") => {
            let body: Value = serde_json::from_str(&req.body).unwrap();
            r_ref.lock().unwrap().push(body);
            ok_json(json!({"id": "chk-hello"}))
        }
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    let pod_reqs: Arc<Mutex<Vec<Value>>> = Arc::new(Mutex::new(Vec::new()));
    let template_idems: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let pr_ref = Arc::clone(&pod_reqs);
    let ti_ref = Arc::clone(&template_idems);
    let file_b64 = BASE64.encode(task_file_json.as_bytes());
    let b64_line = BASE64.encode("base64-decoded-line\n");
    let sse_stream = format!(
        "event: stdout\ndata: {{\"payload\":\"utf8-hello-line\\n\",\"encoding\":\"utf8\"}}\n\n\
         event: stderr\ndata: {{\"payload\":\"{b64_line}\",\"encoding\":\"base64\"}}\n\n"
    );

    let pods_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => {
            ok_json(json!({"profiles": [{"profileId": "local-v1"}]}))
        }
        ("POST", "/api/v1/templates") => {
            if let Some(idem) = req.headers.get("idempotency-key") {
                ti_ref.lock().unwrap().push(idem.clone());
            }
            (
                409,
                "application/json".into(),
                json!({"detail": "already_exists", "code": "already_exists"}).to_string(),
            )
        }
        ("GET", "/api/v1/templates") => ok_json(json!({"items": [
            {"id": "tpl-other", "name": "other-runner", "digest": img},
            {"id": "tpl-existing-42", "name": "tasks-runner-restart-runner", "digest": img}
        ], "next": null})),
        ("POST", "/api/v1/pods") => {
            let body: Value = serde_json::from_str(&req.body).unwrap();
            pr_ref.lock().unwrap().push(body);
            created_json(json!({"podId": "pod-restart-1"}))
        }
        ("GET", "/api/v1/pods/pod-restart-1") => ok_json(
            json!({"state": "running", "runtimeEpoch": 3, "readiness": {"commands_ready": true}}),
        ),
        ("POST", "/api/v1/pods/pod-restart-1/executions") => {
            created_json(json!({"id": "exec-r1", "state": "running"}))
        }
        ("GET", "/api/v1/pods/pod-restart-1/executions/exec-r1") => {
            ok_json(json!({"id": "exec-r1", "state": "exited", "exitCode": 0}))
        }
        ("GET", "/api/v1/pods/pod-restart-1/executions/exec-r1/events?cursor=0") => {
            (200, "text/event-stream".into(), sse_stream.clone())
        }
        ("GET", p) if p.contains("tasks.json") => ok_json(json!({"contentBase64": file_b64})),
        ("DELETE", "/api/v1/pods/pod-restart-1") => ok_json(json!({"podId": "pod-restart-1"})),
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    let store = TempDir::new("restart-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "restart-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "darwin/arm64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store.path().to_path_buf(),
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
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5)),
    );
    let count = runner
        .run()
        .await
        .expect("runner recovers from 409 template");
    assert_eq!(count, 1);

    // Template Idempotency-Key was sent and existing template ID was reused.
    assert_eq!(template_idems.lock().unwrap().len(), 1);
    let preqs = pod_reqs.lock().unwrap();
    assert_eq!(preqs.len(), 1);
    assert_eq!(preqs[0]["templateId"], "tpl-existing-42");

    // Both utf8 and base64 SSE payloads were captured in the check summary.
    let reps = reports.lock().unwrap();
    assert_eq!(reps.len(), 1);
    let summary = reps[0]["summary"].as_str().unwrap();
    assert!(summary.contains("utf8-hello-line"), "summary={summary:?}");
    assert!(
        summary.contains("base64-decoded-line"),
        "summary={summary:?}"
    );
}

#[tokio::test]
async fn bundle_mode_fetches_on_host_and_stages_airgapped_bundle_into_pod() {
    let repo_dir = TempDir::new("src-repo");
    let run_git = |args: &[&str]| -> String {
        let out = Command::new("git")
            .current_dir(repo_dir.path())
            .args(args)
            .output()
            .expect("spawn git");
        assert!(
            out.status.success(),
            "git {:?} failed: {}",
            args,
            String::from_utf8_lossy(&out.stderr)
        );
        String::from_utf8_lossy(&out.stdout).trim().to_string()
    };

    run_git(&["init", "-q"]);
    run_git(&["config", "user.name", "Test User"]);
    run_git(&["config", "user.email", "test@example.com"]);

    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "hello": {
                "run": ["cat", "hello.txt"],
                "hermetic": true
            }
        }
    })
    .to_string();

    fs::create_dir_all(repo_dir.path().join("ci")).unwrap();
    fs::write(repo_dir.path().join("ci/tasks.json"), &task_file_json).unwrap();
    fs::write(repo_dir.path().join("hello.txt"), "airgapped-ok\n").unwrap();
    run_git(&["add", "-A"]);
    run_git(&["commit", "-q", "-m", "initial"]);
    let sha = run_git(&["rev-parse", "HEAD"]);
    let clone_url = format!("file://{}", repo_dir.path().display());

    let work_hello = "9".repeat(64);
    let key_hello = "8".repeat(64);
    let plan_json = json!({
        "version": 2,
        "keyVersion": "3:sha1",
        "commit": sha,
        "order": ["hello"],
        "tasks": {
            "hello": {
                "workHash": work_hello,
                "key": key_hello
            }
        }
    })
    .to_string();

    let queue = Arc::new(Mutex::new(VecDeque::from([
        json!({
            "check": { "id": "chk-bundle-plan", "name": "plan", "pipelineRunId": "run-b", "sha": sha },
            "repository": "acme/airgapped",
            "gitCloneUrl": clone_url,
            "sha": sha,
            "tier": "pr",
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 120,
            "leaseToken": "lease-bp"
        }),
        json!({
            "check": { "id": "chk-bundle-hello", "name": "hello", "pipelineRunId": "run-b", "sha": sha },
            "repository": "acme/airgapped",
            "gitCloneUrl": clone_url,
            "sha": sha,
            "tier": "pr",
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 120,
            "leaseToken": "lease-bh"
        }),
    ])));

    let q_ref = Arc::clone(&queue);
    let forge_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => ok_json(json!({"id": "runner-bundle-1"})),
        ("POST", "/api/runners/claim") => {
            if let Some(next) = q_ref.lock().unwrap().pop_front() {
                ok_json(next)
            } else {
                ok_json(Value::Null)
            }
        }
        ("POST", p) if p.ends_with("/plan") || p.ends_with("/report") => ok_json(json!({})),
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    type UploadedBundles = Arc<Mutex<Vec<(String, Vec<u8>)>>>;
    let uploaded_bundles: UploadedBundles = Arc::new(Mutex::new(Vec::new()));
    let exec_shells: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let pod_counter = Arc::new(Mutex::new(0u32));
    let ub_ref = Arc::clone(&uploaded_bundles);
    let es_ref = Arc::clone(&exec_shells);
    let pc_ref = Arc::clone(&pod_counter);
    let plan_b64 = BASE64.encode(plan_json.as_bytes());
    let file_b64 = BASE64.encode(task_file_json.as_bytes());

    let pods_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => {
            ok_json(json!({"profiles": [{"profileId": "airgap-v1"}]}))
        }
        ("POST", "/api/v1/pods") => {
            let mut n = pc_ref.lock().unwrap();
            *n += 1;
            created_json(json!({"podId": format!("pod-b-{}", *n)}))
        }
        ("GET", p)
            if p.starts_with("/api/v1/pods/")
                && !p.contains("/executions")
                && !p.contains("/files") =>
        {
            ok_json(
                json!({"state": "running", "runtimeEpoch": 1, "readiness": {"commands_ready": true}}),
            )
        }
        ("PUT", p) if p.ends_with("/files") => {
            let body: Value = serde_json::from_str(&req.body).unwrap();
            let path = body["path"].as_str().unwrap().to_string();
            let bytes = BASE64
                .decode(body["contentBase64"].as_str().unwrap())
                .unwrap();
            ub_ref.lock().unwrap().push((path.clone(), bytes));
            ok_json(json!({"path": path}))
        }
        ("POST", p) if p.ends_with("/executions") => {
            let body: Value = serde_json::from_str(&req.body).unwrap();
            es_ref
                .lock()
                .unwrap()
                .push(body["shell"].as_str().unwrap().to_string());
            created_json(json!({"id": "exec-b", "state": "running"}))
        }
        ("GET", p) if p.contains("/executions/") && !p.ends_with("/events?cursor=0") => {
            ok_json(json!({"id": "exec-b", "state": "exited", "exitCode": 0}))
        }
        ("GET", p) if p.ends_with("/events?cursor=0") => (
            200,
            "text/event-stream".into(),
            "data: {\"payload\":\"ok\\n\",\"encoding\":\"utf8\"}\n\n".into(),
        ),
        ("GET", p) if p.ends_with("path=plan.json") => ok_json(json!({"contentBase64": plan_b64})),
        ("GET", p) if p.contains("tasks.json") => ok_json(json!({"contentBase64": file_b64})),
        ("DELETE", p) if p.starts_with("/api/v1/pods/") => ok_json(json!({})),
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    let store = TempDir::new("bundle-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-airgap".into()),
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "bundle-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store.path().to_path_buf(),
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
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5)),
    );
    let count = runner.run().await.expect("bundle mode run");
    assert_eq!(count, 2, "expected plan + hello checks");

    // Both checks uploaded `.repo.bundle` and never passed the clone URL into any pod shell.
    let bundles = uploaded_bundles.lock().unwrap();
    assert_eq!(bundles.len(), 2);
    assert_eq!(bundles[0].0, ".repo.bundle");
    assert_eq!(bundles[1].0, ".repo.bundle");
    assert!(!bundles[0].1.is_empty());

    let shells = exec_shells.lock().unwrap();
    assert!(shells.len() >= 2);
    for sh in shells.iter() {
        assert!(
            !sh.contains(&clone_url),
            "pod shell must never contain network clone URL: {sh}"
        );
        assert!(
            !sh.contains("git clone"),
            "bundle mode must not invoke git clone inside pod: {sh}"
        );
    }
    assert!(shells[0].contains("$WS/.repo.bundle"));
    assert!(shells[0].contains("refs/tasks/head"));

    // Prove the uploaded bundle bytes actually restore the exact commit SHA offline.
    let verify_dir = TempDir::new("bundle-verify");
    let bundle_file = verify_dir.path().join("staged.bundle");
    fs::write(&bundle_file, &bundles[0].1).unwrap();
    let dest_repo = verify_dir.path().join("repo");
    assert!(Command::new("git")
        .args(["init", "-q"])
        .arg(&dest_repo)
        .status()
        .unwrap()
        .success());
    assert!(Command::new("git")
        .arg("-C")
        .arg(&dest_repo)
        .args(["fetch", "-q", "--no-tags"])
        .arg(&bundle_file)
        .arg("refs/tasks/head")
        .status()
        .unwrap()
        .success());
    assert!(Command::new("git")
        .arg("-C")
        .arg(&dest_repo)
        .args(["checkout", "-q", "--detach", "FETCH_HEAD"])
        .status()
        .unwrap()
        .success());
    let restored_sha = String::from_utf8_lossy(
        &Command::new("git")
            .arg("-C")
            .arg(&dest_repo)
            .args(["rev-parse", "HEAD"])
            .output()
            .unwrap()
            .stdout,
    )
    .trim()
    .to_string();
    assert_eq!(restored_sha, sha);
    assert_eq!(
        fs::read_to_string(dest_repo.join("hello.txt")).unwrap(),
        "airgapped-ok\n"
    );
}

#[tokio::test]
async fn provision_pod_retries_without_context_on_400_unknown_fields() {
    let sha = "d".repeat(40);
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "hello": {
                "run": ["echo", "hi"],
                "hermetic": true
            }
        }
    })
    .to_string();

    let claimed_once = Arc::new(Mutex::new(false));
    let c_ref = Arc::clone(&claimed_once);
    let sha_c = sha.clone();
    let forge_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => ok_json(json!({"id": "runner-compat-1"})),
        ("POST", "/api/runners/claim") => {
            let mut flag = c_ref.lock().unwrap();
            if !*flag {
                *flag = true;
                ok_json(json!({
                    "check": { "id": "chk-compat", "name": "hello", "pipelineRunId": "run-c", "sha": sha_c },
                    "repository": "demo/compat",
                    "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/compat.git",
                    "sha": sha_c,
                    "tier": "pr",
                    "imageDigest": img,
                    "platform": "linux/amd64",
                    "uses": [],
                    "cores": 1,
                    "memoryGb": 1,
                    "timeoutSeconds": 120,
                    "leaseToken": "lease-compat"
                }))
            } else {
                ok_json(Value::Null)
            }
        }
        ("POST", "/api/checks/chk-compat/report") => ok_json(json!({"id": "chk-compat"})),
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    type PodAttempts = Arc<Mutex<Vec<(String, Value)>>>;
    let attempts: PodAttempts = Arc::new(Mutex::new(Vec::new()));
    let a_ref = Arc::clone(&attempts);
    let file_b64 = BASE64.encode(task_file_json.as_bytes());
    let pods_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/api/v1/capabilities") => {
            ok_json(json!({"profiles": [{"profileId": "older-v1"}]}))
        }
        ("POST", "/api/v1/pods") => {
            let idem = req
                .headers
                .get("idempotency-key")
                .cloned()
                .unwrap_or_default();
            let body: Value = serde_json::from_str(&req.body).unwrap();
            let has_context = body.get("context").is_some();
            a_ref.lock().unwrap().push((idem, body));
            if has_context {
                (
                    400,
                    "application/problem+json".into(),
                    json!({
                        "title": "Bad Request",
                        "status": 400,
                        "detail": "Request body does not match the declared input",
                        "code": "bad_request",
                        "details": {"location": "body", "reason": "unknown fields: context"},
                        "errors": {"context": [{"validator": "unknown", "message": "unknown field"}]}
                    })
                    .to_string(),
                )
            } else {
                created_json(json!({"podId": "pod-compat-1"}))
            }
        }
        ("GET", "/api/v1/pods/pod-compat-1") => ok_json(
            json!({"state": "running", "runtimeEpoch": 1, "readiness": {"commands_ready": true}}),
        ),
        ("POST", "/api/v1/pods/pod-compat-1/executions") => {
            created_json(json!({"id": "exec-c1", "state": "running"}))
        }
        ("GET", "/api/v1/pods/pod-compat-1/executions/exec-c1") => {
            ok_json(json!({"id": "exec-c1", "state": "exited", "exitCode": 0}))
        }
        ("GET", p) if p.ends_with("/events?cursor=0") => (
            200,
            "text/event-stream".into(),
            "data: {\"payload\":\"ok\\n\",\"encoding\":\"utf8\"}\n\n".into(),
        ),
        ("GET", p) if p.contains("tasks.json") => ok_json(json!({"contentBase64": file_b64})),
        ("DELETE", "/api/v1/pods/pod-compat-1") => ok_json(json!({"podId": "pod-compat-1"})),
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    let store = TempDir::new("compat-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-older".into()),
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "compat-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store.path().to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        workspace_dir: "/workspace".into(),
        image_map: BTreeMap::new(),
        cores: 1,
        memory_gb: 2,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        labels: vec![],
        poll_interval_ms: 10,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5)),
    );
    let count = runner
        .run()
        .await
        .expect("fallback without context succeeds");
    assert_eq!(count, 1);

    let tries = attempts.lock().unwrap();
    assert_eq!(tries.len(), 2);
    assert!(tries[0].0.starts_with("check-chk-compat-"));
    assert!(tries[0].1.get("context").is_some());
    assert_eq!(tries[1].0, format!("{}-nocontext", tries[0].0));
    assert!(
        !tries[1].1.as_object().unwrap().contains_key("context"),
        "retry payload must omit context key entirely: {}",
        tries[1].1
    );
    assert_eq!(tries[1].1["labels"]["repository"], "demo/compat");
    assert_eq!(tries[1].1["labels"]["task"], "hello");
}

#[tokio::test]
async fn concurrent_pool_executes_checks_in_parallel_tracks_free_resources_and_drains_once() {
    let sha = "e".repeat(40);
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "alpha": { "run": ["echo", "alpha"], "hermetic": true },
            "beta":  { "run": ["echo", "beta"],  "hermetic": true },
            "gamma": { "run": ["echo", "gamma"], "hermetic": true }
        }
    })
    .to_string();

    #[derive(Default)]
    struct ForgeState {
        queue: VecDeque<Value>,
        claim_requests: Vec<Value>,
        reported: Vec<String>,
        enqueued_gamma: bool,
    }
    let forge_state = Arc::new(Mutex::new(ForgeState::default()));
    {
        let mut st = forge_state.lock().unwrap();
        for (id, name) in [("chk-alpha", "alpha"), ("chk-beta", "beta")] {
            st.queue.push_back(json!({
                "check": { "id": id, "name": name, "pipelineRunId": "run-par", "sha": sha },
                "repository": "demo/parallel",
                "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/parallel.git",
                "sha": sha,
                "tier": "pr",
                "imageDigest": img,
                "platform": "linux/amd64",
                "uses": [],
                "cores": 2,
                "memoryGb": 3,
                "timeoutSeconds": 120,
                "leaseToken": format!("lease-{name}")
            }));
        }
    }

    let fs_ref = Arc::clone(&forge_state);
    let sha_c = sha.clone();
    let img_c = img.to_string();
    let forge_url = start_mock_server(move |req| {
        let mut st = fs_ref.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => ok_json(json!({"id": "runner-par-1"})),
            ("POST", "/api/runners/claim") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.claim_requests.push(body);
                if let Some(next) = st.queue.pop_front() {
                    ok_json(next)
                } else {
                    ok_json(Value::Null)
                }
            }
            ("POST", p) if p.ends_with("/report") => {
                st.reported.push(p.to_string());
                // Once both parallel checks finish, unlock downstream `gamma` to prove
                // `--once` drains newly unblocked checks before exiting.
                if st.reported.len() == 2 && !st.enqueued_gamma {
                    st.enqueued_gamma = true;
                    st.queue.push_back(json!({
                        "check": { "id": "chk-gamma", "name": "gamma", "pipelineRunId": "run-par", "sha": sha_c },
                        "repository": "demo/parallel",
                        "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/parallel.git",
                        "sha": sha_c,
                        "tier": "pr",
                        "imageDigest": img_c,
                        "platform": "linux/amd64",
                        "uses": [],
                        "cores": 1,
                        "memoryGb": 1,
                        "timeoutSeconds": 120,
                        "leaseToken": "lease-gamma"
                    }));
                }
                ok_json(json!({"id": "chk-done"}))
            }
            ("POST", p) if p.ends_with("/heartbeat") => ok_json(json!({"ok": true})),
            _ => (
                404,
                "application/json".into(),
                json!({"error": "not found"}).to_string(),
            ),
        }
    })
    .await;

    // Barrier: pod-1 and pod-2 executions stay in `running` state until BOTH
    // pods have simultaneously started an execution, proving genuine concurrency.
    #[derive(Default)]
    struct PodsState {
        next_pod: u32,
        next_exec: u32,
        active_pods: std::collections::BTreeSet<String>,
        saw_two_concurrent: bool,
        deleted_pods: Vec<String>,
    }
    let pods_state = Arc::new(Mutex::new(PodsState::default()));
    let ps_ref = Arc::clone(&pods_state);
    let file_b64 = BASE64.encode(task_file_json.as_bytes());
    let pods_url = start_mock_server(move |req| {
        let mut st = ps_ref.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                ok_json(json!({"profiles": [{"profileId": "par-v1"}]}))
            }
            ("POST", "/api/v1/pods") => {
                st.next_pod += 1;
                let id = format!("pod-p-{}", st.next_pod);
                st.active_pods.insert(id.clone());
                if st.active_pods.len() >= 2 {
                    st.saw_two_concurrent = true;
                }
                created_json(json!({"podId": id}))
            }
            ("GET", p)
                if p.starts_with("/api/v1/pods/")
                    && !p.contains("/executions")
                    && !p.contains("/files") =>
            {
                ok_json(
                    json!({"state": "running", "runtimeEpoch": 1, "readiness": {"commands_ready": true}}),
                )
            }
            ("POST", p) if p.ends_with("/executions") => {
                st.next_exec += 1;
                let id = format!("exec-p-{}", st.next_exec);
                created_json(json!({"id": id, "state": "running"}))
            }
            ("GET", p) if p.contains("/executions/") && !p.ends_with("/events?cursor=0") => {
                let id = p.rsplit('/').next().unwrap_or("exec-p-1");
                if st.saw_two_concurrent {
                    ok_json(json!({"id": id, "state": "exited", "exitCode": 0}))
                } else {
                    ok_json(json!({"id": id, "state": "running"}))
                }
            }
            ("GET", p) if p.ends_with("/events?cursor=0") => (
                200,
                "text/event-stream".into(),
                "data: {\"payload\":\"ok\\n\",\"encoding\":\"utf8\"}\n\n".into(),
            ),
            ("GET", p) if p.contains("tasks.json") => ok_json(json!({"contentBase64": file_b64})),
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                let pod_id = p.trim_start_matches("/api/v1/pods/").to_string();
                st.active_pods.remove(&pod_id);
                st.deleted_pods.push(pod_id.clone());
                ok_json(json!({"podId": pod_id}))
            }
            _ => (
                404,
                "application/json".into(),
                json!({"error": "not found"}).to_string(),
            ),
        }
    })
    .await;

    let store = TempDir::new("parallel-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-par".into()),
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "par-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store.path().to_path_buf(),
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
        max_concurrency: 2,
        labels: vec![],
        poll_interval_ms: 5,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5)),
    );
    let count = tokio::time::timeout(Duration::from_secs(15), runner.run())
        .await
        .expect("concurrent pool did not deadlock")
        .expect("concurrent run succeeded");
    assert_eq!(count, 3, "expected alpha + beta + downstream gamma");

    let p_st = pods_state.lock().unwrap();
    assert!(
        p_st.saw_two_concurrent,
        "expected two pods to execute concurrently"
    );
    assert_eq!(p_st.deleted_pods.len(), 3);

    let f_st = forge_state.lock().unwrap();
    assert_eq!(f_st.reported.len(), 3);
    // First claim advertised full capacity (4 cores, 8 GB); second claim
    // advertised remaining free capacity (2 cores, 5 GB) while alpha was in flight.
    assert_eq!(f_st.claim_requests[0]["freeCores"], 4);
    assert_eq!(f_st.claim_requests[0]["freeMemoryGb"], 8);
    assert_eq!(f_st.claim_requests[1]["freeCores"], 2);
    assert_eq!(f_st.claim_requests[1]["freeMemoryGb"], 5);
}

#[tokio::test]
async fn image_map_and_workspace_dir_select_per_digest_template_and_cwd() {
    let sha = "f".repeat(40);
    let img_a = "sha256:1111111111111111111111111111111111111111111111111111111111111111";
    let img_b = "sha256:2222222222222222222222222222222222222222222222222222222222222222";
    let task_file_json = json!({
        "version": 2,
        "image": img_a,
        "platform": "linux/amd64",
        "tasks": {
            "t1": { "run": ["true"], "hermetic": true },
            "t2": { "run": ["true"], "hermetic": true },
            "t3": { "run": ["true"], "hermetic": true }
        }
    })
    .to_string();

    let queue = Arc::new(Mutex::new(VecDeque::from([
        json!({
            "check": { "id": "chk-1", "name": "t1", "pipelineRunId": "run-img", "sha": sha },
            "repository": "demo/img",
            "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/img.git",
            "sha": sha,
            "imageDigest": img_a,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "l1"
        }),
        json!({
            "check": { "id": "chk-2", "name": "t2", "pipelineRunId": "run-img", "sha": sha },
            "repository": "demo/img",
            "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/img.git",
            "sha": sha,
            "imageDigest": img_a,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "l2"
        }),
        json!({
            "check": { "id": "chk-3", "name": "t3", "pipelineRunId": "run-img", "sha": sha },
            "repository": "demo/img",
            "gitCloneUrl": "http://127.0.0.1:9/v2/git/demo/img.git",
            "sha": sha,
            "imageDigest": img_b,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 1,
            "memoryGb": 1,
            "timeoutSeconds": 60,
            "leaseToken": "l3"
        }),
    ])));

    let q_ref = Arc::clone(&queue);
    let forge_url = start_mock_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => ok_json(json!({"id": "runner-img-1"})),
        ("POST", "/api/runners/claim") => {
            if let Some(next) = q_ref.lock().unwrap().pop_front() {
                ok_json(next)
            } else {
                ok_json(Value::Null)
            }
        }
        ("POST", p) if p.ends_with("/report") => ok_json(json!({"id": "chk"})),
        _ => (
            404,
            "application/json".into(),
            json!({"error": "not found"}).to_string(),
        ),
    })
    .await;

    #[derive(Default)]
    struct PodsState {
        next_tpl: u32,
        next_pod: u32,
        templates: Vec<Value>,
        pod_templates: Vec<String>,
        exec_cwds: Vec<String>,
    }
    let pods_state = Arc::new(Mutex::new(PodsState::default()));
    let ps_ref = Arc::clone(&pods_state);
    let file_b64 = BASE64.encode(task_file_json.as_bytes());
    let pods_url = start_mock_server(move |req| {
        let mut st = ps_ref.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                ok_json(json!({"profiles": [{"profileId": "img-v1"}]}))
            }
            ("POST", "/api/v1/templates") => {
                st.next_tpl += 1;
                let id = format!("tpl-{}", st.next_tpl);
                let body: Value = serde_json::from_str(&req.body).unwrap();
                let name = body["name"].as_str().unwrap_or_default().to_string();
                let digest = body["digest"].as_str().unwrap_or_default().to_string();
                st.templates.push(body);
                created_json(json!({"id": id, "name": name, "digest": digest}))
            }
            ("POST", "/api/v1/pods") => {
                st.next_pod += 1;
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.pod_templates
                    .push(body["templateId"].as_str().unwrap().to_string());
                created_json(json!({"podId": format!("pod-i-{}", st.next_pod)}))
            }
            ("GET", p)
                if p.starts_with("/api/v1/pods/")
                    && !p.contains("/executions")
                    && !p.contains("/files") =>
            {
                ok_json(
                    json!({"state": "running", "runtimeEpoch": 1, "readiness": {"commands_ready": true}}),
                )
            }
            ("POST", p) if p.ends_with("/executions") => {
                let body: Value = serde_json::from_str(&req.body).unwrap();
                st.exec_cwds
                    .push(body["cwd"].as_str().unwrap().to_string());
                created_json(json!({"id": "exec-i", "state": "running"}))
            }
            ("GET", p) if p.contains("/executions/") && !p.ends_with("/events?cursor=0") => {
                ok_json(json!({"id": "exec-i", "state": "exited", "exitCode": 0}))
            }
            ("GET", p) if p.ends_with("/events?cursor=0") => (
                200,
                "text/event-stream".into(),
                "data: {\"payload\":\"ok\\n\",\"encoding\":\"utf8\"}\n\n".into(),
            ),
            ("GET", p) if p.contains("tasks.json") => ok_json(json!({"contentBase64": file_b64})),
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => ok_json(json!({})),
            _ => (
                404,
                "application/json".into(),
                json!({"error": "not found"}).to_string(),
            ),
        }
    })
    .await;

    let store = TempDir::new("img-store");
    let mut image_map = BTreeMap::new();
    image_map.insert(img_a.to_string(), "registry.example/ci:a".to_string());
    image_map.insert(img_b.to_string(), "registry.example/ci:b".to_string());
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "img-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store.path().to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        workspace_dir: "/work/ci".into(),
        image_map,
        cores: 2,
        memory_gb: 4,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        labels: vec![],
        poll_interval_ms: 5,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5)),
    );
    let count = runner.run().await.expect("image map run");
    assert_eq!(count, 3);

    let p_st = pods_state.lock().unwrap();
    // 1 default template + 1 for img_a (cached across t1 & t2) + 1 for img_b = 3 total.
    assert_eq!(p_st.templates.len(), 3);
    assert_eq!(p_st.templates[0]["imageRef"], "local:shell");
    assert_eq!(p_st.templates[0]["defaultWorkdir"], "/work/ci");
    assert_eq!(p_st.templates[1]["imageRef"], "registry.example/ci:a");
    assert_eq!(p_st.templates[1]["defaultWorkdir"], "/work/ci");
    assert_eq!(p_st.templates[2]["imageRef"], "registry.example/ci:b");
    assert_eq!(p_st.templates[2]["defaultWorkdir"], "/work/ci");
    // t1 and t2 reused tpl-2; t3 used tpl-3.
    assert_eq!(p_st.pod_templates, vec!["tpl-2", "tpl-2", "tpl-3"]);
    assert!(!p_st.exec_cwds.is_empty());
    assert!(p_st.exec_cwds.iter().all(|c| c == "/work/ci"));
}

#[tokio::test]
async fn pod_create_403_policy_denied_reports_errored_and_keeps_runner_alive() {
    let img = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    let sha = "4444444444444444444444444444444444444444";
    let task_file = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "dind-job": {
                "run": ["docker", "info"],
                "hermetic": true,
                "services": [
                    { "name": "dind", "image": format!("docker@{img}"), "privileged": true }
                ]
            },
            "smoke": {
                "run": ["echo", "ok"],
                "hermetic": true
            }
        }
    });
    let task_file_b64 = BASE64.encode(serde_json::to_vec(&task_file).unwrap());

    #[derive(Default)]
    struct ForgeState {
        claims: VecDeque<Value>,
        claim_requests: Vec<Value>,
        reports: Vec<(String, Value)>,
    }
    let forge_state = Arc::new(Mutex::new(ForgeState::default()));
    {
        let mut st = forge_state.lock().unwrap();
        st.claims.push_back(json!({
            "check": { "id": "chk-denied", "name": "dind-job", "pipelineRunId": "run-policy", "sha": sha },
            "repository": "acme/demo",
            "gitCloneUrl": "https://example.invalid/repo.git",
            "sha": sha,
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "services": [
                { "name": "dind", "image": "docker:27-dind", "privileged": true }
            ],
            "cores": 2,
            "memoryGb": 4,
            "timeoutSeconds": 60,
            "leaseToken": "lease-denied"
        }));
        st.claims.push_back(json!({
            "check": { "id": "chk-ok", "name": "smoke", "pipelineRunId": "run-policy", "sha": sha },
            "repository": "acme/demo",
            "gitCloneUrl": "https://example.invalid/repo.git",
            "sha": sha,
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "cores": 2,
            "memoryGb": 4,
            "timeoutSeconds": 60,
            "leaseToken": "lease-ok"
        }));
    }

    let f_st = Arc::clone(&forge_state);
    let forge_url = start_mock_server(move |req| {
        let mut st = f_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => (
                201,
                "application/json".into(),
                json!({ "data": { "id": "runner-policy" }, "meta": { "requestId": "req-reg" } })
                    .to_string(),
            ),
            ("POST", "/api/runners/claim") => {
                let req_val: Value = serde_json::from_str(&req.body).unwrap_or(Value::Null);
                st.claim_requests.push(req_val);
                let next = st.claims.pop_front().unwrap_or(Value::Null);
                (
                    200,
                    "application/json".into(),
                    json!({ "data": next, "meta": { "requestId": "req-claim" } }).to_string(),
                )
            }
            ("POST", p) if p.ends_with("/report") => {
                let id = p
                    .trim_start_matches("/api/checks/")
                    .trim_end_matches("/report")
                    .to_string();
                let val: Value = serde_json::from_str(&req.body).unwrap_or(Value::Null);
                st.reports.push((id.clone(), val));
                (
                    200,
                    "application/json".into(),
                    json!({ "data": { "id": id }, "meta": { "requestId": "req-report" } })
                        .to_string(),
                )
            }
            ("POST", p) if p.ends_with("/log") => (
                200,
                "application/json".into(),
                json!({ "data": { "nextOffset": 0, "bytesStored": 0 }, "meta": { "requestId": "req-log" } })
                    .to_string(),
            ),
            ("POST", p) if p.ends_with("/heartbeat") => (
                200,
                "application/json".into(),
                json!({ "data": { "ok": true }, "meta": { "requestId": "req-hb" } }).to_string(),
            ),
            _ => (
                404,
                "application/json".into(),
                json!({ "error": "not found" }).to_string(),
            ),
        }
    })
    .await;

    #[derive(Default)]
    struct PodsState {
        next_exec: usize,
        deleted_pods: Vec<String>,
    }
    let pods_state = Arc::new(Mutex::new(PodsState::default()));
    let p_st = Arc::clone(&pods_state);
    let pods_url = start_mock_server(move |req| {
        let mut st = p_st.lock().unwrap();
        let (path_only, _) = req.path.split_once('?').unwrap_or((req.path.as_str(), ""));
        match (req.method.as_str(), path_only) {
            ("GET", "/api/v1/capabilities") => (
                200,
                "application/json".into(),
                json!({
                    "data": { "profiles": [{ "profileId": "sandbox-restricted" }] },
                    "meta": { "requestId": "req-caps" }
                })
                .to_string(),
            ),
            ("POST", "/api/v1/templates") => (
                201,
                "application/json".into(),
                json!({
                    "data": { "id": "tpl-1", "name": "n", "digest": "d", "imageRef": "local:shell" },
                    "meta": { "requestId": "req-tpl" }
                })
                .to_string(),
            ),
            ("POST", "/api/v1/pods") => {
                let req_val: Value = serde_json::from_str(&req.body).unwrap_or(Value::Null);
                let asks_privileged = req_val
                    .get("services")
                    .and_then(Value::as_array)
                    .is_some_and(|svcs| {
                        svcs.iter()
                            .any(|s| s.get("privileged").and_then(Value::as_bool) == Some(true))
                    });
                if asks_privileged {
                    return (
                        403,
                        "application/json".into(),
                        json!({
                            "title": "Forbidden",
                            "status": 403,
                            "code": "policy_denied",
                            "detail": "sidecar 'dind' requests privileged=true, which is disallowed by sandbox policy"
                        })
                        .to_string(),
                    );
                }
                (
                    202,
                    "application/json".into(),
                    json!({ "data": { "podId": "pod-ok-1" }, "meta": { "requestId": "req-pod" } })
                        .to_string(),
                )
            }
            ("GET", "/api/v1/pods/pod-ok-1") => (
                200,
                "application/json".into(),
                json!({
                    "data": { "id": "pod-ok-1", "state": "running", "runtimeEpoch": 1, "readiness": { "commandsReady": true } },
                    "meta": { "requestId": "req-get" }
                })
                .to_string(),
            ),
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                let id = p.trim_start_matches("/api/v1/pods/").to_string();
                st.deleted_pods.push(id.clone());
                (
                    200,
                    "application/json".into(),
                    json!({ "data": { "podId": id, "state": "terminated" }, "meta": { "requestId": "req-del" } })
                        .to_string(),
                )
            }
            ("GET", "/api/v1/pods/pod-ok-1/files") => (
                200,
                "application/json".into(),
                json!({
                    "data": { "path": "repo/ci/tasks.json", "contentBase64": task_file_b64 },
                    "meta": { "requestId": "req-file" }
                })
                .to_string(),
            ),
            ("POST", "/api/v1/pods/pod-ok-1/executions") => {
                st.next_exec += 1;
                let id = format!("exec-{}", st.next_exec);
                (
                    201,
                    "application/json".into(),
                    json!({ "data": { "id": id, "state": "running" }, "meta": { "requestId": "req-exec" } })
                        .to_string(),
                )
            }
            ("GET", p) if p.starts_with("/api/v1/pods/pod-ok-1/executions/") && !p.ends_with("/events") => {
                let id = p.rsplit('/').next().unwrap_or("exec-1");
                (
                    200,
                    "application/json".into(),
                    json!({
                        "data": { "id": id, "state": "exited", "exitCode": 0 },
                        "meta": { "requestId": "req-estat" }
                    })
                    .to_string(),
                )
            }
            ("GET", p) if p.ends_with("/events") => {
                (200, "text/event-stream".into(), String::new())
            }
            _ => (
                404,
                "application/json".into(),
                json!({ "error": "not found" }).to_string(),
            ),
        }
    })
    .await;

    let store = TempDir::new("policy-denied-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        pods_base_id: None,
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "policy-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: store.path().to_path_buf(),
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
        poll_interval_ms: 5,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let mut runner = Runner::with_clients(
        cfg,
        ForgeClient::new(&forge_url, None).unwrap(),
        PodsClient::new(&pods_url, None)
            .unwrap()
            .with_poll_interval(Duration::from_millis(5)),
    );
    let processed = runner
        .run()
        .await
        .expect("runner must stay alive and drain subsequent checks after pod 403 policy_denied");
    assert_eq!(processed, 2);

    let f_st = forge_state.lock().unwrap();
    assert_eq!(f_st.reports.len(), 2);

    let (denied_id, denied_report) = &f_st.reports[0];
    assert_eq!(denied_id, "chk-denied");
    assert_eq!(denied_report["result"], "errored");
    let summary = denied_report["summary"].as_str().unwrap_or("");
    assert!(
        summary.contains("runner error:")
            && summary.contains("403")
            && summary.contains("policy_denied")
            && summary.contains("privileged=true"),
        "expected policy_denied details in errored summary, got: {summary:?}"
    );
    assert_eq!(denied_report["evidence"]["fetchedSha"], sha);
    assert_eq!(denied_report["evidence"]["snapshot"], "unprovisioned");
    assert_eq!(denied_report["evidence"]["sandbox"], "sandbox-restricted");

    let (ok_id, ok_report) = &f_st.reports[1];
    assert_eq!(ok_id, "chk-ok");
    assert_eq!(ok_report["result"], "passed");

    // Verify the second claim saw full freed resources after the errored check finished.
    assert!(f_st.claim_requests.len() >= 2);
    assert_eq!(f_st.claim_requests[1]["freeCores"], 2);
    assert_eq!(f_st.claim_requests[1]["freeMemoryGb"], 4);

    let p_st = pods_state.lock().unwrap();
    assert_eq!(p_st.deleted_pods, vec!["pod-ok-1"]);
}
