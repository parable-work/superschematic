use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use superschematic_tasks_runner::{
    build_pack_paths_script, build_task_run_script, canonical_paths_digest_from_archive,
    open_output_store, parse_args, parse_cache_mount_entry, sha256_file, CacheMountSpec,
    ExecutorMode, ForgeClient, GitMode, HttpObjectStore, LocalFileStore, OutputStore, ParsedArgs,
    PodsClient, Runner, RunnerConfig, DEFAULT_INLINE_FILE_LIMIT_BYTES,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-w2b-{prefix}-{}-{n}",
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
        if (200..300).contains(&status) {
            if let Some(obj) = value.as_object_mut() {
                if obj.contains_key("data") && !obj.contains_key("meta") {
                    obj.insert("meta".into(), json!({ "requestId": "req-test" }));
                }
            }
        }
        Self {
            status,
            content_type: "application/json".into(),
            body: serde_json::to_vec(&value).expect("serialize json"),
        }
    }

    fn bytes(status: u16, content_type: &str, body: Vec<u8>) -> Self {
        Self {
            status,
            content_type: content_type.into(),
            body,
        }
    }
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
                let reason = match resp.status {
                    200 => "OK",
                    201 => "Created",
                    204 => "No Content",
                    400 => "Bad Request",
                    404 => "Not Found",
                    409 => "Conflict",
                    _ => "Error",
                };
                let head = format!(
                    "HTTP/1.1 {} {reason}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    resp.status,
                    resp.content_type,
                    resp.body.len()
                );
                let _ = stream.write_all(head.as_bytes()).await;
                let _ = stream.write_all(&resp.body).await;
                let _ = stream.shutdown().await;
            });
        }
    });
    format!("http://{addr}")
}

async fn read_http_request(stream: &mut tokio::net::TcpStream) -> Option<HttpRequest> {
    let mut buf = Vec::new();
    let mut chunk = [0u8; 8192];
    let header_end = loop {
        let n = stream.read(&mut chunk).await.ok()?;
        if n == 0 {
            return None;
        }
        buf.extend_from_slice(&chunk[..n]);
        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            break pos;
        }
    };
    let head = String::from_utf8_lossy(&buf[..header_end]).into_owned();
    let mut lines = head.split("\r\n");
    let req_line = lines.next()?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next()?.to_string();
    let path = parts.next()?.to_string();
    let mut content_length: usize = 0;
    let mut chunked = false;
    let mut headers = BTreeMap::new();
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            let key = k.trim().to_ascii_lowercase();
            let val = v.trim();
            if key == "content-length" {
                content_length = val.parse().unwrap_or(0);
            } else if key == "transfer-encoding" && val.to_ascii_lowercase().contains("chunked") {
                chunked = true;
            }
            headers.insert(key, val.to_string());
        }
    }
    let body_start = header_end + 4;
    let mut raw_body = buf[body_start..].to_vec();
    if chunked {
        loop {
            if let Some(decoded) = try_decode_chunked(&raw_body) {
                raw_body = decoded;
                break;
            }
            let n = stream.read(&mut chunk).await.ok()?;
            if n == 0 {
                break;
            }
            raw_body.extend_from_slice(&chunk[..n]);
        }
    } else {
        while raw_body.len() < content_length {
            let n = stream.read(&mut chunk).await.ok()?;
            if n == 0 {
                break;
            }
            raw_body.extend_from_slice(&chunk[..n]);
        }
        raw_body.truncate(content_length);
    }
    Some(HttpRequest {
        method,
        path,
        headers,
        body: raw_body,
    })
}

fn try_decode_chunked(raw: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::new();
    let mut idx = 0;
    loop {
        let crlf = raw[idx..].windows(2).position(|w| w == b"\r\n")?;
        let size_str = std::str::from_utf8(&raw[idx..idx + crlf]).ok()?;
        let size_hex = size_str.split(';').next()?.trim();
        let size = usize::from_str_radix(size_hex, 16).ok()?;
        idx += crlf + 2;
        if size == 0 {
            if raw.len() >= idx + 2 {
                return Some(out);
            }
            return None;
        }
        if raw.len() < idx + size + 2 {
            return None;
        }
        out.extend_from_slice(&raw[idx..idx + size]);
        idx += size + 2;
    }
}

fn hex_sha256(bytes: &[u8]) -> String {
    let d = Sha256::digest(bytes);
    let mut s = String::with_capacity(64);
    for b in d {
        s.push_str(&format!("{b:02x}"));
    }
    s
}

fn init_sample_git_repo(dir: &Path) -> String {
    let run_git = |args: &[&str]| {
        let out = Command::new("git")
            .current_dir(dir)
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
    run_git(&["config", "user.email", "ci@example.com"]);
    run_git(&["config", "user.name", "CI Bot"]);
    fs::write(dir.join("README.md"), "wave 2b streaming test repo\n").expect("write readme");
    run_git(&["add", "."]);
    run_git(&["commit", "-q", "-m", "init"]);
    run_git(&["rev-parse", "HEAD"])
}

#[test]
fn parse_args_supports_wave_2b_flags_and_validation() {
    let ParsedArgs::Run(cfg) = parse_args([
        "--forge-url",
        "http://127.0.0.1:4000",
        "--pods-url",
        "http://127.0.0.1:5000",
        "--pods-base-id",
        "base-123",
        "--inline-file-limit-bytes",
        "4096",
        "--output-store-url",
        "http://127.0.0.1:9000/ci-cache",
        "--cache-mount",
        "cargo=/cache/cargo:/root/.cargo:ro",
        "--cache-mount",
        "target=/cache/target:/workspace/target:rw",
    ])
    .expect("parse wave 2b flags") else {
        panic!("expected Run");
    };
    assert_eq!(cfg.pods_base_id.as_deref(), Some("base-123"));
    assert_eq!(cfg.inline_file_limit_bytes, 4096);
    assert_eq!(
        cfg.output_store_url.as_deref(),
        Some("http://127.0.0.1:9000/ci-cache")
    );
    assert_eq!(
        cfg.cache_mounts,
        vec![
            CacheMountSpec {
                name: "cargo".into(),
                source: "/cache/cargo".into(),
                mount_path: "/root/.cargo".into(),
                read_only: true,
            },
            CacheMountSpec {
                name: "target".into(),
                source: "/cache/target".into(),
                mount_path: "/workspace/target".into(),
                read_only: false,
            },
        ]
    );

    assert!(parse_args([
        "--forge-url",
        "http://x",
        "--pods-url",
        "http://y",
        "--inline-file-limit-bytes",
        "0",
    ])
    .is_err());
    assert!(parse_cache_mount_entry("missing-equals").is_err());
    assert!(parse_cache_mount_entry("name=only-one-part").is_err());
}

#[tokio::test]
async fn streaming_transfers_used_above_inline_limit_and_fallback_on_404() {
    let git_repo = TempDir::new("stream-git");
    let sha = init_sample_git_repo(git_repo.path());
    let repo_url = format!("file://{}", git_repo.path().display());

    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "build": {
                "hermetic": true,
                "inputs": [{ "kind": "files", "spec": { "paths": ["README.md"] } }],
                "outputs": [
                    { "name": "bundle", "kind": "paths", "paths": ["dist"] },
                    { "name": "part", "kind": "paths", "paths": ["dist/out.bin"] }
                ],
                "run": ["sh", "-c", "echo build"]
            },
            "test": {
                "hermetic": true,
                "inputs": [{ "kind": "files", "spec": { "paths": ["README.md"] } }],
                "uses": [{ "task": "build", "output": "bundle" }],
                "run": ["sh", "-c", "echo test"]
            }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file_json).unwrap();
    // Large deterministic real .tar.gz archive (> 64 bytes inline limit) containing dist/out.bin.
    let archive_stage = TempDir::new("stream-archive");
    fs::create_dir_all(archive_stage.path().join("dist")).unwrap();
    fs::write(archive_stage.path().join("dist/out.bin"), vec![0x5Au8; 512]).unwrap();
    let archive_file = archive_stage.path().join("bundle.tar.gz");
    let tar_status = Command::new("tar")
        .current_dir(archive_stage.path())
        .args(["-czf"])
        .arg(&archive_file)
        .args(["--", "dist/out.bin"])
        .status()
        .expect("run tar");
    assert!(tar_status.success());
    let large_archive = fs::read(&archive_file).unwrap();
    assert!(large_archive.len() > 64);
    let large_archive_sha = hex_sha256(&large_archive);
    let expected_canonical_digest =
        superschematic_tasks::digest_paths(archive_stage.path(), &["dist/out.bin"]).unwrap();

    #[derive(Default)]
    struct StreamPodsState {
        pod_seq: usize,
        exec_seq: usize,
        pack_executions: usize,
        download_sizes: Vec<Option<u64>>,
        transfer_seq: usize,
        inline_put_paths: Vec<String>,
        transfer_uploads: Vec<(String, usize, String)>,
        transfer_downloads: Vec<(String, String)>,
        completed_transfers: Vec<(String, String)>,
        transfer_meta: BTreeMap<String, (String, String)>,
        transfer_blobs: BTreeMap<String, Vec<u8>>,
        deleted_pods: Vec<String>,
    }

    let pods_state = Arc::new(Mutex::new(StreamPodsState::default()));
    let ps = Arc::clone(&pods_state);
    let tf_bytes_clone = task_file_bytes.clone();
    let archive_clone = large_archive.clone();
    let archive_sha_clone = large_archive_sha.clone();

    let pods_url = start_server(move |req| {
        let mut st = ps.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "stream-sandbox-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                st.pod_seq += 1;
                let id = format!("pod-s-{}", st.pod_seq);
                HttpResponse::json(201, json!({ "data": { "podId": id } }))
            }
            ("GET", p) if p.starts_with("/api/v1/pods/") && !p[13..].contains('/') => {
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "state": "running",
                            "runtimeEpoch": 1,
                            "readiness": { "commands_ready": true }
                        }
                    }),
                )
            }
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                let id = p.trim_start_matches("/api/v1/pods/").to_string();
                st.deleted_pods.push(id);
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", p) if p.ends_with("/transfers") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let dir = body["direction"].as_str().unwrap().to_string();
                let wp = body["workspacePath"].as_str().unwrap().to_string();
                st.transfer_seq += 1;
                let tid = format!("tr-{}", st.transfer_seq);
                st.transfer_meta
                    .insert(tid.clone(), (dir.clone(), wp.clone()));
                if dir == "download" {
                    st.transfer_downloads.push((tid.clone(), wp.clone()));
                    st.download_sizes.push(body["sizeBytes"].as_u64());
                }
                let expected = if dir == "download" {
                    Value::String(archive_sha_clone.clone())
                } else {
                    body["expectedSha256"].clone()
                };
                HttpResponse::json(
                    201,
                    json!({
                        "data": {
                            "id": tid,
                            "direction": dir,
                            "workspacePath": wp,
                            "expectedSha256": expected,
                            "state": "pending"
                        }
                    }),
                )
            }
            ("PUT", p) if p.ends_with("/content") => {
                let parts: Vec<&str> = p.split('/').collect();
                let tid = parts[parts.len() - 2].to_string();
                let wp = st
                    .transfer_meta
                    .get(&tid)
                    .map(|(_, w)| w.clone())
                    .unwrap_or_default();
                let sha = hex_sha256(&req.body);
                st.transfer_uploads.push((wp, req.body.len(), sha.clone()));
                st.transfer_blobs.insert(tid.clone(), req.body.clone());
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "transferId": tid,
                            "sizeBytes": req.body.len(),
                            "sha256": sha
                        }
                    }),
                )
            }
            ("GET", p) if p.ends_with("/content") => {
                HttpResponse::bytes(200, "application/octet-stream", archive_clone.clone())
            }
            ("POST", p) if p.ends_with("/complete") => {
                let parts: Vec<&str> = p.split('/').collect();
                let tid = parts[parts.len() - 2].to_string();
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let actual = body["actualSha256"].as_str().unwrap().to_string();
                st.completed_transfers.push((tid.clone(), actual));
                HttpResponse::json(200, json!({ "data": { "id": tid, "state": "completed" } }))
            }
            ("PUT", p) if p.ends_with("/files") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let path = body["path"].as_str().unwrap().to_string();
                st.inline_put_paths.push(path);
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("GET", p) if p.contains("/files?") => HttpResponse::json(
                200,
                json!({ "data": { "contentBase64": BASE64.encode(&tf_bytes_clone) } }),
            ),
            ("POST", p) if p.ends_with("/executions") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                if body["shell"].as_str().is_some_and(|command| command.contains(".out-")) {
                    st.pack_executions += 1;
                }
                st.exec_seq += 1;
                let id = format!("exec-s-{}", st.exec_seq);
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                // Report archive size marker > 64 bytes so download triggers streaming /transfers.
                let sse = format!(
                    "data: {{\"payload\":\"__TASKS_RUNNER_ARCHIVE_BYTES__={}\\n\",\"encoding\":\"utf8\"}}\n\n",
                    archive_clone.len()
                );
                HttpResponse::bytes(200, "text/event-stream", sse.repeat(2).into_bytes())
            }
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "id": "exec-s",
                        "state": "exited",
                        "exitCode": 0,
                        "attestation": { "jwt": "signed.jwt.token" }
                    }
                }),
            ),
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await;

    #[derive(Default)]
    struct StreamForgeState {
        queue: VecDeque<Value>,
        reports: Vec<(String, Value)>,
    }

    let forge_state = Arc::new(Mutex::new(StreamForgeState::default()));
    forge_state.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-build", "name": "build", "pipelineRunId": "run-s", "sha": sha },
        "repository": "acme/stream",
        "gitCloneUrl": repo_url,
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-b"
    }));

    let fs_state = Arc::clone(&forge_state);
    let sha_clone = sha.clone();
    let repo_url_clone = repo_url.clone();
    let forge_url = start_server(move |req| {
        let mut st = fs_state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-stream" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.queue.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.starts_with("/api/checks/") && p.ends_with("/report") => {
                let id = p
                    .trim_start_matches("/api/checks/")
                    .trim_end_matches("/report")
                    .to_string();
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                if id == "chk-build" {
                    let out_val = body["outputs"][0]["value"].as_str().unwrap().to_string();
                    let out_dig = body["outputs"][0]["contentDigest"]
                        .as_str()
                        .unwrap()
                        .to_string();
                    st.queue.push_back(json!({
                        "check": { "id": "chk-test", "name": "test", "pipelineRunId": "run-s", "sha": sha_clone },
                        "repository": "acme/stream",
                        "gitCloneUrl": repo_url_clone,
                        "sha": sha_clone,
                        "imageDigest": img,
                        "platform": "linux/amd64",
                        "uses": [{
                            "task": "build",
                            "output": "bundle",
                            "value": out_val,
                            "contentDigest": out_dig
                        }],
                        "cores": 1,
                        "memoryGb": 1,
                        "timeoutSeconds": 60,
                        "leaseToken": "lease-t"
                    }));
                }
                st.reports.push((id, body));
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await;

    let store_dir = TempDir::new("stream-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-stream".into()),
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "stream-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store_dir.path().to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: 64,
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
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let processed = runner.run().await.expect("streaming runner flow");
    assert_eq!(processed, 2);

    {
        let pst = pods_state.lock().unwrap();
        // Neither the git bundles nor the restored blob used inline /files!
        assert!(
            pst.inline_put_paths.is_empty(),
            "expected zero inline PUT /files for payloads > 64B, got {:?}",
            pst.inline_put_paths
        );
        // 2 git bundle uploads + 1 restored blob upload = 3 streaming uploads!
        assert_eq!(pst.transfer_uploads.len(), 3);
        assert!(pst
            .transfer_uploads
            .iter()
            .any(|(p, _, _)| p == ".repo.bundle"));
        assert!(pst
            .transfer_uploads
            .iter()
            .any(|(p, sz, sha)| p == ".restore-0.tar.gz"
                && *sz == large_archive.len()
                && sha == &large_archive_sha));
        // One pod command packs both outputs. Each keeps its transfer and digest.
        assert_eq!(pst.pack_executions, 1);
        assert_eq!(pst.transfer_downloads.len(), 2);
        assert_eq!(pst.download_sizes, [Some(large_archive.len() as u64); 2]);
        assert_eq!(pst.transfer_downloads[0].1, ".out-bundle.tar.gz");
        assert_eq!(pst.transfer_downloads[1].1, ".out-part.tar.gz");
        assert_eq!(pst.completed_transfers.len(), 5);
        assert_eq!(pst.deleted_pods.len(), 2);
    }

    {
        let fst = forge_state.lock().unwrap();
        assert_eq!(fst.reports.len(), 2);
        assert_eq!(fst.reports[0].1["result"], "passed");
        assert_eq!(
            fst.reports[0].1["outputs"][0]["value"],
            format!("blob:{large_archive_sha}")
        );
        assert_eq!(
            fst.reports[0].1["outputs"][0]["contentDigest"],
            expected_canonical_digest
        );
        assert_eq!(fst.reports[0].1["outputs"][0]["name"], "bundle");
        assert_eq!(fst.reports[0].1["outputs"][1]["name"], "part");
        assert_eq!(
            fst.reports[0].1["outputs"][1]["contentDigest"],
            expected_canonical_digest
        );
        assert_eq!(fst.reports[1].1["result"], "passed");
    }

    // Verify 404 fallback on a server without /transfers falls back cleanly to /files.
    let fallback_files = Arc::new(Mutex::new(BTreeMap::<String, Vec<u8>>::new()));
    let ff = Arc::clone(&fallback_files);
    let fallback_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", p) if p.ends_with("/transfers") => {
            HttpResponse::json(404, json!({ "error": "transfers not implemented" }))
        }
        ("PUT", p) if p.ends_with("/files") => {
            let body: Value = serde_json::from_slice(&req.body).unwrap();
            let path = body["path"].as_str().unwrap().to_string();
            let bytes = BASE64
                .decode(body["contentBase64"].as_str().unwrap())
                .unwrap();
            ff.lock().unwrap().insert(path, bytes);
            HttpResponse::json(200, json!({ "data": { "ok": true } }))
        }
        ("GET", p) if p.contains("/files?") => {
            let stored = ff.lock().unwrap().get("large.bin").cloned().unwrap();
            HttpResponse::json(
                200,
                json!({ "data": { "contentBase64": BASE64.encode(stored) } }),
            )
        }
        _ => HttpResponse::json(404, json!({ "error": "not found" })),
    })
    .await;

    let fb_client = PodsClient::new(&fallback_url, None).unwrap();
    let tmp = TempDir::new("fb-files");
    let src = tmp.path().join("src.bin");
    let dst = tmp.path().join("dst.bin");
    fs::write(&src, &large_archive).unwrap();
    let up_sha = fb_client
        .upload_file_from_path("pod-fb", "large.bin", &src, Some("0644"), 64)
        .await
        .expect("upload fallback to /files");
    assert_eq!(up_sha, large_archive_sha);
    let (dl_sha, dl_len) = fb_client
        .download_file_to_path(
            "pod-fb",
            "large.bin",
            &dst,
            Some(large_archive.len() as u64),
            64,
        )
        .await
        .expect("download fallback to /files");
    assert_eq!(dl_sha, large_archive_sha);
    assert_eq!(dl_len, large_archive.len() as u64);
    assert_eq!(fs::read(&dst).unwrap(), large_archive);
}

#[tokio::test]
async fn warm_base_passes_base_id_cache_mounts_services_and_preserves_repo() {
    let git_repo = TempDir::new("warm-git");
    let sha = init_sample_git_repo(git_repo.path());
    let repo_url = format!("file://{}", git_repo.path().display());

    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_json = json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "integration": {
                "hermetic": true,
                "inputs": [{ "kind": "files", "spec": { "paths": ["README.md"] } }],
                "run": ["sh", "-c", "echo ok"],
                "sections": {
                    "runner": {
                        "cores": 2,
                        "memoryGb": 4,
                        "services": [
                            {
                                "name": "postgres",
                                "image": "postgres:16-alpine",
                                "env": { "POSTGRES_PASSWORD": "test" },
                                "ports": [5432],
                                "tmpfsMount": "/var/lib/postgresql/data"
                            }
                        ]
                    }
                }
            }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file_json).unwrap();
    let plan_json = json!({
        "version": 2,
        "commit": sha,
        "keyVersion": "3:sha1",
        "order": ["integration"],
        "tasks": {
            "integration": {
                "workHash": "a".repeat(64),
                "key": "b".repeat(64),
                "image": img,
                "platform": "linux/amd64",
                "inputs": [{ "kind": "files", "digest": "c".repeat(64), "files": 1 }]
            }
        }
    });
    let plan_bytes = serde_json::to_vec(&plan_json).unwrap();

    #[derive(Default)]
    struct WarmPodsState {
        pod_creates: Vec<Value>,
        exec_shells: Vec<String>,
        reject_first_pod_create: bool,
    }
    let pods_state = Arc::new(Mutex::new(WarmPodsState {
        reject_first_pod_create: true,
        ..Default::default()
    }));
    let ps = Arc::clone(&pods_state);
    let tf_bytes = task_file_bytes.clone();
    let pl_bytes = plan_bytes.clone();

    let pods_url = start_server(move |req| {
        let mut st = ps.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "warm-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                st.pod_creates.push(body);
                if st.reject_first_pod_create {
                    // Simulate an older pods-api that rejects workdir + cacheMounts on the first call,
                    // then accept the retry (and accept full fields on the second check).
                    st.reject_first_pod_create = false;
                    return HttpResponse::json(
                        400,
                        json!({
                            "title": "Bad Request",
                            "status": 400,
                            "detail": "Request body does not match the declared input",
                            "code": "bad_request",
                            "details": { "location": "body", "reason": "unknown fields: workdir, cacheMounts" }
                        }),
                    );
                }
                HttpResponse::json(
                    201,
                    json!({ "data": { "podId": format!("pod-w-{}", st.pod_creates.len()) } }),
                )
            }
            ("GET", p) if p.starts_with("/api/v1/pods/") && !p[13..].contains('/') => {
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "state": "running",
                            "runtimeEpoch": 1,
                            "readiness": { "commands_ready": true }
                        }
                    }),
                )
            }
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("PUT", p) if p.ends_with("/files") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("GET", p) if p.contains("/files?") => {
                let bytes = if p.contains("plan.json") {
                    &pl_bytes
                } else {
                    &tf_bytes
                };
                HttpResponse::json(200, json!({ "data": { "contentBase64": BASE64.encode(bytes) } }))
            }
            ("POST", p) if p.ends_with("/executions") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                if let Some(sh) = body["shell"].as_str() {
                    st.exec_shells.push(sh.to_string());
                }
                HttpResponse::json(201, json!({ "data": { "id": "exec-w", "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                HttpResponse::bytes(200, "text/event-stream", b"data: ok\n\n".to_vec())
            }
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({ "data": { "id": "exec-w", "state": "exited", "exitCode": 0 } }),
            ),
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await;

    let submitted_plan: Arc<Mutex<Option<Value>>> = Arc::new(Mutex::new(None));
    let queue = Arc::new(Mutex::new(VecDeque::from([json!({
        "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-w", "sha": sha },
        "repository": "acme/warm",
        "gitCloneUrl": repo_url,
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-plan"
    })])));
    let q_clone = Arc::clone(&queue);
    let sp_clone = Arc::clone(&submitted_plan);
    let sha_clone = sha.clone();
    let repo_url_clone = repo_url.clone();

    let forge_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => {
            HttpResponse::json(201, json!({ "data": { "id": "r-warm" } }))
        }
        ("POST", "/api/runners/claim") => {
            let next = q_clone.lock().unwrap().pop_front().unwrap_or(Value::Null);
            HttpResponse::json(200, json!({ "data": next }))
        }
        ("POST", "/api/checks/chk-plan/plan") => {
            let body: Value = serde_json::from_slice(&req.body).unwrap();
            let services = body["plan"]["tasks"][0]["services"].clone();
            *sp_clone.lock().unwrap() = Some(body);
            // Enqueue the integration task carrying the planned services!
            q_clone.lock().unwrap().push_back(json!({
                "check": { "id": "chk-int", "name": "integration", "pipelineRunId": "run-w", "sha": sha_clone },
                "repository": "acme/warm",
                "gitCloneUrl": repo_url_clone,
                "sha": sha_clone,
                "imageDigest": img,
                "platform": "linux/amd64",
                "uses": [],
                "services": services,
                "cores": 2,
                "memoryGb": 4,
                "timeoutSeconds": 60,
                "leaseToken": "lease-int"
            }));
            HttpResponse::json(200, json!({ "data": { "queuedCount": 1 } }))
        }
        ("POST", "/api/checks/chk-int/report") => {
            HttpResponse::json(200, json!({ "data": { "ok": true } }))
        }
        _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
    })
    .await;

    let store_dir = TempDir::new("warm-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-warm".into()),
        pods_base_id: Some("base-warm-42".into()),
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: vec![CacheMountSpec {
            name: "cargo".into(),
            source: "/cache/cargo".into(),
            mount_path: "/root/.cargo".into(),
            read_only: true,
        }],
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "warm-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store_dir.path().to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        workspace_dir: "/work".into(),
        image_map: BTreeMap::new(),
        cores: 4,
        memory_gb: 8,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 1,
        labels: vec![],
        poll_interval_ms: 5,
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let processed = runner.run().await.expect("warm runner flow");
    assert_eq!(processed, 2);

    // Submitted plan must forward declared services from tasks.json section metadata.
    let plan_req = submitted_plan
        .lock()
        .unwrap()
        .clone()
        .expect("plan submitted");
    assert_eq!(
        plan_req["plan"]["tasks"][0]["services"][0]["name"],
        "postgres"
    );
    assert_eq!(
        plan_req["plan"]["tasks"][0]["services"][0]["image"],
        "postgres:16-alpine"
    );
    assert_eq!(
        plan_req["plan"]["tasks"][0]["services"][0]["ports"],
        json!([5432])
    );

    let pst = pods_state.lock().unwrap();
    // 3 POST /api/v1/pods: plan attempt 1 (400 unknown workdir+cacheMounts),
    // plan retry (stripped workdir & cacheMounts, kept baseId!), integration check (full fields + services!).
    assert_eq!(pst.pod_creates.len(), 3);
    assert_eq!(pst.pod_creates[0]["baseId"], "base-warm-42");
    assert_eq!(pst.pod_creates[0]["workdir"], "/work");
    assert_eq!(pst.pod_creates[0]["cacheMounts"][0]["name"], "cargo");

    // Retry stripped ONLY the rejected unknown fields (workdir, cacheMounts) and kept baseId + context.
    assert_eq!(pst.pod_creates[1]["baseId"], "base-warm-42");
    assert!(pst.pod_creates[1].get("workdir").is_none());
    assert!(pst.pod_creates[1].get("cacheMounts").is_none());
    assert!(pst.pod_creates[1].get("context").is_some());

    // Integration check pod carried baseId + workdir + cacheMounts + services!
    assert_eq!(pst.pod_creates[2]["baseId"], "base-warm-42");
    assert_eq!(pst.pod_creates[2]["workdir"], "/work");
    assert_eq!(
        pst.pod_creates[2]["cacheMounts"][0]["mountPath"],
        "/root/.cargo"
    );
    assert_eq!(pst.pod_creates[2]["services"][0]["name"], "postgres");
    assert_eq!(
        pst.pod_creates[2]["services"][0]["tmpfsMount"],
        "/var/lib/postgresql/data"
    );

    // Warm base checkout script must NEVER wipe $WS/repo with `rm -rf`!
    assert!(!pst.exec_shells.is_empty());
    for shell in &pst.exec_shells {
        assert!(
            !shell.contains("rm -rf \"$WS/repo\""),
            "warm base script must preserve $WS/repo, got: {shell}"
        );
    }
    assert!(pst
        .exec_shells
        .iter()
        .any(|s| s.contains("if [ ! -d \"$WS/repo/.git\" ]")));
}

#[tokio::test]
async fn output_store_local_and_http_streaming_and_digest_verification() {
    let dir = TempDir::new("store-unit");
    let src = dir.path().join("payload.tar.gz");
    let payload = b"streaming-output-store-payload-0123456789abcdef".repeat(16);
    fs::write(&src, &payload).unwrap();
    let (digest, size) = sha256_file(&src).await.expect("sha256_file");
    assert_eq!(size, payload.len() as u64);
    assert_eq!(digest, hex_sha256(&payload));

    // LocalFileStore via file:// URL.
    let file_url = format!("file://{}", dir.path().join("local-root").display());
    let local_store = open_output_store(Some(&file_url), dir.path()).expect("open file:// store");
    local_store
        .put_blob_from_file(&digest, &src)
        .await
        .expect("local put_blob");
    let local_dst = dir.path().join("local-out.tar.gz");
    assert!(local_store
        .get_blob_to_file(&digest, &local_dst)
        .await
        .expect("local get_blob"));
    assert_eq!(fs::read(&local_dst).unwrap(), payload);
    assert!(!local_store
        .get_blob_to_file(&"0".repeat(64), &dir.path().join("missing.tar.gz"))
        .await
        .expect("missing returns false"));
    let plan_sha = "deadbeef00000000000000000000000000000000";
    local_store
        .put_plan(plan_sha, br#"{"version":2}"#)
        .await
        .expect("put_plan");
    assert_eq!(
        local_store.get_plan(plan_sha).await.expect("get_plan"),
        Some(br#"{"version":2}"#.to_vec())
    );

    // Direct LocalFileStore rejects mismatched digest on write.
    let raw_local = LocalFileStore::new(dir.path().join("local-root-2"));
    assert!(raw_local
        .put_blob_from_file(&"f".repeat(64), &src)
        .await
        .is_err());

    // HttpObjectStore round-trip + corrupted download digest verification.
    let objects: Arc<Mutex<BTreeMap<String, Vec<u8>>>> = Arc::new(Mutex::new(BTreeMap::new()));
    let corrupt_next = Arc::new(Mutex::new(false));
    let objs = Arc::clone(&objects);
    let cn = Arc::clone(&corrupt_next);
    let http_url = start_server(move |req| match req.method.as_str() {
        "PUT" => {
            objs.lock().unwrap().insert(req.path, req.body);
            HttpResponse::bytes(200, "text/plain", b"ok".to_vec())
        }
        "GET" => {
            let guard = objs.lock().unwrap();
            let Some(mut data) = guard.get(&req.path).cloned() else {
                return HttpResponse::bytes(404, "text/plain", b"not found".to_vec());
            };
            if *cn.lock().unwrap() {
                data[0] ^= 0xff;
            }
            HttpResponse::bytes(200, "application/octet-stream", data)
        }
        _ => HttpResponse::bytes(404, "text/plain", b"bad method".to_vec()),
    })
    .await;

    let http_store = open_output_store(Some(&http_url), dir.path()).expect("open http:// store");
    http_store
        .put_blob_from_file(&digest, &src)
        .await
        .expect("http put_blob");
    let http_dst = dir.path().join("http-out.tar.gz");
    assert!(http_store
        .get_blob_to_file(&digest, &http_dst)
        .await
        .expect("http get_blob"));
    assert_eq!(fs::read(&http_dst).unwrap(), payload);
    assert!(!http_store
        .get_blob_to_file(&"1".repeat(64), &dir.path().join("http-missing.tar.gz"))
        .await
        .expect("http missing returns false"));

    // Corrupted HTTP payload fails SHA-256 verification and cleans up dest file.
    *corrupt_next.lock().unwrap() = true;
    let corrupt_dst = dir.path().join("corrupt.tar.gz");
    assert!(http_store
        .get_blob_to_file(&digest, &corrupt_dst)
        .await
        .is_err());
    assert!(!corrupt_dst.exists());

    // Plan caching over HTTP.
    *corrupt_next.lock().unwrap() = false;
    let direct_http = HttpObjectStore::new(&http_url).unwrap();
    let http_plan_sha = "cafebabe00000000000000000000000000000000";
    direct_http
        .put_plan(http_plan_sha, br#"{"order":[]}"#)
        .await
        .expect("http put_plan");
    assert_eq!(
        direct_http
            .get_plan(http_plan_sha)
            .await
            .expect("http get_plan"),
        Some(br#"{"order":[]}"#.to_vec())
    );

    // URL scheme validation (gs:// accepted, unknown scheme rejected).
    assert!(open_output_store(Some("gs://my-bucket/ci-prefix"), dir.path()).is_ok());
    assert!(open_output_store(Some("gs://"), dir.path()).is_err());
    assert!(open_output_store(Some("ftp://example.com/bucket"), dir.path()).is_err());
}

#[tokio::test]
async fn plan_json_streams_via_content_path_and_upload_idempotency_includes_path() {
    let git_repo = TempDir::new("plan-stream-git");
    let sha = init_sample_git_repo(git_repo.path());
    let repo_url = format!("file://{}", git_repo.path().display());

    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let task_file_bytes = serde_json::to_vec(&json!({
        "version": 2,
        "image": img,
        "platform": "linux/amd64",
        "tasks": {
            "lint": {
                "hermetic": true,
                "inputs": [{ "kind": "files", "spec": { "paths": ["README.md"] } }],
                "run": ["sh", "-c", "echo lint"]
            }
        }
    }))
    .unwrap();
    let plan_bytes = serde_json::to_vec(&json!({
        "version": 2,
        "commit": sha,
        "keyVersion": "3:sha1",
        "order": ["lint"],
        "tasks": {
            "lint": {
                "workHash": "a".repeat(64),
                "key": "b".repeat(64),
                "image": img,
                "platform": "linux/amd64",
                "inputs": [{ "kind": "files", "digest": "c".repeat(64), "files": 1 }]
            }
        }
    }))
    .unwrap();
    let plan_sha = hex_sha256(&plan_bytes);

    #[derive(Default)]
    struct State {
        transfer_seq: usize,
        upload_idem_keys: Vec<(String, String)>,
        custom_content_gets: Vec<String>,
        custom_content_puts: Vec<String>,
        inline_plan_reads: usize,
    }
    let state = Arc::new(Mutex::new(State::default()));
    let st_ref = Arc::clone(&state);
    let tf_bytes = task_file_bytes.clone();
    let pl_bytes = plan_bytes.clone();
    let pl_sha = plan_sha.clone();

    let pods_url = start_server(move |req| {
        let mut st = st_ref.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "cp-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                HttpResponse::json(201, json!({ "data": { "podId": "pod-plan-stream" } }))
            }
            ("GET", "/api/v1/pods/pod-plan-stream") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "state": "running",
                        "runtimeEpoch": 1,
                        "readiness": { "commands_ready": true }
                    }
                }),
            ),
            ("DELETE", "/api/v1/pods/pod-plan-stream") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", p) if p.ends_with("/transfers") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let dir = body["direction"].as_str().unwrap().to_string();
                let wp = body["workspacePath"].as_str().unwrap().to_string();
                st.transfer_seq += 1;
                let tid = format!("tr-cp-{}", st.transfer_seq);
                if dir == "upload" {
                    let idem = req
                        .headers
                        .get("idempotency-key")
                        .cloned()
                        .unwrap_or_default();
                    st.upload_idem_keys.push((wp.clone(), idem));
                }
                let content_path = format!("/custom-transfers/{tid}/bytes");
                let expected = if dir == "download" {
                    Value::String(pl_sha.clone())
                } else {
                    body["expectedSha256"].clone()
                };
                HttpResponse::json(
                    201,
                    json!({
                        "data": {
                            "id": tid,
                            "direction": dir,
                            "workspacePath": wp,
                            "expectedSha256": expected,
                            "contentPath": content_path,
                            "stagingUri": "staging://ignored-when-content-path-present",
                            "state": "pending"
                        }
                    }),
                )
            }
            ("PUT", p) if p.starts_with("/custom-transfers/") && p.ends_with("/bytes") => {
                st.custom_content_puts.push(p.to_string());
                HttpResponse::bytes(200, "application/octet-stream", Vec::new())
            }
            ("GET", p) if p.starts_with("/custom-transfers/") && p.ends_with("/bytes") => {
                st.custom_content_gets.push(p.to_string());
                HttpResponse::bytes(200, "application/octet-stream", pl_bytes.clone())
            }
            ("POST", p) if p.ends_with("/complete") => HttpResponse::json(
                200,
                json!({ "data": { "id": "tr-cp", "state": "completed" } }),
            ),
            ("GET", p) if p.contains("/files?") => {
                if p.contains("plan.json") {
                    st.inline_plan_reads += 1;
                }
                HttpResponse::json(
                    200,
                    json!({ "data": { "contentBase64": BASE64.encode(&tf_bytes) } }),
                )
            }
            ("POST", p) if p.ends_with("/executions") => HttpResponse::json(
                201,
                json!({ "data": { "id": "exec-cp", "state": "running" } }),
            ),
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                HttpResponse::bytes(200, "text/event-stream", b"data: ok\n\n".to_vec())
            }
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({ "data": { "id": "exec-cp", "state": "exited", "exitCode": 0 } }),
            ),
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await;

    let queue = Arc::new(Mutex::new(VecDeque::from([json!({
        "check": { "id": "chk-plan-cp", "name": "plan", "pipelineRunId": "run-cp", "sha": sha },
        "repository": "acme/cp",
        "gitCloneUrl": repo_url,
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-cp"
    })])));
    let q_clone = Arc::clone(&queue);
    let forge_url = start_server(move |req| match (req.method.as_str(), req.path.as_str()) {
        ("POST", "/api/runners/register") => {
            HttpResponse::json(201, json!({ "data": { "id": "r-cp" } }))
        }
        ("POST", "/api/runners/claim") => {
            let next = q_clone.lock().unwrap().pop_front().unwrap_or(Value::Null);
            HttpResponse::json(200, json!({ "data": next }))
        }
        ("POST", "/api/checks/chk-plan-cp/plan") => {
            HttpResponse::json(200, json!({ "data": { "queuedCount": 1 } }))
        }
        _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
    })
    .await;

    let store_dir = TempDir::new("cp-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-cp".into()),
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "cp-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store_dir.path().to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        inline_file_limit_bytes: 64,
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
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods.clone());
    assert_eq!(
        runner.run().await.expect("plan streaming via contentPath"),
        1
    );

    // Also verify two uploads of identical bytes to different workspace paths
    // in the same pod generate distinct Idempotency-Key headers.
    let dup_file = store_dir.path().join("same-bytes.bin");
    fs::write(&dup_file, vec![0x42u8; 256]).unwrap();
    pods.upload_file_from_path("pod-plan-stream", "a.bin", &dup_file, None, 64)
        .await
        .expect("upload a.bin");
    pods.upload_file_from_path("pod-plan-stream", "b.bin", &dup_file, None, 64)
        .await
        .expect("upload b.bin");

    let st = state.lock().unwrap();
    // plan.json was downloaded via contentPath, never inline /files!
    assert_eq!(st.inline_plan_reads, 0);
    assert_eq!(st.custom_content_gets.len(), 1);
    assert!(st.custom_content_gets[0].starts_with("/custom-transfers/"));
    // Git bundle + a.bin + b.bin all uploaded via contentPath!
    assert_eq!(st.custom_content_puts.len(), 3);
    let key_a = st
        .upload_idem_keys
        .iter()
        .find(|(p, _)| p == "a.bin")
        .map(|(_, k)| k.as_str())
        .expect("a.bin idem key");
    let key_b = st
        .upload_idem_keys
        .iter()
        .find(|(p, _)| p == "b.bin")
        .map(|(_, k)| k.as_str())
        .expect("b.bin idem key");
    assert_ne!(
        key_a, key_b,
        "uploads of identical bytes to distinct workspace paths must have distinct idempotency keys"
    );
}

#[test]
fn pack_paths_skips_missing_literals_and_canonical_digest_ignores_mtime() {
    let ws1 = TempDir::new("pack-ws1");
    let repo1 = ws1.path().join("repo");
    fs::create_dir_all(repo1.join("dist/api/foo")).unwrap();
    let file1 = repo1.join("dist/api/foo/out.txt");
    fs::write(&file1, b"canonical-content-v1\n").unwrap();

    // Set an older mtime on run 1.
    let touch1 = Command::new("touch")
        .args(["-t", "202001010000"])
        .arg(&file1)
        .status()
        .expect("touch run 1");
    assert!(touch1.success());

    // Literal list containing one existing path and one missing path must succeed.
    let paths_literal = vec!["dist/api/foo".to_string(), "dist/orm/foo".to_string()];
    let script1 = build_pack_paths_script(".out-gen.tar.gz", &paths_literal);
    let out1 = Command::new("sh")
        .current_dir(ws1.path())
        .args(["-c", &script1])
        .output()
        .expect("run pack script 1");
    assert!(
        out1.status.success(),
        "pack script with missing optional literal path failed: stderr={}",
        String::from_utf8_lossy(&out1.stderr)
    );
    let archive1 = ws1.path().join(".out-gen.tar.gz");
    assert!(archive1.exists());

    // Glob + missing literal path list must also succeed.
    let paths_glob = vec![
        "dist/api/foo".to_string(),
        "dist/orm/foo".to_string(),
        "dist/types/*/foo".to_string(),
    ];
    let script_glob = build_pack_paths_script(".out-glob.tar.gz", &paths_glob);
    let out_glob = Command::new("sh")
        .current_dir(ws1.path())
        .args(["-c", &script_glob])
        .output()
        .expect("run glob pack script");
    assert!(
        out_glob.status.success(),
        "glob pack script failed: stderr={}",
        String::from_utf8_lossy(&out_glob.stderr)
    );

    // Zero matching paths must fail with a clear error.
    let script_missing = build_pack_paths_script(
        ".out-none.tar.gz",
        &["dist/missing-a".to_string(), "dist/missing-b".to_string()],
    );
    let out_missing = Command::new("sh")
        .current_dir(ws1.path())
        .args(["-c", &script_missing])
        .output()
        .expect("run zero-match pack script");
    assert!(!out_missing.status.success());

    // Run 2: identical content at a completely different mtime.
    let ws2 = TempDir::new("pack-ws2");
    let repo2 = ws2.path().join("repo");
    fs::create_dir_all(repo2.join("dist/api/foo")).unwrap();
    let file2 = repo2.join("dist/api/foo/out.txt");
    fs::write(&file2, b"canonical-content-v1\n").unwrap();
    let touch2 = Command::new("touch")
        .args(["-t", "202506011200"])
        .arg(&file2)
        .status()
        .expect("touch run 2");
    assert!(touch2.success());

    let out2 = Command::new("sh")
        .current_dir(ws2.path())
        .args(["-c", &script1])
        .output()
        .expect("run pack script 2");
    assert!(out2.status.success());
    let archive2 = ws2.path().join(".out-gen.tar.gz");

    // Raw .tar.gz archives differ due to mtimes, while canonical content digests match
    // both each other and superschematic_tasks::digest_paths!
    let raw_sha1 = hex_sha256(&fs::read(&archive1).unwrap());
    let raw_sha2 = hex_sha256(&fs::read(&archive2).unwrap());
    assert_ne!(
        raw_sha1, raw_sha2,
        "expected raw tar.gz bytes to differ across mtimes"
    );

    let tmp_root = TempDir::new("digest-tmp");
    let canonical1 =
        canonical_paths_digest_from_archive(&archive1, &paths_literal, tmp_root.path())
            .expect("canonical digest 1");
    let canonical2 =
        canonical_paths_digest_from_archive(&archive2, &paths_literal, tmp_root.path())
            .expect("canonical digest 2");
    let expected =
        superschematic_tasks::digest_paths(&repo1, &paths_literal).expect("direct digest_paths");
    assert_eq!(canonical1, canonical2);
    assert_eq!(canonical1, expected);
}

#[test]
fn task_run_script_exports_source_date_epoch_zero_and_allows_env_override() {
    let default_script = build_task_run_script(&["echo".into(), "ok".into()], &BTreeMap::new());
    assert!(default_script.contains("export SOURCE_DATE_EPOCH=0;"));

    let mut custom_env = BTreeMap::new();
    custom_env.insert("SOURCE_DATE_EPOCH".into(), "1700000000".into());
    let override_script = build_task_run_script(&["echo".into(), "ok".into()], &custom_env);
    let default_pos = override_script
        .find("export SOURCE_DATE_EPOCH=0;")
        .expect("default SOURCE_DATE_EPOCH");
    let override_pos = override_script
        .find("export SOURCE_DATE_EPOCH='1700000000';")
        .expect("override SOURCE_DATE_EPOCH");
    assert!(
        override_pos > default_pos,
        "task env SOURCE_DATE_EPOCH must override default SOURCE_DATE_EPOCH=0"
    );
}

#[derive(Default)]
struct LeaseEventsState {
    events: Vec<String>,
    pod_created_at: Option<Instant>,
    exec_seq: usize,
    queue: VecDeque<Value>,
}

async fn start_slow_ready_pods_server(
    state: Arc<Mutex<LeaseEventsState>>,
    ready_delay: Duration,
    task_file_bytes: Vec<u8>,
) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "remote-sandbox-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                st.pod_created_at = Some(Instant::now());
                st.events.push("pod:create".into());
                HttpResponse::json(201, json!({ "data": { "podId": "pod-slow-1" } }))
            }
            ("GET", "/api/v1/pods/pod-slow-1") => {
                let ready = st
                    .pod_created_at
                    .is_some_and(|created| created.elapsed() >= ready_delay);
                if ready {
                    HttpResponse::json(
                        200,
                        json!({
                            "data": {
                                "podId": "pod-slow-1",
                                "state": "running",
                                "runtimeEpoch": 1,
                                "readiness": { "commands_ready": true }
                            }
                        }),
                    )
                } else {
                    HttpResponse::json(
                        200,
                        json!({
                            "data": {
                                "podId": "pod-slow-1",
                                "state": "provisioning",
                                "readiness": { "commands_ready": false }
                            }
                        }),
                    )
                }
            }
            ("DELETE", "/api/v1/pods/pod-slow-1") => {
                st.events.push("pod:delete".into());
                HttpResponse::json(200, json!({ "data": { "terminated": true } }))
            }
            ("PUT", p) if p.ends_with("/files") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("GET", p) if p.contains("/files?") => HttpResponse::json(
                200,
                json!({ "data": { "contentBase64": BASE64.encode(&task_file_bytes) } }),
            ),
            ("POST", p) if p.ends_with("/executions") => {
                st.exec_seq += 1;
                let seq = st.exec_seq;
                st.events.push(format!("pod:exec:{seq}"));
                let id = format!("exec-slow-{seq}");
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                HttpResponse::bytes(200, "text/event-stream", Vec::new())
            }
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "id": "exec-slow",
                        "state": "exited",
                        "exitCode": 0,
                        "attestation": { "jwt": "signed.jwt.token" }
                    }
                }),
            ),
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

async fn start_lease_forge_server(state: Arc<Mutex<LeaseEventsState>>) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-lease" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.queue.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.starts_with("/api/checks/") && p.ends_with("/heartbeat") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                assert_eq!(body["leaseToken"], "lease-slow");
                st.events.push(format!("forge:heartbeat:{p}"));
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", p) if p.starts_with("/api/checks/") && p.ends_with("/report") => {
                st.events.push(format!("forge:report:{p}"));
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

#[tokio::test]
async fn check_lease_heartbeats_during_slow_pod_ready_and_stops_before_report() {
    let img = "sha256:4444444444444444444444444444444444444444444444444444444444444444";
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
    let task_file_bytes = serde_json::to_vec(&task_file).unwrap();
    let sha = "abcdef0123456789abcdef0123456789abcdef01";

    let shared = Arc::new(Mutex::new(LeaseEventsState::default()));
    shared.lock().unwrap().queue.push_back(json!({
        "check": { "id": "chk-slow-ready", "name": "lint", "pipelineRunId": "run-lease", "sha": sha },
        "repository": "acme/lease-test",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "imageDigest": img,
        "platform": "linux/amd64",
        "uses": [],
        "cores": 1,
        "memoryGb": 1,
        "timeoutSeconds": 60,
        "leaseToken": "lease-slow"
    }));

    let pods_url = start_slow_ready_pods_server(
        Arc::clone(&shared),
        Duration::from_millis(140),
        task_file_bytes,
    )
    .await;
    let forge_url = start_lease_forge_server(Arc::clone(&shared)).await;

    let store_dir = TempDir::new("lease-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-lease".into()),
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "lease-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store_dir.path().to_path_buf(),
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

    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(10));
    let mut runner =
        Runner::with_clients(cfg, forge, pods).with_lease_renew_interval(Duration::from_millis(25));
    let processed = runner.run().await.expect("runner completes check");
    assert_eq!(processed, 1);

    // Give any stray background task time to fire if cancellation failed.
    tokio::time::sleep(Duration::from_millis(80)).await;

    let events = shared.lock().unwrap().events.clone();
    let first_exec_idx = events
        .iter()
        .position(|e| e == "pod:exec:1")
        .expect("pod execution started");
    let report_idx = events
        .iter()
        .position(|e| e == "forge:report:/api/checks/chk-slow-ready/report")
        .expect("check reported");

    let heartbeats_before_exec = events[..first_exec_idx]
        .iter()
        .filter(|e| *e == "forge:heartbeat:/api/checks/chk-slow-ready/heartbeat")
        .count();
    assert!(
        heartbeats_before_exec >= 2,
        "expected >= 2 check lease heartbeats during slow pod readiness before first execution, got {heartbeats_before_exec} in events={events:?}"
    );

    let heartbeats_after_report = events[report_idx + 1..]
        .iter()
        .filter(|e| e.starts_with("forge:heartbeat:"))
        .count();
    assert_eq!(
        heartbeats_after_report, 0,
        "expected zero check lease heartbeats after report, got {heartbeats_after_report} in events={events:?}"
    );
}

#[derive(Default)]
struct PodResourcesTestState {
    create_bodies: Vec<(String, Value)>,
    reject_resources_once: bool,
    pod_seq: usize,
    exec_seq: usize,
    queue: VecDeque<Value>,
}

async fn start_resources_pods_server(
    state: Arc<Mutex<PodResourcesTestState>>,
    task_file_bytes: Vec<u8>,
) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => HttpResponse::json(
                200,
                json!({ "data": { "profiles": [{ "profileId": "remote-sandbox-v1" }] } }),
            ),
            ("POST", "/api/v1/pods") => {
                let body: Value = serde_json::from_slice(&req.body).unwrap();
                let idem = req
                    .headers
                    .get("idempotency-key")
                    .cloned()
                    .unwrap_or_default();
                st.create_bodies.push((idem, body.clone()));
                if st.reject_resources_once && body.get("resources").is_some() {
                    st.reject_resources_once = false;
                    return HttpResponse::json(
                        400,
                        json!({
                            "title": "Bad Request",
                            "status": 400,
                            "detail": "Request body does not match the declared input",
                            "code": "bad_request",
                            "details": {
                                "location": "body",
                                "reason": "unknown fields: resources"
                            }
                        }),
                    );
                }
                st.pod_seq += 1;
                let id = format!("pod-res-{}", st.pod_seq);
                HttpResponse::json(201, json!({ "data": { "podId": id } }))
            }
            ("GET", p)
                if p.starts_with("/api/v1/pods/pod-res-")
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
            ("DELETE", p) if p.starts_with("/api/v1/pods/pod-res-") => {
                HttpResponse::json(200, json!({ "data": { "terminated": true } }))
            }
            ("GET", p) if p.contains("/files?") => HttpResponse::json(
                200,
                json!({ "data": { "contentBase64": BASE64.encode(&task_file_bytes) } }),
            ),
            ("POST", p) if p.ends_with("/executions") => {
                st.exec_seq += 1;
                let id = format!("exec-res-{}", st.exec_seq);
                HttpResponse::json(201, json!({ "data": { "id": id, "state": "running" } }))
            }
            ("GET", p) if p.contains("/executions/") && p.contains("/events") => {
                HttpResponse::bytes(200, "text/event-stream", Vec::new())
            }
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "id": "exec-res",
                        "state": "exited",
                        "exitCode": 0,
                        "attestation": { "jwt": "signed.jwt.token" }
                    }
                }),
            ),
            _ => HttpResponse::json(404, json!({ "error": format!("unhandled {}", req.path) })),
        }
    })
    .await
}

async fn start_resources_forge_server(state: Arc<Mutex<PodResourcesTestState>>) -> String {
    start_server(move |req| {
        let mut st = state.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "r-res" } }))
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
async fn provision_pod_forwards_positive_claim_resources_and_falls_back_on_400() {
    let img = "sha256:5555555555555555555555555555555555555555555555555555555555555555";
    let task_file = json!({
        "version": 2,
        "tasks": {
            "build": { "run": ["echo", "build"], "hermetic": true, "image": img, "platform": "linux/amd64" }
        }
    });
    let task_file_bytes = serde_json::to_vec(&task_file).unwrap();
    let sha = "1234567890abcdef1234567890abcdef12345678";
    let claim = |id: &str, cores: Option<i64>, memory: Option<i64>| {
        let mut body = json!({
            "check": { "id": id, "name": "build", "pipelineRunId": "run-r", "sha": sha },
            "repository": "acme/res",
            "gitCloneUrl": "https://example.invalid/repo.git",
            "sha": sha,
            "imageDigest": img,
            "platform": "linux/amd64",
            "uses": [],
            "timeoutSeconds": 60,
            "leaseToken": format!("lease-{id}")
        });
        if let Some(cores) = cores {
            body["cores"] = json!(cores);
        }
        if let Some(memory) = memory {
            body["memoryGb"] = json!(memory);
        }
        body
    };

    let cases = [
        (
            "heavy",
            Some(4),
            Some(8),
            Some(json!({"vcpuMillis":4000,"memoryMib":8192})),
        ),
        (
            "light",
            Some(1),
            Some(1),
            Some(json!({"vcpuMillis":1000,"memoryMib":1024})),
        ),
        (
            "two-gib",
            Some(1),
            Some(2),
            Some(json!({"vcpuMillis":1000,"memoryMib":2048})),
        ),
        ("cpu-only", Some(1), None, Some(json!({"vcpuMillis":1000}))),
        (
            "memory-only",
            None,
            Some(2),
            Some(json!({"memoryMib":2048})),
        ),
        (
            "zero-memory",
            Some(1),
            Some(0),
            Some(json!({"vcpuMillis":1000})),
        ),
        (
            "negative-cpu",
            Some(-1),
            Some(1),
            Some(json!({"memoryMib":1024})),
        ),
        ("nonpositive", Some(0), Some(-1), None),
        ("absent", None, None, None),
    ];
    let shared = Arc::new(Mutex::new(PodResourcesTestState::default()));
    {
        let mut st = shared.lock().unwrap();
        for &(id, cores, memory, _) in &cases {
            st.queue.push_back(claim(id, cores, memory));
        }
    }

    let pods_url = start_resources_pods_server(Arc::clone(&shared), task_file_bytes).await;
    let forge_url = start_resources_forge_server(Arc::clone(&shared)).await;

    let store_dir = TempDir::new("res-store");
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some("tpl-res".into()),
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "res-runner".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "runner".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: Some(img.into()),
        output_store: store_dir.path().to_path_buf(),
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
        max_concurrency: 1,
        labels: vec![],
        poll_interval_ms: 5,
        git_mode: GitMode::Clone,
        pod_ready_timeout_secs: 30,
        once: true,
    };

    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);
    let processed = runner.run().await.expect("resource checks pass");
    assert_eq!(processed, cases.len());
    {
        let mut st = shared.lock().unwrap();
        assert_eq!(st.create_bodies.len(), cases.len());
        for ((id, _, _, expected), (key, body)) in cases.iter().zip(st.create_bodies.drain(..)) {
            assert!(key.starts_with(&format!("check-{id}-")));
            assert_eq!(body.get("resources"), expected.as_ref(), "claim {id}");
        }

        // Older backends can still decline the entire resources field.
        st.reject_resources_once = true;
        st.queue.push_back(claim("legacy", Some(4), Some(8)));
    }
    let processed_legacy = runner.run().await.expect("legacy fallback check passes");
    assert_eq!(processed_legacy, 1);

    let bodies = shared.lock().unwrap().create_bodies.clone();
    assert_eq!(bodies.len(), 2);
    assert!(bodies[0].0.starts_with("check-legacy-"));
    assert_eq!(bodies[0].1["resources"]["memoryMib"], 8192);
    assert_eq!(bodies[1].0, format!("{}-compat-1", bodies[0].0));
    assert!(bodies[1].1.get("resources").is_none());

    // The same check can return to the queue after a lost lease. This
    // acquisition must not resurrect the previous Pod or send the token.
    let mut reclaimed = claim("legacy", Some(4), Some(8));
    reclaimed["leaseToken"] = json!("renewed-test-token");
    shared.lock().unwrap().queue.push_back(reclaimed);
    assert_eq!(runner.run().await.unwrap(), 1);
    let state = shared.lock().unwrap();
    let next = &state.create_bodies[2].0;
    assert_ne!(next, &bodies[0].0);
    assert_ne!(next, &bodies[1].0);
    assert!(!next.contains("renewed-test-token"));
}
