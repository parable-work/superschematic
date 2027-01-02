//! Native host executor for `superschematic-tasks-runner` (`--executor host`).
//!
//! Runs claimed checks directly on the host machine inside isolated,
//! per-check temporary workspaces without provisioning container pods.
//! Designed for native platforms (such as `darwin/arm64`) where tasks pin a
//! host `toolchain` digest rather than a container `image`.

use std::collections::{BTreeMap, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;
use superschematic_tasks::{digest_paths_with_matches, matched_paths, Output, TestReport};
use tokio::io::AsyncReadExt;
use tokio::sync::mpsc;
use tokio::task::JoinSet;
use tokio::time::MissedTickBehavior;

use crate::bundle_cache::{prepare_mirror, BundleRequest, PreparedMirror};
use crate::config::RunnerConfig;
use crate::error::Error;
use crate::forge::CheckClaim;
use crate::log_stream::{CheckLogStreamer, Utf8StreamDecoder, LIVE_LOG_FLUSH_THRESHOLD_BYTES};
use crate::runner::check::{Execution, Executor, PackedPaths};
use crate::runner::{
    run_host_git, run_host_git_vec, sanitize_component, tail_lines, RestoreBlobJob,
    WorkerContext as HostContext, BUNDLE_BASE_REF, BUNDLE_HEAD_REF, MAX_CAPTURED_LOG_BYTES,
    RESTORE_MAX_CONCURRENCY,
};
use crate::store::{sha256_file, OutputStore};
use crate::telemetry::apply_task_trace_env;
use crate::test_reports::{evaluate_test_reports_in_dir, TestReportEvaluation};

/// Sandbox attestation label reported by the native host executor.
pub const HOST_SANDBOX_LABEL: &str = "host";

/// Grace period between SIGTERM and SIGKILL when terminating a timed-out process group.
const PROCESS_KILL_GRACE: Duration = Duration::from_secs(2);

/// Bound the final pipe drain and live log flush even when a detached
/// writer inherited the pipe or the forge stops responding (#1502).
const LOG_DRAIN_GRACE: Duration = Duration::from_secs(2);
// Leave time to drain the last pipe bytes even when the live queue stalls.
const LIVE_LOG_SEND_TIMEOUT: Duration = Duration::from_secs(1);
const LOG_CHUNK_BYTES: usize = 8192;
const LIVE_LOG_QUEUE_CHUNKS: usize = MAX_CAPTURED_LOG_BYTES / LOG_CHUNK_BYTES;

/// Safe host environment variables inherited by native host task processes.
///
/// Runner secrets (such as `TASKS_RUNNER_*` tokens) and ambient workspace
/// overrides (such as `CARGO_TARGET_DIR`) are intentionally excluded.
pub const DEFAULT_HOST_ENV_ALLOWLIST: &[&str] = &[
    "PATH",
    "HOME",
    "USER",
    "LOGNAME",
    "SHELL",
    "TERM",
    "LANG",
    "LC_ALL",
    "LC_CTYPE",
    "DEVELOPER_DIR",
    "SDKROOT",
    "MACOSX_DEPLOYMENT_TARGET",
    "IPHONEOS_DEPLOYMENT_TARGET",
    "RUSTUP_HOME",
    "RUSTUP_TOOLCHAIN",
    "CARGO_HOME",
    "GOPATH",
    "GOMODCACHE",
    "GOCACHE",
    "GOROOT",
    "GOPROXY",
    "BUN_INSTALL",
    "UV_CACHE_DIR",
    "XDG_CACHE_HOME",
    "XDG_CONFIG_HOME",
    "CC",
    "CXX",
    "PKG_CONFIG_PATH",
    "SSL_CERT_FILE",
    "SSL_CERT_DIR",
    "NIX_SSL_CERT_FILE",
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "NO_PROXY",
    "http_proxy",
    "https_proxy",
    "no_proxy",
];

/// Isolated temporary workspace created for a single host check.
///
/// Automatically removed on drop if [`Self::cleanup`] was not already awaited.
struct HostWorkspace {
    root: PathBuf,
    repo: PathBuf,
    tmp: PathBuf,
    snapshot_id: String,
    cleaned: bool,
}

impl HostWorkspace {
    fn create(base_root: &Path, check_id: &str) -> Result<Self, Error> {
        static WORK_SEQ: AtomicUsize = AtomicUsize::new(0);
        let seq = WORK_SEQ.fetch_add(1, Ordering::Relaxed);
        let slug = sanitize_component(check_id);
        let snapshot_id = format!("host-{slug}-{}-{seq}", std::process::id());
        let root = base_root.join(&snapshot_id);
        if root.exists() {
            let _ = fs::remove_dir_all(&root);
        }
        let repo = root.join("repo");
        let task_outputs = root.join(".task-outputs");
        let task_uses = root.join(".task-uses");
        let tmp = root.join("tmp");
        fs::create_dir_all(&repo)?;
        fs::create_dir_all(&task_outputs)?;
        fs::create_dir_all(&task_uses)?;
        fs::create_dir_all(&tmp)?;
        Ok(Self {
            root,
            repo,
            tmp,
            snapshot_id,
            cleaned: false,
        })
    }

    async fn cleanup(&mut self) {
        if self.cleaned {
            return;
        }
        self.cleaned = true;
        if let Err(err) = tokio::fs::remove_dir_all(&self.root).await {
            if err.kind() != std::io::ErrorKind::NotFound {
                eprintln!(
                    "warning: failed to remove host workspace {}: {err}",
                    self.root.display()
                );
            }
        }
    }
}

impl Drop for HostWorkspace {
    fn drop(&mut self) {
        if !self.cleaned {
            let _ = fs::remove_dir_all(&self.root);
        }
    }
}

/// Validates that a claimed check is eligible for execution on this native host runner.
///
/// Fails closed if the check requires a container image, container sidecar
/// services, proxy credential bindings, a different platform, or a pinned
/// toolchain digest that does not match `--toolchain-digest`.
pub fn validate_claim_for_host(config: &RunnerConfig, claim: &CheckClaim) -> Result<(), Error> {
    if let Some(plat) = claim.platform.as_deref().map(str::trim) {
        if !plat.is_empty() && plat != config.platform {
            return Err(Error::Execution(format!(
                "host executor platform {:?} does not match claimed platform {plat:?}",
                config.platform
            )));
        }
    }
    if let Some(img) = claim.image_digest.as_deref().map(str::trim) {
        if !img.is_empty() {
            return Err(Error::Execution(format!(
                "host executor cannot execute container image {img:?}; use a pinned toolchain or --executor sandbox"
            )));
        }
    }
    if let Some(expected_tc) = claim.toolchain.as_deref().map(str::trim) {
        if !expected_tc.is_empty() {
            match config.toolchain_digest.as_deref() {
                Some(actual) if actual == expected_tc => {}
                Some(actual) => {
                    return Err(Error::Execution(format!(
                        "host toolchain digest {actual:?} does not match claimed toolchain {expected_tc:?}"
                    )));
                }
                None => {
                    return Err(Error::Execution(format!(
                        "claimed check requires toolchain {expected_tc:?} but runner has no --toolchain-digest configured"
                    )));
                }
            }
        }
    }
    if let Some(ref svcs) = claim.services {
        if !svcs.is_empty() {
            return Err(Error::Execution(format!(
                "host executor does not support container service sidecars ({} requested)",
                svcs.len()
            )));
        }
    }
    if let Some(ref creds) = claim.credential_bindings {
        if creds.iter().any(|c| !c.trim().is_empty()) {
            return Err(Error::Execution(
                "host executor does not support proxy credential bindings".into(),
            ));
        }
    }
    Ok(())
}

/// Builds the sanitized environment map for a child process running inside
/// `ws_dir`. Inherits only [`DEFAULT_HOST_ENV_ALLOWLIST`] plus `allow_extra`
/// from the runner's process environment, sets isolated workspace variables
/// (`TMPDIR`, `SOURCE_DATE_EPOCH`, `TASK_OUTPUTS`, `TASK_USES`, git
/// `safe.directory`), and applies `task_env` overrides last.
pub fn build_host_env(
    ws_dir: &Path,
    allow_extra: &[String],
    task_env: &BTreeMap<String, String>,
) -> BTreeMap<String, String> {
    let mut env = BTreeMap::new();
    for &key in DEFAULT_HOST_ENV_ALLOWLIST {
        if let Ok(val) = std::env::var(key) {
            env.insert(key.to_string(), val);
        }
    }
    for key in allow_extra {
        if let Ok(val) = std::env::var(key) {
            env.insert(key.clone(), val);
        }
    }
    env.insert(
        "TMPDIR".to_string(),
        ws_dir.join("tmp").to_string_lossy().into_owned(),
    );
    env.insert("GIT_CONFIG_COUNT".to_string(), "1".to_string());
    env.insert("GIT_CONFIG_KEY_0".to_string(), "safe.directory".to_string());
    env.insert("GIT_CONFIG_VALUE_0".to_string(), "*".to_string());
    env.insert("SOURCE_DATE_EPOCH".to_string(), "0".to_string());
    env.insert(
        "TASK_OUTPUTS".to_string(),
        ws_dir.join(".task-outputs").to_string_lossy().into_owned(),
    );
    env.insert(
        "TASK_USES".to_string(),
        ws_dir.join(".task-uses").to_string_lossy().into_owned(),
    );
    for (k, v) in task_env {
        env.insert(k.clone(), v.clone());
    }
    env
}

/// Collects every non-directory entry (regular files and symlinks, never
/// following symlinks) under `root` whose slash-separated relative path is
/// covered by at least one pattern in `patterns`.
///
/// Uses the same traversal as `superschematic_tasks::digest_paths` so archived
/// files match the canonical content digest identically on macOS and Linux.
pub fn collect_matching_paths(root: &Path, patterns: &[String]) -> Result<Vec<String>, Error> {
    let matched = collect_matching_paths_optional(root, patterns)?;
    if matched.is_empty() {
        let pats: Vec<&str> = patterns.iter().map(String::as_str).collect();
        return Err(Error::Execution(format!(
            "collect output paths: patterns {pats:?} matched no files under {:?}",
            root
        )));
    }
    Ok(matched)
}

/// Same as [`collect_matching_paths`], returning an empty vector instead of an
/// error when zero files match `patterns`.
pub fn collect_matching_paths_optional(
    root: &Path,
    patterns: &[String],
) -> Result<Vec<String>, Error> {
    matched_paths(root, patterns).map_err(|err| match err {
        superschematic_tasks::Error::InvalidInput(msg) => Error::Execution(msg),
        superschematic_tasks::Error::Io(err) => Error::Io(err),
        other => other.into(),
    })
}

/// Returns the root directory where isolated per-check host workspaces live.
pub(crate) fn host_work_root(config: &RunnerConfig) -> PathBuf {
    config
        .host_workdir
        .clone()
        .unwrap_or_else(|| config.output_store.join("work"))
}

pub(crate) struct HostExecutor<'a> {
    ctx: &'a HostContext,
    claim: &'a CheckClaim,
    workspace: HostWorkspace,
    timeout: Duration,
}

impl<'a> HostExecutor<'a> {
    pub(crate) fn create(
        ctx: &'a HostContext,
        claim: &'a CheckClaim,
        timeout: i64,
    ) -> Result<Self, Error> {
        let workspace = HostWorkspace::create(&host_work_root(&ctx.config), &claim.check.id)?;
        Ok(Self {
            ctx,
            claim,
            workspace,
            timeout: Duration::from_secs(timeout as u64),
        })
    }

    pub(crate) fn snapshot(&self) -> &str {
        &self.workspace.snapshot_id
    }

    pub(crate) async fn stage(&self) -> Result<(), Error> {
        stage_repo_on_host(self.ctx, &self.workspace.repo, self.claim).await
    }

    pub(crate) async fn cleanup(&mut self) {
        self.workspace.cleanup().await;
    }
}

impl Executor for HostExecutor<'_> {
    async fn checkout(&self) -> Result<(), Error> {
        // Native staging has already checked out the requested commit.
        Ok(())
    }

    async fn read_file(&self, path: &str) -> Result<Vec<u8>, Error> {
        let file = self.workspace.root.join(path);
        tokio::fs::read(&file)
            .await
            .map_err(|err| Error::Execution(format!("reading {}: {err}", file.display())))
    }

    async fn put_input(&self, path: &str, bytes: &[u8]) -> Result<String, Error> {
        let target = self.workspace.root.join(path);
        tokio::fs::write(&target, bytes).await?;
        Ok(target.to_string_lossy().into_owned())
    }

    async fn restore(
        &self,
        blobs: Vec<RestoreBlobJob>,
        scalars: Vec<(String, Vec<u8>)>,
    ) -> Result<u64, Error> {
        restore_uses_on_host(self.ctx, &self.workspace, blobs, scalars).await
    }

    fn environment(&self, declared: &BTreeMap<String, String>) -> BTreeMap<String, String> {
        build_host_env(
            &self.workspace.root,
            &self.ctx.config.host_env_allow,
            declared,
        )
    }

    async fn plan(
        &self,
        argv: &[String],
        traceparent: Option<&str>,
    ) -> Result<Option<Vec<u8>>, Error> {
        let mut env = self.environment(&BTreeMap::new());
        apply_task_trace_env(
            &mut env,
            traceparent,
            self.ctx.telemetry.task_otel_endpoint(),
        );
        let exec =
            run_host_command_capture_stdout(argv, &self.workspace.repo, &env, self.timeout).await?;
        if exec.state != "exited" || exec.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "plan command failed (state={}, exit_code={:?}): {}",
                exec.state,
                exec.exit_code,
                tail_lines(&exec.stderr, 20)
            )));
        }
        Ok(Some(exec.stdout))
    }

    async fn run(
        &self,
        argv: &[String],
        env: &BTreeMap<String, String>,
        _traceparent: Option<&str>,
    ) -> Result<Execution, Error> {
        let streamer = CheckLogStreamer::new(
            self.ctx.forge.clone(),
            self.claim.check.id.clone(),
            self.claim.lease_token.clone(),
        );
        let result = run_host_command_combined_logs(
            argv,
            &self.workspace.repo,
            env,
            self.timeout,
            Some((streamer, self.ctx.log_flush_interval)),
        )
        .await?;
        Ok(Execution::Host {
            state: result.state,
            exit_code: result.exit_code,
            logs: result.logs,
        })
    }

    async fn evaluate(&self, reports: &[TestReport]) -> Result<TestReportEvaluation, Error> {
        let repo_dir = self.workspace.repo.clone();
        let reports = reports.to_vec();
        tokio::task::spawn_blocking(move || evaluate_test_reports_in_dir(&repo_dir, &reports))
            .await
            .map_err(|err| Error::Execution(format!("evaluating host test reports: {err}")))?
    }

    async fn pack_paths(&mut self, remaining: &[Output]) -> Result<PackedPaths, Error> {
        let ws = &self.workspace;
        let decl = &remaining[0];
        let name_slug = sanitize_component(&decl.name);
        let tmp_archive = ws.tmp.join(format!("out-{name_slug}.tar.gz"));
        let manifest_path = ws.tmp.join(format!("out-{name_slug}.nul"));
        let repo_dir = ws.repo.clone();
        let paths = decl.paths.clone();
        let archive_clone = tmp_archive.clone();
        let manifest_clone = manifest_path.clone();

        let content_digest = tokio::task::spawn_blocking(move || {
            pack_and_digest_host_paths(&repo_dir, &paths, &manifest_clone, &archive_clone)
        })
        .await
        .map_err(|err| Error::Execution(format!("packing host output paths: {err}")))??;

        let (blob_digest, size_bytes) = sha256_file(&tmp_archive).await?;

        let _ = fs::remove_file(&manifest_path);
        Ok(PackedPaths {
            path: tmp_archive,
            content_digest,
            blob_digest,
            bytes: size_bytes,
        })
    }
}

async fn stage_repo_on_host(
    ctx: &HostContext,
    repo_dir: &Path,
    claim: &CheckClaim,
) -> Result<(), Error> {
    let req = BundleRequest::from_claim(&ctx.config, claim, false);
    let checkout = repo_dir.to_path_buf();
    prepare_mirror(req, &ctx.repo_locks, move |_, mirror| {
        fetch_from_host_mirror(mirror, &checkout)
    })
    .await?;

    // Checkout runs outside the per-repo mirror lock so concurrent checks
    // for the same repository check out their working trees in parallel.
    let repo_checkout = repo_dir.to_path_buf();
    let expected_sha = claim.sha.clone();
    tokio::task::spawn_blocking(move || checkout_staged_repo(&repo_checkout, &expected_sha))
        .await
        .map_err(|err| Error::Execution(format!("host git checkout task failed: {err}")))?
}

fn fetch_from_host_mirror(mirror: &PreparedMirror, repo_dir: &Path) -> Result<(), Error> {
    run_host_git(&["init", "-q"], Some(&repo_dir.to_path_buf()), true)?;
    let mut args = vec![
        "-c".into(),
        "safe.directory=*".into(),
        "-C".into(),
        repo_dir.to_string_lossy().into_owned(),
        "fetch".into(),
        "-q".into(),
        "--no-tags".into(),
        mirror.path.clone(),
        format!("+{BUNDLE_HEAD_REF}:{BUNDLE_HEAD_REF}"),
    ];
    if let Some(branch) = &mirror.base_branch {
        args.push(format!("+{BUNDLE_BASE_REF}:refs/remotes/origin/{branch}"));
    }
    run_host_git_vec(&args)
}

fn checkout_staged_repo(repo_dir: &Path, expected_sha: &str) -> Result<(), Error> {
    let repo_str = repo_dir.to_string_lossy().into_owned();
    run_host_git_vec(&[
        "-c".into(),
        "safe.directory=*".into(),
        "-C".into(),
        repo_str.clone(),
        "checkout".into(),
        "-q".into(),
        "--detach".into(),
        BUNDLE_HEAD_REF.into(),
    ])?;
    let _ = run_host_git_vec(&[
        "-c".into(),
        "safe.directory=*".into(),
        "-C".into(),
        repo_str.clone(),
        "update-ref".into(),
        "-d".into(),
        BUNDLE_HEAD_REF.into(),
    ]);

    let out = Command::new("git")
        .args([
            "-c",
            "safe.directory=*",
            "-C",
            &repo_str,
            "rev-parse",
            "HEAD",
        ])
        .output()?;
    if !out.status.success() {
        return Err(Error::Execution(format!(
            "verifying HEAD in host checkout failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        )));
    }
    let actual = String::from_utf8_lossy(&out.stdout).trim().to_string();
    if actual != expected_sha {
        return Err(Error::Execution(format!(
            "host checkout HEAD {actual:?} does not match expected sha {expected_sha:?}"
        )));
    }
    Ok(())
}

async fn restore_uses_on_host(
    ctx: &HostContext,
    ws: &HostWorkspace,
    unique_blobs: Vec<RestoreBlobJob>,
    scalar_files: Vec<(String, Vec<u8>)>,
) -> Result<u64, Error> {
    let mut total_bytes: u64 = 0;

    // Stage scalar uses directly into `<ws>/.task-uses/<task>/<output>`.
    for (remote_rel, payload) in scalar_files {
        total_bytes = total_bytes.saturating_add(u64::try_from(payload.len()).unwrap_or(u64::MAX));
        let dest = ws.root.join(&remote_rel);
        if let Some(parent) = dest.parent() {
            tokio::fs::create_dir_all(parent).await?;
        }
        tokio::fs::write(&dest, &payload).await?;
    }

    if unique_blobs.is_empty() {
        return Ok(total_bytes);
    }

    // Fetch blobs concurrently from OutputStore into `<ws>/tmp/`.
    let mut downloaded: Vec<(usize, PathBuf)> = Vec::with_capacity(unique_blobs.len());
    let mut join_set: JoinSet<Result<(usize, PathBuf, u64), Error>> = JoinSet::new();
    for job in unique_blobs {
        while join_set.len() >= RESTORE_MAX_CONCURRENCY {
            let (idx, path, sz) = await_blob_download(&mut join_set).await?;
            total_bytes = total_bytes.saturating_add(sz);
            downloaded.push((idx, path));
        }
        let store = Arc::clone(&ctx.store);
        let tmp_dir = ws.tmp.clone();
        join_set.spawn(async move { download_blob_job(store, tmp_dir, job).await });
    }
    while !join_set.is_empty() {
        let (idx, path, sz) = await_blob_download(&mut join_set).await?;
        total_bytes = total_bytes.saturating_add(sz);
        downloaded.push((idx, path));
    }

    // Extract in deterministic claim order so later uses overlay earlier ones.
    downloaded.sort_by_key(|(idx, _)| *idx);
    let repo_dir = ws.repo.clone();
    tokio::task::spawn_blocking(move || -> Result<(), Error> {
        for (_idx, archive_path) in downloaded {
            let out = Command::new("tar")
                .arg("-xzf")
                .arg(&archive_path)
                .arg("-C")
                .arg(&repo_dir)
                .output()?;
            let _ = fs::remove_file(&archive_path);
            if !out.status.success() {
                return Err(Error::Execution(format!(
                    "failed to extract upstream output archive {}: {}",
                    archive_path.display(),
                    String::from_utf8_lossy(&out.stderr).trim()
                )));
            }
        }
        Ok(())
    })
    .await
    .map_err(|err| Error::Execution(format!("extracting upstream outputs failed: {err}")))??;

    Ok(total_bytes)
}

async fn download_blob_job(
    store: Arc<dyn OutputStore>,
    tmp_dir: PathBuf,
    job: RestoreBlobJob,
) -> Result<(usize, PathBuf, u64), Error> {
    let short = &job.hex[..job.hex.len().min(12)];
    let tmp_blob = tmp_dir.join(format!("restore-{}-{short}.tar.gz", job.index));
    let found = store.get_blob_to_file(&job.hex, &tmp_blob).await?;
    if !found {
        let _ = fs::remove_file(&tmp_blob);
        return Err(Error::Execution(format!(
            "missing output blob for {}.{} (blob:{}) in output store",
            job.task, job.output, job.hex
        )));
    }
    let size_bytes = tokio::fs::metadata(&tmp_blob).await?.len();
    Ok((job.index, tmp_blob, size_bytes))
}

async fn await_blob_download(
    join_set: &mut JoinSet<Result<(usize, PathBuf, u64), Error>>,
) -> Result<(usize, PathBuf, u64), Error> {
    match join_set.join_next().await {
        Some(Ok(res)) => res,
        Some(Err(err)) => Err(Error::Execution(format!(
            "host blob restore task panicked: {err}"
        ))),
        None => Err(Error::Execution(
            "host blob restore join set unexpectedly empty".into(),
        )),
    }
}

fn pack_and_digest_host_paths(
    repo_dir: &Path,
    paths: &[String],
    manifest_path: &Path,
    archive_path: &Path,
) -> Result<String, Error> {
    let (content_digest, matched) = digest_paths_with_matches(repo_dir, paths)?;

    let mut manifest_bytes = Vec::new();
    for rel in &matched {
        manifest_bytes.extend_from_slice(rel.as_bytes());
        manifest_bytes.push(0);
    }
    fs::write(manifest_path, &manifest_bytes)?;

    let out = Command::new("tar")
        .env("COPYFILE_DISABLE", "1")
        .arg("-czf")
        .arg(archive_path)
        .arg("-C")
        .arg(repo_dir)
        .arg("--null")
        .arg("-T")
        .arg(manifest_path)
        .output()?;
    if !out.status.success() {
        return Err(Error::Execution(format!(
            "failed to archive host output paths: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        )));
    }
    Ok(content_digest)
}

struct PlanCommandResult {
    state: String,
    exit_code: Option<i64>,
    stdout: Vec<u8>,
    stderr: String,
}

struct TaskCommandResult {
    state: String,
    exit_code: Option<i64>,
    logs: String,
}

fn build_tokio_command(
    argv: &[String],
    cwd: &Path,
    env: &BTreeMap<String, String>,
) -> tokio::process::Command {
    let mut cmd = tokio::process::Command::new(&argv[0]);
    cmd.args(&argv[1..])
        .current_dir(cwd)
        .env_clear()
        .envs(env)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    #[cfg(unix)]
    {
        cmd.process_group(0);
    }
    cmd
}

async fn run_host_command_capture_stdout(
    argv: &[String],
    cwd: &Path,
    env: &BTreeMap<String, String>,
    timeout: Duration,
) -> Result<PlanCommandResult, Error> {
    let mut child = build_tokio_command(argv, cwd, env)
        .spawn()
        .map_err(|err| Error::Execution(format!("spawning host command {:?}: {err}", argv[0])))?;
    let stdout_pipe = child.stdout.take();
    let stderr_pipe = child.stderr.take();
    // stdout is the plan document, while stderr is a bounded diagnostic tail.
    let mut stdout = Vec::new();
    let mut stderr_bytes = VecDeque::new();
    let drain = async {
        tokio::join!(
            async {
                if let Some(mut pipe) = stdout_pipe {
                    let _ = pipe.read_to_end(&mut stdout).await;
                }
            },
            async {
                if let Some(pipe) = stderr_pipe {
                    read_bounded_tail(pipe, &mut stderr_bytes, None).await;
                }
            }
        );
    };
    let (state, exit_code) = run_host_child(&mut child, timeout, drain).await?;
    let stderr = String::from_utf8_lossy(stderr_bytes.make_contiguous()).into_owned();

    Ok(PlanCommandResult {
        state,
        exit_code,
        stdout,
        stderr,
    })
}

async fn run_host_command_combined_logs(
    argv: &[String],
    cwd: &Path,
    env: &BTreeMap<String, String>,
    timeout: Duration,
    live_log: Option<(CheckLogStreamer, Duration)>,
) -> Result<TaskCommandResult, Error> {
    // On Unix route stdout and stderr into one shared OS pipe so lines are
    // captured in exact chronological write order (matching `2>&1` and
    // container log streams). Otherwise noisy early stderr progress lines
    // appended after stdout can push late stdout failure output out of the
    // check summary tail.
    let mut cmd = build_tokio_command(argv, cwd, env);
    #[cfg(unix)]
    let reader = {
        let (reader, writer) = std::io::pipe()?;
        cmd.stderr(Stdio::from(writer.try_clone()?))
            .stdout(Stdio::from(writer));
        // A blocking read would survive cancellation of the drain.
        tokio::net::unix::pipe::Receiver::from_owned_fd(reader.into())?
    };
    let mut child = cmd
        .spawn()
        .map_err(|err| Error::Execution(format!("spawning host command {:?}: {err}", argv[0])))?;
    // Close the parent's copies of the write ends.
    drop(cmd);
    #[cfg(not(unix))]
    let reader = child.stdout.take().expect("piped host stdout");
    #[cfg(not(unix))]
    let stderr = child.stderr.take().expect("piped host stderr");

    let mut log_bytes = VecDeque::new();
    let drain = async {
        let (tx, rx) = mpsc::channel(LIVE_LOG_QUEUE_CHUNKS);
        let live_tx = live_log.as_ref().map(|_| tx);
        #[cfg(unix)]
        let read = read_bounded_tail(reader, &mut log_bytes, live_tx);
        #[cfg(not(unix))]
        let read = read_split_logs(reader, stderr, &mut log_bytes, live_tx);
        tokio::join!(read, async {
            if let Some((streamer, interval)) = live_log {
                run_host_log_flusher(rx, streamer, interval).await;
            }
        });
    };
    let (state, exit_code) = run_host_child(&mut child, timeout, drain).await?;
    let logs = String::from_utf8_lossy(log_bytes.make_contiguous()).into_owned();

    Ok(TaskCommandResult {
        state,
        exit_code,
        logs,
    })
}

async fn run_host_log_flusher(
    mut rx: mpsc::Receiver<Vec<u8>>,
    mut streamer: CheckLogStreamer,
    flush_interval: Duration,
) {
    let mut decoder = Utf8StreamDecoder::default();
    let mut ticker = tokio::time::interval(flush_interval.max(Duration::from_millis(1)));
    ticker.set_missed_tick_behavior(MissedTickBehavior::Delay);
    // Consume the immediate first tick so periodic flushes happen after each interval.
    ticker.tick().await;

    loop {
        tokio::select! {
            // A failed flush retains its bytes. Retry on the ticker before
            // pulling more from the bounded channel.
            maybe_bytes = rx.recv(), if streamer.pending_len() < LIVE_LOG_FLUSH_THRESHOLD_BYTES => {
                match maybe_bytes {
                    Some(bytes) => {
                        if streamer.is_supported() {
                            let text = decoder.push_bytes(&bytes);
                            streamer.push(&text);
                            if streamer.pending_len() >= LIVE_LOG_FLUSH_THRESHOLD_BYTES {
                                streamer.flush().await;
                            }
                        }
                    }
                    None => break,
                }
            }
            _ = ticker.tick() => {
                if streamer.pending_len() > 0 {
                    streamer.flush().await;
                }
            }
        }
    }

    if streamer.is_supported() {
        let tail = decoder.finish();
        streamer.push(&tail);
        streamer.finish().await;
    }
}

async fn read_bounded_tail<R: tokio::io::AsyncRead + Unpin>(
    mut reader: R,
    tail: &mut VecDeque<u8>,
    mut live_tx: Option<mpsc::Sender<Vec<u8>>>,
) {
    let mut chunk = [0u8; LOG_CHUNK_BYTES];
    while let Ok(n) = reader.read(&mut chunk).await {
        if n == 0 {
            break;
        }
        capture_chunk(tail, &chunk[..n], &mut live_tx).await;
    }
}

// Without Unix pipe registration, use the child's cancellable async pipes
// and merge their bytes as they become available.
#[cfg(not(unix))]
async fn read_split_logs(
    mut stdout: tokio::process::ChildStdout,
    mut stderr: tokio::process::ChildStderr,
    tail: &mut VecDeque<u8>,
    mut live_tx: Option<mpsc::Sender<Vec<u8>>>,
) {
    let mut out = [0u8; LOG_CHUNK_BYTES];
    let mut err = [0u8; LOG_CHUNK_BYTES];
    loop {
        tokio::select! {
            result = stdout.read(&mut out) => match result {
                Ok(0) | Err(_) => return read_bounded_tail(stderr, tail, live_tx).await,
                Ok(n) => capture_chunk(tail, &out[..n], &mut live_tx).await,
            },
            result = stderr.read(&mut err) => match result {
                Ok(0) | Err(_) => return read_bounded_tail(stdout, tail, live_tx).await,
                Ok(n) => capture_chunk(tail, &err[..n], &mut live_tx).await,
            },
        }
    }
}

async fn capture_chunk(
    tail: &mut VecDeque<u8>,
    chunk: &[u8],
    live_tx: &mut Option<mpsc::Sender<Vec<u8>>>,
) {
    let excess = (tail.len() + chunk.len()).saturating_sub(MAX_CAPTURED_LOG_BYTES);
    tail.drain(..excess);
    tail.extend(chunk);
    if let Some(tx) = live_tx {
        // Allow backpressure, but keep collecting the check summary even
        // if the forge stops reading live output.
        match tx.send_timeout(chunk.to_vec(), LIVE_LOG_SEND_TIMEOUT).await {
            Ok(()) => (),
            Err(mpsc::error::SendTimeoutError::Closed(_)) => *live_tx = None,
            Err(mpsc::error::SendTimeoutError::Timeout(_)) => {
                eprintln!("warning: live log queue stalled, retaining only the host log tail");
                *live_tx = None;
            }
        }
    }
}

/// Poll the pipes while the child runs. Once it exits, bound the entire
/// drain (including any HTTP flush) and keep the bytes already collected.
/// Dropping the drain closes its pipes and channel without detached tasks.
async fn run_host_child(
    child: &mut tokio::process::Child,
    timeout: Duration,
    drain: impl std::future::Future<Output = ()>,
) -> Result<(String, Option<i64>), Error> {
    let wait = wait_with_timeout(child, timeout);
    tokio::pin!(wait, drain);
    tokio::select! {
        result = &mut wait => {
            let _ = tokio::time::timeout(LOG_DRAIN_GRACE, drain).await;
            result
        }
        () = &mut drain => wait.await,
    }
}

/// Only the private group created by build_tokio_command's process_group(0).
/// Capture the leader's PID before wait reaps it and clears Child::id.
#[cfg(unix)]
struct HostProcessGroup(libc::pid_t);

#[cfg(unix)]
impl HostProcessGroup {
    fn of(child: &tokio::process::Child) -> Option<Self> {
        let pid = libc::pid_t::try_from(child.id()?).ok()?;
        // Safety: both calls query process group IDs without modifying them.
        let isolated = pid > 1 && unsafe { libc::getpgid(pid) == pid && libc::getpgrp() != pid };
        isolated.then_some(Self(pid))
    }

    fn signal(&self, signal: libc::c_int) {
        // Safety: the captured ID is the isolated child's group, never 0,
        // 1, or the runner's own group.
        unsafe {
            libc::kill(-self.0, signal);
        }
    }
}

#[cfg(unix)]
impl Drop for HostProcessGroup {
    fn drop(&mut self) {
        // Even a successful command may leave a daemon holding our pipes.
        self.signal(libc::SIGKILL);
    }
}

async fn wait_with_timeout(
    child: &mut tokio::process::Child,
    timeout: Duration,
) -> Result<(String, Option<i64>), Error> {
    #[cfg(unix)]
    let group = HostProcessGroup::of(child);
    let result = tokio::time::timeout(timeout, child.wait()).await;
    #[cfg(unix)]
    {
        if result.is_err() {
            if let Some(group) = &group {
                group.signal(libc::SIGTERM);
                let _ = tokio::time::timeout(PROCESS_KILL_GRACE, child.wait()).await;
            }
        }
        // SIGKILL the group even if the leader exited during the grace.
        drop(group);
    }
    match result {
        Ok(Ok(status)) => {
            if let Some(code) = status.code() {
                Ok((String::from("exited"), Some(i64::from(code))))
            } else {
                Ok((String::from("failed"), None))
            }
        }
        Ok(Err(err)) => Err(Error::Io(err)),
        Err(_) => {
            if child.id().is_some() {
                let _ = tokio::time::timeout(PROCESS_KILL_GRACE, child.kill()).await;
            }
            Ok((String::from("timed_out"), None))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn read_bounded_tail_retains_latest_bytes() {
        let mut tail = VecDeque::new();
        let large: Vec<u8> = (0..MAX_CAPTURED_LOG_BYTES + 10_000)
            .map(|i| (i % 251) as u8)
            .collect();
        read_bounded_tail(large.as_slice(), &mut tail, None).await;
        assert_eq!(tail.make_contiguous(), &large[10_000..]);
    }

    #[tokio::test]
    async fn stalled_live_log_queue_does_not_stop_tail_capture() {
        let (tx, rx) = mpsc::channel(LIVE_LOG_QUEUE_CHUNKS);
        let mut output = vec![b'x'; MAX_CAPTURED_LOG_BYTES + LOG_CHUNK_BYTES];
        output.extend_from_slice(b"last line");
        let mut tail = VecDeque::new();
        // Simulate an unresponsive forge by keeping the receiver open
        // without consuming any chunks.
        tokio::time::timeout(
            LOG_DRAIN_GRACE,
            read_bounded_tail(output.as_slice(), &mut tail, Some(tx)),
        )
        .await
        .expect("live logging stalled the command");
        assert_eq!(rx.len(), LIVE_LOG_QUEUE_CHUNKS);
        assert_eq!(tail.len(), MAX_CAPTURED_LOG_BYTES);
        assert!(tail.make_contiguous().ends_with(b"last line"));
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn host_exit_and_timeout_stop_background_writers_on_both_paths() {
        // The child inherits both pipes, ignores TERM and leaves a marker
        // if it outlives the command. Even on regression it exits by itself.
        let mut dirs = Vec::new();
        for timed_out in [false, true] {
            for combined in [false, true] {
                let dir = tempfile::tempdir().unwrap();
                let end = if timed_out { "wait" } else { "exit 0" };
                let script = format!(
                    "(trap '' TERM; : > started; /bin/sleep 2; : > survived) & \
                     while [ ! -f started ]; do :; done; \
                     printf out; printf err >&2; {end}"
                );
                let argv = ["/bin/sh".into(), "-c".into(), script];
                let env = BTreeMap::new();
                let timeout = if timed_out {
                    Duration::from_millis(500)
                } else {
                    Duration::from_secs(5)
                };
                let (state, exit) = if combined {
                    let result =
                        run_host_command_combined_logs(&argv, dir.path(), &env, timeout, None)
                            .await
                            .unwrap();
                    assert_eq!(result.logs, "outerr");
                    (result.state, result.exit_code)
                } else {
                    let result = run_host_command_capture_stdout(&argv, dir.path(), &env, timeout)
                        .await
                        .unwrap();
                    assert_eq!(result.stdout, b"out");
                    assert_eq!(result.stderr, "err");
                    (result.state, result.exit_code)
                };
                if timed_out {
                    assert_eq!((state.as_str(), exit), ("timed_out", None));
                } else {
                    assert_eq!((state.as_str(), exit), ("exited", Some(0)));
                }
                dirs.push(dir);
            }
        }
        tokio::time::sleep(Duration::from_millis(2100)).await;
        for dir in dirs {
            assert!(dir.path().join("started").exists());
            assert!(!dir.path().join("survived").exists());
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn host_drain_keeps_the_tail_when_a_writer_stays_open() {
        use tokio::io::AsyncWriteExt;
        let dir = tempfile::tempdir().unwrap();
        let mut child = build_tokio_command(
            &["/bin/sh".into(), "-c".into(), "exit 0".into()],
            dir.path(),
            &BTreeMap::new(),
        )
        .spawn()
        .unwrap();
        // Keep our own write end alive to simulate an inherited pipe
        // without actually creating a process outside the child's group.
        let (reader, mut writer) = tokio::io::duplex(128);
        writer.write_all(b"last line").await.unwrap();
        let mut tail = VecDeque::new();
        let drain = read_bounded_tail(reader, &mut tail, None);
        let (state, exit) = tokio::time::timeout(
            LOG_DRAIN_GRACE + Duration::from_secs(2),
            run_host_child(&mut child, Duration::from_secs(1), drain),
        )
        .await
        .expect("pipe drain exceeded its deadline")
        .unwrap();
        assert_eq!((state.as_str(), exit), ("exited", Some(0)));
        assert_eq!(tail.make_contiguous(), b"last line");
        assert!(writer.write_all(b"closed").await.is_err());
    }
}
