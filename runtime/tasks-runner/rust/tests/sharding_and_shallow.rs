use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};

use axum::extract::State;
use axum::routing::{get, post};
use axum::{Json, Router};
use serde_json::{json, Value};
use superschematic_tasks::{decode_file, decode_plan};
use superschematic_tasks_runner::{
    build_shallow_checkout_script, forge, load_config, parse_args_with_env, parse_git_mode,
    translate_plan, BundleRequest, ExecutorMode, ForgeClient, GitMode, LocalFileStore, ParsedArgs,
    RepoBundleCache, Runner, RunnerConfig, ShardingSpec, DEFAULT_INLINE_FILE_LIMIT_BYTES,
};

struct TempDir(PathBuf);

impl TempDir {
    fn new(label: &str) -> Self {
        static SEQ: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);
        let seq = SEQ.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let path = std::env::temp_dir().join(format!(
            "ss-sharding-shallow-{label}-{}-{seq}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&path);
        fs::create_dir_all(&path).expect("create temp dir");
        Self(path)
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

fn run_git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .current_dir(dir)
        .args(args)
        .output()
        .expect("spawn git");
    assert!(
        out.status.success(),
        "git {:?} failed in {:?}: {}",
        args,
        dir,
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

fn init_three_commit_repo(root: &Path) -> (PathBuf, String, String, String) {
    let repo = root.join("src-repo");
    fs::create_dir_all(&repo).unwrap();
    run_git(&repo, &["init", "-q", "-b", "main"]);
    run_git(&repo, &["config", "user.email", "ci@example.com"]);
    run_git(&repo, &["config", "user.name", "CI"]);

    fs::write(repo.join("file.txt"), "v1\n").unwrap();
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-q", "-m", "c1"]);
    let c1 = run_git(&repo, &["rev-parse", "HEAD"]);

    fs::write(repo.join("file.txt"), "v2\n").unwrap();
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-q", "-m", "c2"]);
    let c2 = run_git(&repo, &["rev-parse", "HEAD"]);

    fs::write(repo.join("file.txt"), "v3\n").unwrap();
    fs::create_dir_all(repo.join("ci")).unwrap();
    fs::write(
        repo.join("ci/tasks.json"),
        serde_json::to_string_pretty(&json!({
            "version": 2,
            "tasks": {
                "e2e-suite": {
                    "hermetic": false,
                    "run": [
                        "sh",
                        "-c",
                        "printf 'SHARD=%s/%s TASK=%s/%s' \"$SHARD_INDEX\" \"$SHARD_TOTAL\" \"$TASK_SHARD_INDEX\" \"$TASK_SHARD_TOTAL\""
                    ],
                    "toolchain": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
                }
            }
        }))
        .unwrap(),
    )
    .unwrap();
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-q", "-m", "c3"]);
    let c3 = run_git(&repo, &["rev-parse", "HEAD"]);

    (repo, c1, c2, c3)
}

#[test]
fn parse_git_mode_accepts_shallow_via_helper_and_cli() {
    assert_eq!(parse_git_mode("shallow").unwrap(), GitMode::Shallow);
    assert_eq!(parse_git_mode("  SHALLOW ").unwrap(), GitMode::Shallow);

    let env_cfg = load_config().expect("load default env config");
    let parsed = parse_args_with_env(
        [
            "--forge-url",
            "http://127.0.0.1:9000",
            "--pods-url",
            "http://127.0.0.1:9001",
            "--git-mode",
            "shallow",
        ],
        &env_cfg,
    )
    .expect("parse --git-mode shallow");
    match parsed {
        ParsedArgs::Run(cfg) => assert_eq!(cfg.git_mode, GitMode::Shallow),
        ParsedArgs::Help(_) => panic!("expected Run"),
    }
}

#[tokio::test]
async fn shallow_git_tar_unpacks_exact_commit_with_depth_one_and_base_ref() {
    let tmp = TempDir::new("shallow-tar");
    let (repo, c1, _c2, c3) = init_three_commit_repo(tmp.path());
    let git_dir = tmp.path().join("git-cache");
    let cache = RepoBundleCache::new();
    let locks = tokio::sync::Mutex::new(BTreeMap::new());

    let shallow_bundle = cache
        .get_or_build(
            BundleRequest {
                git_dir: git_dir.clone(),
                repo_slug: "repo".into(),
                clone_url: format!("file://{}", repo.display()),
                sha: c3.clone(),
                base_ref: Some("main".into()),
                base_sha: Some(c1.clone()),
                forge_token: None,
                shallow: true,
            },
            &locks,
        )
        .await
        .expect("build shallow git tar");
    assert!(
        shallow_bundle
            .bundle_path
            .to_string_lossy()
            .ends_with(".shallow.tar"),
        "expected .shallow.tar path, got {:?}",
        shallow_bundle.bundle_path
    );
    assert_eq!(shallow_bundle.base_branch.as_deref(), Some("main"));

    // A full-history bundle request for the same (sha, base_sha) must not collide.
    let full_bundle = cache
        .get_or_build(
            BundleRequest {
                git_dir: git_dir.clone(),
                repo_slug: "repo".into(),
                clone_url: format!("file://{}", repo.display()),
                sha: c3.clone(),
                base_ref: Some("main".into()),
                base_sha: Some(c1.clone()),
                forge_token: None,
                shallow: false,
            },
            &locks,
        )
        .await
        .expect("build full bundle");
    assert_ne!(shallow_bundle.bundle_path, full_bundle.bundle_path);
    assert_eq!(cache.stats().builds, 2);

    // Stage the shallow tar into a fresh workspace and execute the generated checkout script.
    let ws = tmp.path().join("pod-ws");
    fs::create_dir_all(&ws).unwrap();
    fs::copy(&shallow_bundle.bundle_path, ws.join(".repo.bundle")).unwrap();

    let script = build_shallow_checkout_script(
        &shallow_bundle.head_ref,
        &c3,
        Some(("refs/tasks/base", "main")),
        false,
        2,
    );
    let out = Command::new("sh")
        .arg("-c")
        .arg(&script)
        .current_dir(&ws)
        .output()
        .expect("run shallow checkout script");
    assert!(
        out.status.success(),
        "shallow checkout failed: {}",
        String::from_utf8_lossy(&out.stderr)
    );

    let unpacked = ws.join("repo");
    assert_eq!(run_git(&unpacked, &["rev-parse", "HEAD"]), c3);
    assert_eq!(
        run_git(&unpacked, &["rev-parse", "refs/remotes/origin/main"]),
        c1
    );
    assert_eq!(run_git(&unpacked, &["rev-list", "--count", "HEAD"]), "1");
    assert_eq!(
        fs::read_to_string(unpacked.join("file.txt")).unwrap(),
        "v3\n"
    );
    assert!(!ws.join(".repo.bundle").exists());

    // The shallow mirror keeps `refs/ci-mirror/latest` so subsequent commits
    // negotiate shared history instead of re-fetching the full repository.
    let shallow_mirror = git_dir.join("repo.shallow.git");
    assert_eq!(
        run_git(&shallow_mirror, &["rev-parse", "refs/ci-mirror/latest"]),
        c3
    );

    // Push a 4th commit and verify incremental shallow fetch + single-pass tar.
    fs::write(repo.join("file.txt"), "v4\n").unwrap();
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-q", "-m", "c4"]);
    let c4 = run_git(&repo, &["rev-parse", "HEAD"]);

    let next_shallow = cache
        .get_or_build(
            BundleRequest {
                git_dir: git_dir.clone(),
                repo_slug: "repo".into(),
                clone_url: format!("file://{}", repo.display()),
                sha: c4.clone(),
                base_ref: Some("main".into()),
                base_sha: Some(c1.clone()),
                forge_token: None,
                shallow: true,
            },
            &locks,
        )
        .await
        .expect("build incremental shallow git tar");
    assert_eq!(
        run_git(&shallow_mirror, &["rev-parse", "refs/ci-mirror/latest"]),
        c4
    );

    let ws4 = tmp.path().join("pod-ws-4");
    fs::create_dir_all(&ws4).unwrap();
    fs::copy(&next_shallow.bundle_path, ws4.join(".repo.bundle")).unwrap();
    let script4 = build_shallow_checkout_script(
        &next_shallow.head_ref,
        &c4,
        Some(("refs/tasks/base", "main")),
        false,
        2,
    );
    let out4 = Command::new("sh")
        .arg("-c")
        .arg(&script4)
        .current_dir(&ws4)
        .output()
        .expect("run incremental shallow checkout script");
    assert!(
        out4.status.success(),
        "incremental shallow checkout failed: {}",
        String::from_utf8_lossy(&out4.stderr)
    );
    let unpacked4 = ws4.join("repo");
    assert_eq!(run_git(&unpacked4, &["rev-parse", "HEAD"]), c4);
    assert_eq!(
        run_git(&unpacked4, &["rev-parse", "refs/remotes/origin/main"]),
        c1
    );
    assert_eq!(
        fs::read_to_string(unpacked4.join("file.txt")).unwrap(),
        "v4\n"
    );
}

#[test]
fn translate_plan_extracts_sharding_spec_and_supports_null_override() {
    let file_json = json!({
        "version": 1,
        "sections": {
            "programmer": {
                "sharding": {
                    "minShards": 2,
                    "maxShards": 6,
                    "targetDurationSeconds": 240
                }
            }
        },
        "tasks": {
            "e2e-ponder": {
                "hermetic": false,
                "run": ["echo", "ponder"],
                "sections": {
                    "programmer": {
                        "cores": 4,
                        "memoryGb": 12,
                        "sharding": {
                            "minShards": 1,
                            "maxShards": 8,
                            "targetDurationSeconds": 300
                        }
                    }
                }
            },
            "unit-fast": {
                "hermetic": true,
                "image": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                "run": ["echo", "unit"],
                "sections": {
                    "programmer": {
                        "sharding": null
                    }
                }
            }
        }
    });
    let plan_json = json!({
        "version": 1,
        "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        "keyVersion": "3:sha1",
        "order": ["e2e-ponder", "unit-fast"],
        "tasks": {
            "e2e-ponder": { "workHash": "1111111111111111111111111111111111111111111111111111111111111111", "key": null },
            "unit-fast": {
                "workHash": "2222222222222222222222222222222222222222222222222222222222222222",
                "key": "3333333333333333333333333333333333333333333333333333333333333333"
            }
        }
    });

    let file = decode_file(file_json.to_string().as_bytes()).unwrap();
    let plan = decode_plan(plan_json.to_string().as_bytes()).unwrap();
    let cfg = RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: "http://127.0.0.1:9000".into(),
        forge_token: None,
        pods_url: "http://127.0.0.1:9001".into(),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: "runner-1".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "programmer".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: PathBuf::from("/tmp/ss-test"),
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
        labels: Vec::new(),
        poll_interval_ms: 50,
        git_mode: GitMode::Shallow,
        pod_ready_timeout_secs: 60,
        once: true,
    };
    let claim: forge::CheckClaim = serde_json::from_value(json!({
        "check": { "id": "chk-plan", "name": "plan" },
        "repository": "acme/demo",
        "gitCloneUrl": "file:///tmp/repo",
        "sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        "leaseToken": "tok"
    }))
    .unwrap();

    let submitted = translate_plan(&plan, &file, &cfg, &claim).expect("translate plan");
    assert_eq!(submitted.tasks.len(), 2);
    assert_eq!(
        submitted.tasks[0].sharding,
        Some(ShardingSpec {
            min_shards: 1,
            max_shards: 8,
            target_duration_seconds: 300,
        })
    );
    assert_eq!(submitted.tasks[1].sharding, None);
}

#[derive(Default)]
struct MockForgeState {
    claimed: bool,
    reports: Vec<Value>,
}

#[tokio::test]
async fn sharded_claim_resolves_parent_task_name_and_injects_shard_env() {
    let tmp = TempDir::new("sharded-claim");
    let (repo, _c1, _c2, c3) = init_three_commit_repo(tmp.path());
    let tc = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";

    let state = Arc::new(Mutex::new(MockForgeState::default()));
    let repo_url = format!("file://{}", repo.display());
    let sha = c3.clone();

    let app = Router::new()
        .route(
            "/api/runners/register",
            post(|| async {
                Json(json!({
                    "data": {
                        "id": "r-1",
                        "name": "host-1",
                        "trustClass": "untrusted-ci",
                        "labels": [],
                        "platforms": ["linux/amd64"],
                        "cores": 4,
                        "memoryGb": 8,
                        "status": "idle"
                    },
                    "meta": { "requestId": "req-1" }
                }))
            }),
        )
        .route(
            "/api/runners/claim",
            post({
                let repo_url = repo_url.clone();
                let sha = sha.clone();
                move |State(st): State<Arc<Mutex<MockForgeState>>>| {
                    let repo_url = repo_url.clone();
                    let sha = sha.clone();
                    async move {
                        let mut g = st.lock().unwrap();
                        if g.claimed {
                            return Json(json!({ "data": null, "meta": { "requestId": "req-1" } }));
                        }
                        g.claimed = true;
                        Json(json!({
                            "data": {
                                "check": {
                                    "id": "chk-shard-2",
                                    "name": "e2e-suite-shard-2-of-4",
                                    "pipelineRunId": "run-1"
                                },
                                "repository": "acme/demo",
                                "gitCloneUrl": repo_url,
                                "sha": sha,
                                "toolchain": tc,
                                "platform": "linux/amd64",
                                "taskName": "e2e-suite",
                                "shardIndex": 2,
                                "shardTotal": 4,
                                "cores": 2,
                                "memoryGb": 4,
                                "timeoutSeconds": 60,
                                "leaseToken": "lease-1"
                            },
                            "meta": { "requestId": "req-1" }
                        }))
                    }
                }
            }),
        )
        .route(
            "/api/checks/{id}/report",
            post(
                |State(st): State<Arc<Mutex<MockForgeState>>>, Json(body): Json<Value>| async move {
                    st.lock().unwrap().reports.push(body);
                    Json(json!({
                        "data": {
                            "id": "chk-shard-2",
                            "name": "e2e-suite-shard-2-of-4",
                            "status": "completed"
                        },
                        "meta": { "requestId": "req-1" }
                    }))
                },
            ),
        )
        .route(
            "/api/checks/{id}/heartbeat",
            post(|| async {
                Json(json!({ "data": { "ok": true }, "meta": { "requestId": "req-1" } }))
            }),
        )
        .route(
            "/api/runners/{id}/heartbeat",
            post(|| async {
                Json(json!({ "data": { "ok": true }, "meta": { "requestId": "req-1" } }))
            }),
        )
        .route(
            "/api/checks/{id}/log",
            post(|| async { axum::http::StatusCode::NOT_FOUND }),
        )
        .route("/healthz", get(|| async { "ok" }))
        .with_state(Arc::clone(&state));

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server = tokio::spawn(async move {
        axum::serve(listener, app).await.unwrap();
    });

    let cfg = RunnerConfig {
        executor: ExecutorMode::Host,
        forge_url: format!("http://{addr}"),
        forge_token: None,
        pods_url: String::new(),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: "local:shell".into(),
        pods_trust_class: "untrusted".into(),
        cache_mounts: Vec::new(),
        toolchain_digest: Some(tc.into()),
        host_workdir: Some(tmp.path().join("host-work")),
        host_env_allow: Vec::new(),
        name: "host-1".into(),
        trust_class: "untrusted-ci".into(),
        platform: "linux/amd64".into(),
        section: "programmer".into(),
        task_file: "ci/tasks.json".into(),
        plan_bin: "superschematic".into(),
        plan_image_digest: None,
        output_store: tmp.path().join("store"),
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
        labels: Vec::new(),
        poll_interval_ms: 20,
        git_mode: GitMode::Shallow,
        pod_ready_timeout_secs: 60,
        once: true,
    };
    let forge = ForgeClient::new(cfg.forge_url.clone(), None).unwrap();
    let store = Arc::new(LocalFileStore::new(&cfg.output_store));
    let mut runner = Runner::with_forge_and_store(cfg, forge, store);
    let processed = runner.run().await.expect("run sharded check");
    server.abort();

    assert_eq!(processed, 1);
    let reports = state.lock().unwrap().reports.clone();
    assert_eq!(reports.len(), 1);
    assert_eq!(reports[0]["result"].as_str(), Some("passed"));
    let summary = reports[0]["summary"].as_str().unwrap_or("");
    assert!(
        summary.contains("SHARD=2/4 TASK=2/4"),
        "expected shard env vars in command output, got: {summary}"
    );
}
