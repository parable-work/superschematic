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
use superschematic_tasks_runner::{
    bundle_cache_key, sha256_file, BundleCacheStats, BundleRequest, ExecutorMode, ForgeClient,
    GitMode, PodsClient, RepoBundleCache, Runner, RunnerConfig,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicUsize = AtomicUsize::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-runner-bdedup-{prefix}-{}-{n}",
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
    headers: BTreeMap<String, String>,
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
                    .or_insert_with(|| json!({ "requestId": "req-bdedup" }));
            }
        }
        Self {
            status,
            content_type: String::from("application/json"),
            body: serde_json::to_vec(&val).unwrap(),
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
    let path = target.split('?').next().unwrap_or(&target).to_string();
    let mut content_length = 0usize;
    let mut headers = BTreeMap::new();
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            headers.insert(k.to_ascii_lowercase(), v.trim().to_string());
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

fn init_three_commit_repo(root: &Path) -> (PathBuf, String, String, String) {
    let work = root.join("src-repo");
    fs::create_dir_all(&work).unwrap();
    run_git(&work, &["init", "-q", "-b", "main"]);
    run_git(&work, &["config", "user.name", "Test"]);
    run_git(&work, &["config", "user.email", "test@example.com"]);

    fs::write(work.join("file.txt"), "commit-1\n").unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "c1"]);
    let c1 = run_git(&work, &["rev-parse", "HEAD"]);

    fs::write(work.join("file.txt"), "commit-2\n").unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "c2"]);
    let c2 = run_git(&work, &["rev-parse", "HEAD"]);

    fs::write(work.join("file.txt"), "commit-3\n").unwrap();
    run_git(&work, &["add", "."]);
    run_git(&work, &["commit", "-q", "-m", "c3"]);
    let c3 = run_git(&work, &["rev-parse", "HEAD"]);

    (work, c1, c2, c3)
}

#[tokio::test]
async fn concurrent_bundle_checks_coalesce_single_flight_and_reuse_cache() {
    exercise_transfers(Transfers::Concurrent).await;
}

#[tokio::test]
async fn a_missing_source_is_replaced_and_only_the_new_original_is_reused() {
    exercise_transfers(Transfers::Expired).await;
}

#[tokio::test]
async fn a_denied_copy_never_falls_back_to_a_put() {
    exercise_transfers(Transfers::Denied).await;
}

#[tokio::test]
async fn different_or_missing_run_ids_never_reuse_a_transfer() {
    exercise_transfers(Transfers::Unrelated).await;
}

#[tokio::test]
async fn reuse_with_a_wrong_digest_never_reaches_checkout() {
    exercise_transfers(Transfers::Mismatch).await;
}

#[tokio::test]
async fn a_failed_first_upload_releases_the_waiters_without_publishing() {
    exercise_transfers(Transfers::FirstFailed).await;
}

#[derive(Clone, Copy)]
enum Transfers {
    Concurrent,
    Expired,
    Denied,
    Unrelated,
    Mismatch,
    FirstFailed,
}

#[derive(Default)]
struct MockState {
    queue: VecDeque<Value>,
    reported: Vec<String>,
    next_pod: usize,
    ready: Vec<String>,
    transfers: BTreeMap<String, Value>,
    source: Option<String>,
    probes: usize,
    transfer_expected_shas: Vec<String>,
    uploaded_bundles: Vec<Vec<u8>>,
    checkout_shells: Vec<String>,
}

impl MockState {
    fn complete(&mut self, case: Transfers, req: &HttpRequest) -> HttpResponse {
        let id = req.path.rsplit('/').nth(1).unwrap();
        let key = &req.headers["idempotency-key"];
        if let Some(source) = req.headers.get("x-reuse-transfer") {
            assert_eq!(key, &format!("reuse-{id}"));
            assert_ne!(id, source);
            assert_eq!(
                Some(source),
                self.source.as_ref(),
                "copies must never become sources"
            );
            self.probes += 1;
            if matches!(case, Transfers::Expired) && self.probes == 1 {
                return HttpResponse::json(404, json!({"error":"missing"}));
            }
            if matches!(case, Transfers::Denied) {
                return HttpResponse::json(403, json!({"error":"denied"}));
            }
        } else {
            assert_eq!(key, &format!("complete-{id}"));
            if matches!(case, Transfers::FirstFailed) && self.uploaded_bundles.len() == 1 {
                return HttpResponse::json(409, json!({"error":"rejected"}));
            }
            self.source = Some(id.to_owned());
        }
        let mut transfer = self.transfers[id].clone();
        transfer["state"] = json!("committed");
        if matches!(case, Transfers::Mismatch) && self.probes > 0 {
            transfer["expectedSha256"] = json!("0".repeat(64));
        }
        HttpResponse::json(200, json!({"data":transfer}))
    }

    fn verify(&self, case: Transfers) {
        assert_eq!(self.reported.len(), 4);
        let (puts, probes, checkouts) = match case {
            Transfers::Concurrent => (1, 3, 4),
            Transfers::Expired => (2, 3, 4),
            Transfers::Denied | Transfers::Mismatch => (1, 3, 1),
            Transfers::FirstFailed => (2, 2, 3),
            Transfers::Unrelated => (4, 0, 4),
        };
        assert_eq!(self.transfers.len(), 4);
        assert_eq!(self.probes, probes);
        assert_eq!(self.uploaded_bundles.len(), puts);
        assert_eq!(self.checkout_shells.len(), checkouts);
        assert_eq!(self.transfer_expected_shas.len(), 4);
        for bundle in &self.uploaded_bundles[1..] {
            assert_eq!(
                bundle, &self.uploaded_bundles[0],
                "all uploads must contain identical cached bundle bytes"
            );
        }
        for sha in &self.transfer_expected_shas[1..] {
            assert_eq!(sha, &self.transfer_expected_shas[0]);
        }
    }
}

async fn exercise_transfers(case: Transfers) {
    let repo_root = TempDir::new("sf-repo");
    let (repo_dir, base_sha, head_sha, _c3) = init_three_commit_repo(repo_root.path());
    let clone_url = format!("file://{}", repo_dir.display());
    let img = "sha256:1111111111111111111111111111111111111111111111111111111111111111";

    let task_file_bytes = serde_json::to_vec(&json!({
        "version": 2,
        "tasks": {
            "t1": { "run": ["echo", "1"], "hermetic": true, "image": img, "platform": "linux/amd64" },
            "t2": { "run": ["echo", "2"], "hermetic": true, "image": img, "platform": "linux/amd64" },
            "t3": { "run": ["echo", "3"], "hermetic": true, "image": img, "platform": "linux/amd64" },
            "t4": { "run": ["echo", "4"], "hermetic": true, "image": img, "platform": "linux/amd64" }
        }
    }))
    .unwrap();
    let task_file_b64 = BASE64.encode(&task_file_bytes);

    let shared = Arc::new(Mutex::new(MockState::default()));
    {
        let mut st = shared.lock().unwrap();
        for i in 1..=4 {
            let run = match case {
                Transfers::Unrelated if i < 3 => Some(format!("run-{i}")),
                Transfers::Unrelated => None,
                _ => Some("run-sf".to_owned()),
            };
            st.queue.push_back(json!({
                "check": { "id": format!("chk-sf-{i}"), "name": format!("t{i}"), "pipelineRunId": run, "sha": head_sha },
                "repository": "acme/single-flight",
                "gitCloneUrl": clone_url,
                "sha": head_sha,
                "baseRef": "main",
                "baseSha": base_sha,
                "imageDigest": img,
                "platform": "linux/amd64",
                "uses": [],
                "cores": 1,
                "memoryGb": 1,
                "timeoutSeconds": 60,
                "leaseToken": format!("lease-sf-{i}")
            }));
        }
    }

    let forge_st = Arc::clone(&shared);
    let forge_url = start_server(move |req| {
        let mut st = forge_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/runners/register") => {
                HttpResponse::json(201, json!({ "data": { "id": "runner-sf" } }))
            }
            ("POST", "/api/runners/claim") => {
                let next = st.queue.pop_front().unwrap_or(Value::Null);
                HttpResponse::json(200, json!({ "data": next }))
            }
            ("POST", p) if p.ends_with("/heartbeat") => {
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", p) if p.ends_with("/report") => {
                st.reported.push(p.to_string());
                HttpResponse::json(200, json!({ "data": { "id": "ok" } }))
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let store_dir = TempDir::new("sf-store");
    let bundles = store_dir.path().join("git/bundles");
    let pods_st = Arc::clone(&shared);
    let pods_url = start_server(move |req| {
        let mut st = pods_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("GET", "/api/v1/capabilities") => {
                HttpResponse::json(200, json!({ "data": { "profiles": [] } }))
            }
            ("POST", "/api/v1/pods") => {
                st.next_pod += 1;
                let id = format!("pod-sf-{}", st.next_pod);
                HttpResponse::json(202, json!({ "data": { "podId": id } }))
            }
            ("GET", p) if p.starts_with("/api/v1/pods/") && !p[13..].contains('/') => {
                let id = &p[13..];
                // Only release readiness after a completed bundle exists.
                // Serial preparation would never pass this barrier.
                let ready = fs::read_dir(&bundles).is_ok_and(|mut entries| {
                    entries.any(|e| {
                        e.is_ok_and(|entry| !entry.file_name().to_string_lossy().starts_with('.'))
                    })
                });
                if ready {
                    st.ready.push(id.to_owned());
                }
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "id": id,
                            "state": "running",
                            "runtimeEpoch": 1,
                            "readiness": { "commands_ready": ready }
                        }
                    }),
                )
            }
            ("DELETE", p) if p.starts_with("/api/v1/pods/") => {
                HttpResponse::json(200, json!({ "data": { "podId": &p[13..] } }))
            }
            ("POST", p) if p.ends_with("/transfers") => {
                let parsed: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                if let Some(sha) = parsed["expectedSha256"].as_str() {
                    st.transfer_expected_shas.push(sha.to_string());
                }
                let tr_id = format!("1pvr27rYq8YYf63nR0wVH{}", st.transfers.len());
                let pod_id = p
                    .trim_start_matches("/api/v1/pods/")
                    .trim_end_matches("/transfers");
                assert!(
                    st.ready.iter().any(|id| id == pod_id),
                    "upload before ready"
                );
                let transfer = json!({
                    "id": tr_id,
                    "podId": pod_id,
                    "direction": parsed["direction"],
                    "workspacePath": parsed["workspacePath"],
                    "fileMode": parsed["fileMode"],
                    "sizeBytes": parsed["sizeBytes"],
                    "expectedSha256": parsed["expectedSha256"],
                    "state": "staged",
                    "contentPath": format!("/api/v1/pods/{pod_id}/transfers/{tr_id}/content")
                });
                st.transfers.insert(tr_id, transfer.clone());
                HttpResponse::json(201, json!({"data": transfer}))
            }
            ("PUT", p) if p.ends_with("/content") => {
                st.uploaded_bundles.push(req.body);
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", p) if p.ends_with("/complete") => st.complete(case, &req),
            ("GET", p) if p.ends_with("/files") => {
                HttpResponse::json(200, json!({ "data": { "contentBase64": task_file_b64 } }))
            }
            ("POST", p) if p.ends_with("/executions") => {
                let parsed: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                if let Some(shell) = parsed["shell"].as_str() {
                    if shell.contains(".repo.bundle") {
                        st.checkout_shells.push(shell.to_string());
                    }
                }
                HttpResponse::json(
                    201,
                    json!({ "data": { "id": "exec-ok", "state": "running" } }),
                )
            }
            ("GET", p) if p.ends_with("/events") => HttpResponse::json(200, json!({ "data": {} })),
            ("GET", p) if p.contains("/executions/") => HttpResponse::json(
                200,
                json!({
                    "data": {
                        "id": "exec-ok",
                        "state": "exited",
                        "exitCode": 0,
                        "attestation": { "jwt": "signed-sf" }
                    }
                }),
            ),
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: forge_url.clone(),
        forge_token: None,
        pods_url: pods_url.clone(),
        pods_token: None,
        pods_template_id: Some(String::from("tpl-sf")),
        pods_base_id: None,
        pods_image_ref: String::from("local:shell"),
        pods_trust_class: String::from("untrusted"),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: String::from("sf-runner"),
        trust_class: String::from("untrusted-ci"),
        platform: String::from("linux/amd64"),
        section: String::from("runner"),
        task_file: String::from("ci/tasks.json"),
        plan_bin: String::from("superschematic"),
        plan_image_digest: None,
        labels: vec![String::from("linux/amd64")],
        cores: 4,
        memory_gb: 8,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: if matches!(case, Transfers::Concurrent | Transfers::FirstFailed) {
            4
        } else {
            1
        },
        workspace_dir: String::from("/workspace"),
        image_map: BTreeMap::new(),
        output_store: store_dir.path().to_path_buf(),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        // Force streaming /transfers for every bundle upload.
        inline_file_limit_bytes: 0,
        git_mode: GitMode::Bundle,
        pod_ready_timeout_secs: 5,
        poll_interval_ms: 10,
        listen_addr: None,
        once: true,
    };

    let forge = ForgeClient::new(&forge_url, None).unwrap();
    let pods = PodsClient::new(&pods_url, None)
        .unwrap()
        .with_poll_interval(Duration::from_millis(5));
    let mut runner = Runner::with_clients(cfg, forge, pods);

    let processed = runner.run().await.expect("all four checks report");
    assert_eq!(processed, 4);
    assert_eq!(
        runner.bundle_cache_stats(),
        BundleCacheStats {
            builds: 1,
            hits: 3,
            disk_hits: 0,
        },
        "four checks for one commit must build the git bundle exactly once"
    );

    let st = shared.lock().unwrap();
    st.verify(case);

    // Verify no leftover temp bundle files exist in `<store>/git/bundles`.
    let bundles_dir = store_dir.path().join("git/bundles");
    let entries: Vec<String> = fs::read_dir(&bundles_dir)
        .unwrap()
        .flatten()
        .map(|e| e.file_name().to_string_lossy().into_owned())
        .collect();
    assert!(
        entries.iter().all(|name| !name.contains(".tmp.")),
        "unexpected leftover temp files: {entries:?}"
    );
    assert_eq!(entries.len(), 1, "expected exactly 1 cached bundle file");

    // Verify the cached bundle checks out HEAD and origin/main completely offline.
    let pod_ws = TempDir::new("sf-offline-ws");
    fs::write(pod_ws.path().join(".repo.bundle"), &st.uploaded_bundles[0]).unwrap();
    let status = Command::new("sh")
        .current_dir(pod_ws.path())
        .args(["-c", &st.checkout_shells[0]])
        .status()
        .expect("run checkout script offline");
    assert!(status.success(), "offline bundle checkout failed");
    let repo_out = pod_ws.path().join("repo");
    assert_eq!(run_git(&repo_out, &["rev-parse", "HEAD"]), head_sha);
    assert_eq!(run_git(&repo_out, &["rev-parse", "origin/main"]), base_sha);
}

#[tokio::test]
async fn a_pinned_base_saves_a_second_download_without_a_persistent_ref() {
    let root = TempDir::new("negotiation");
    let (repo, c1, c2, c3) = init_three_commit_repo(root.path());
    let git_dir = root.path().join("git");
    let mirror = git_dir.join("repo.git");
    fs::create_dir_all(&mirror).unwrap();
    run_git(&mirror, &["init", "-q", "--bare"]);
    // Keep small incoming packs, so duplicate objects cannot disappear during unpack.
    run_git(&mirror, &["config", "fetch.unpackLimit", "1"]);
    let cache = RepoBundleCache::new();
    let locks = tokio::sync::Mutex::new(BTreeMap::new());
    for (head, base) in [(&c2, &c1), (&c3, &c2)] {
        let req = BundleRequest {
            git_dir: git_dir.clone(),
            repo_slug: "repo".into(),
            clone_url: format!("file://{}", repo.display()),
            sha: head.clone(),
            base_ref: Some("main".into()),
            base_sha: Some(base.clone()),
            forge_token: None,
            shallow: false,
        };
        let bundle = cache.get_or_build(req, &locks).await.unwrap();
        let path = bundle.bundle_path.to_str().unwrap();
        run_git(&repo, &["bundle", "verify", path]);
        assert!(run_git(&mirror, &["for-each-ref"]).is_empty());
    }
    let expected = run_git(&repo, &["rev-list", "--objects", &c3])
        .lines()
        .count();
    let sizes = run_git(&mirror, &["count-objects", "-v"]);
    let stored: usize = sizes
        .lines()
        .filter_map(|line| {
            line.strip_prefix("in-pack: ")
                .or_else(|| line.strip_prefix("count: "))
        })
        .map(|v| v.parse::<usize>().unwrap())
        .sum();
    assert_eq!(stored, expected, "the second fetch resent base objects");
}

#[tokio::test]
async fn bundle_cache_distinguishes_keys_reuses_disk_across_restarts_and_prunes_lru() {
    let root = TempDir::new("lru-repo");
    let (repo_dir, c1, c2, c3) = init_three_commit_repo(root.path());
    let clone_url = format!("file://{}", repo_dir.display());
    let git_dir = root.path().join("git-cache");
    let repo_locks = tokio::sync::Mutex::new(BTreeMap::new());

    // Keys for distinct head_sha or base_sha must never collide.
    let k_c2_b1 = bundle_cache_key("acme_repo", &c2, Some("main"), Some(&c1));
    let k_c3_b1 = bundle_cache_key("acme_repo", &c3, Some("main"), Some(&c1));
    let k_c3_b2 = bundle_cache_key("acme_repo", &c3, Some("main"), Some(&c2));
    assert_ne!(k_c2_b1, k_c3_b1);
    assert_ne!(k_c3_b1, k_c3_b2);
    assert_ne!(k_c2_b1, k_c3_b2);

    let cache = RepoBundleCache::with_limits(2, Duration::from_secs(3600));
    let make_req = |sha: &str, base: &str| BundleRequest {
        git_dir: git_dir.clone(),
        repo_slug: String::from("acme_repo"),
        clone_url: clone_url.clone(),
        sha: sha.to_string(),
        base_ref: Some(String::from("main")),
        base_sha: Some(base.to_string()),
        forge_token: None,
        shallow: false,
    };

    // 1. Build (c2, base=c1) and hold its PreparedBundle lease pinned.
    let pinned_c2 = cache
        .get_or_build(make_req(&c2, &c1), &repo_locks)
        .await
        .expect("build c2/c1");
    assert_eq!(cache.stats().builds, 1);
    assert_eq!(cache.stats().hits, 0);

    // 2. Requesting the same key hits the in-memory cache without rebuilding.
    let hit_c2 = cache
        .get_or_build(make_req(&c2, &c1), &repo_locks)
        .await
        .expect("hit c2/c1");
    assert_eq!(hit_c2.bundle_path, pinned_c2.bundle_path);
    assert_eq!(hit_c2.sha256, pinned_c2.sha256);
    assert_eq!(hit_c2.size_bytes, pinned_c2.size_bytes);
    assert_eq!(cache.stats().builds, 1);
    assert_eq!(cache.stats().hits, 1);
    drop(hit_c2);

    // 3. Build (c3, base=c1) and drop its handle so it becomes idle/evictable.
    let b_c3_b1 = cache
        .get_or_build(make_req(&c3, &c1), &repo_locks)
        .await
        .expect("build c3/c1");
    assert_ne!(b_c3_b1.bundle_path, pinned_c2.bundle_path);
    let evicted_path = b_c3_b1.bundle_path.clone();
    drop(b_c3_b1);

    // 4. Build (c3, base=c2) while `pinned_c2` is still held -> cache must evict
    //    the idle `c3/c1` entry and keep the pinned `c2/c1` file intact on disk.
    let b_c3_b2 = cache
        .get_or_build(make_req(&c3, &c2), &repo_locks)
        .await
        .expect("build c3/c2");
    assert_ne!(b_c3_b2.bundle_path, pinned_c2.bundle_path);
    assert_eq!(cache.stats().builds, 3);
    assert!(
        pinned_c2.bundle_path.exists(),
        "pinned bundle must not be evicted while held"
    );
    assert!(
        !evicted_path.exists(),
        "idle LRU bundle should be evicted when exceeding max_entries=2"
    );
    let expected_sha = b_c3_b2.sha256.clone();
    let expected_size = b_c3_b2.size_bytes;
    drop(b_c3_b2);
    drop(pinned_c2);

    // 5. Simulate a runner restart with a fresh cache instance against the same
    //    local disk directory: immutable (c3, base=c2) must load from disk with
    //    zero git bundle rebuilds.
    let restarted = RepoBundleCache::with_limits(2, Duration::from_secs(3600));
    let from_disk = restarted
        .get_or_build(make_req(&c3, &c2), &repo_locks)
        .await
        .expect("disk hit after restart");
    assert_eq!(restarted.stats().builds, 0);
    assert_eq!(restarted.stats().disk_hits, 1);
    assert_eq!(from_disk.sha256, expected_sha);
    assert_eq!(from_disk.size_bytes, expected_size);
    assert_eq!(from_disk.base_branch.as_deref(), Some("main"));
}

#[tokio::test]
async fn upload_file_handles_completed_uploaded_and_staged_transfer_states() {
    #[derive(Default)]
    struct TransferState {
        put_calls: usize,
        complete_calls: usize,
        create_payloads: Vec<Value>,
    }
    let state = Arc::new(Mutex::new(TransferState::default()));
    let srv_st = Arc::clone(&state);

    let pods_url = start_server(move |req| {
        let mut st = srv_st.lock().unwrap();
        match (req.method.as_str(), req.path.as_str()) {
            ("POST", "/api/v1/pods/pod-dedup/transfers") => {
                let parsed: Value = serde_json::from_slice(&req.body).unwrap_or(Value::Null);
                let ws_path = parsed["workspacePath"].as_str().unwrap_or("");
                st.create_payloads.push(parsed.clone());
                let (tr_id, tr_state) = match ws_path {
                    "already-done.bundle" => ("tr-done", "completed"),
                    "already-uploaded.bundle" => ("tr-uploaded", "uploaded"),
                    "fresh-staged.bundle" => ("tr-staged", "staged"),
                    _ => ("tr-fresh", "pending"),
                };
                HttpResponse::json(
                    201,
                    json!({
                        "data": {
                            "id": tr_id,
                            "podId": "pod-dedup",
                            "direction": "upload",
                            "workspacePath": ws_path,
                            "state": tr_state,
                            "contentPath": format!("/api/v1/pods/pod-dedup/transfers/{tr_id}/content")
                        }
                    }),
                )
            }
            ("PUT", p) if p.ends_with("/content") => {
                st.put_calls += 1;
                HttpResponse::json(200, json!({ "data": { "ok": true } }))
            }
            ("POST", p) if p.ends_with("/complete") => {
                st.complete_calls += 1;
                HttpResponse::json(
                    200,
                    json!({
                        "data": {
                            "id": "tr-ok",
                            "podId": "pod-dedup",
                            "direction": "upload",
                            "workspacePath": "file.bundle",
                            "state": "completed"
                        }
                    }),
                )
            }
            _ => HttpResponse::json(404, json!({ "error": "not found" })),
        }
    })
    .await;

    let dir = TempDir::new("transfer-dedup");
    let bundle = dir.path().join("sample.bundle");
    fs::write(&bundle, vec![7u8; 1024]).unwrap();
    let (sha, size) = sha256_file(&bundle).await.unwrap();

    let pods = PodsClient::new(&pods_url, None).unwrap();

    // Case 1: transfer already `completed` -> skip both PUT /content and POST /complete.
    let got_done = pods
        .upload_file_from_path_with_digest(
            "pod-dedup",
            "already-done.bundle",
            &bundle,
            Some("0600"),
            128,
            Some((&sha, size)),
        )
        .await
        .expect("completed transfer skips upload");
    assert_eq!(got_done, sha);
    {
        let st = state.lock().unwrap();
        assert_eq!(st.put_calls, 0);
        assert_eq!(st.complete_calls, 0);
    }

    // Case 2: transfer already `uploaded` -> skip PUT /content, still call POST /complete.
    let got_uploaded = pods
        .upload_file_from_path_with_digest(
            "pod-dedup",
            "already-uploaded.bundle",
            &bundle,
            Some("0600"),
            128,
            Some((&sha, size)),
        )
        .await
        .expect("uploaded transfer skips PUT and completes");
    assert_eq!(got_uploaded, sha);
    {
        let st = state.lock().unwrap();
        assert_eq!(st.put_calls, 0);
        assert_eq!(st.complete_calls, 1);
    }

    // Case 3: initial `staged` transfer -> MUST call PUT /content AND POST /complete.
    let got_staged = pods
        .upload_file_from_path_with_digest(
            "pod-dedup",
            "fresh-staged.bundle",
            &bundle,
            Some("0600"),
            128,
            Some((&sha, size)),
        )
        .await
        .expect("staged transfer uploads content and completes");
    assert_eq!(got_staged, sha);
    {
        let st = state.lock().unwrap();
        assert_eq!(st.put_calls, 1);
        assert_eq!(st.complete_calls, 2);
    }

    // Case 4: fresh `pending` transfer with precomputed digest -> 1 PUT + 1 complete.
    let got_fresh = pods
        .upload_file_from_path_with_digest(
            "pod-dedup",
            "fresh.bundle",
            &bundle,
            Some("0600"),
            128,
            Some((&sha, size)),
        )
        .await
        .expect("pending transfer uploads once and completes");
    assert_eq!(got_fresh, sha);
    {
        let st = state.lock().unwrap();
        assert_eq!(st.put_calls, 2);
        assert_eq!(st.complete_calls, 3);
        assert_eq!(st.create_payloads.len(), 4);
        for payload in &st.create_payloads {
            assert_eq!(payload["expectedSha256"].as_str(), Some(sha.as_str()));
            assert_eq!(payload["sizeBytes"].as_u64(), Some(size));
        }
    }
}
