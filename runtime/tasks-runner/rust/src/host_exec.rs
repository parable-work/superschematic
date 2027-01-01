//! Native host executor for `superschematic-tasks-runner` (`--executor host`).
//!
//! Runs claimed checks directly on the host machine inside isolated,
//! per-check temporary workspaces without provisioning container pods.
//! Designed for native platforms (such as `darwin/arm64`) where tasks pin a
//! host `toolchain` digest rather than a container `image`.

use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use superschematic_tasks::{
    check_pattern, covers, decode_file, decode_plan, digest_image, digest_paths, digest_value,
    literal_prefix, Output, Plan, OUTPUT_IMAGE, OUTPUT_PATHS, OUTPUT_VALUE,
};
use tokio::io::AsyncReadExt;
use tokio::sync::{mpsc, Mutex};
use tokio::task::JoinSet;
use tokio::time::MissedTickBehavior;

use crate::config::RunnerConfig;
use crate::error::Error;
use crate::forge::{
    AttestationEvidence, CheckClaim, CheckResult, ForgeClient, OutputKind, ReportCheckInput,
    ReportCheckOutputInput, ReportPlanInput, TestCaseTiming,
};
use crate::log_stream::{
    format_log_tail, CheckLogStreamer, Utf8StreamDecoder, LIVE_LOG_FLUSH_THRESHOLD_BYTES,
};
use crate::plan::translate_plan;
use crate::runner::{
    apply_shard_env, claim_task_name, ensure_commit_in_mirror, normalize_base_ref,
    partition_claim_uses, resolve_base_commit_in_mirror, resolve_task_spec, run_host_git,
    run_host_git_vec, sanitize_component, tail_lines, CheckLeaseGuard, RestoreBlobJob,
    BUNDLE_BASE_REF, BUNDLE_HEAD_REF, RESTORE_MAX_CONCURRENCY,
};
use crate::store::{sha256_file, OutputStore};
use crate::telemetry::{
    apply_task_trace_env, check_result_outcome, record_test_report_telemetry, runner_pool_label,
    start_check_span, SpanRecorder, Telemetry, TraceContext,
};
use crate::test_reports::{
    evaluate_test_reports_in_dir, format_test_report_summary, TestReportEvaluation,
};

/// Sandbox attestation label reported by the native host executor.
pub const HOST_SANDBOX_LABEL: &str = "host";

/// Maximum combined stdout+stderr log bytes retained in memory per host execution.
const MAX_CAPTURED_LOG_BYTES: usize = 256 * 1024;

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

/// Shared immutable context for native host check execution.
#[derive(Clone)]
pub(crate) struct HostContext {
    pub(crate) config: RunnerConfig,
    pub(crate) forge: ForgeClient,
    pub(crate) store: Arc<dyn OutputStore>,
    pub(crate) lease_renew_interval: Duration,
    pub(crate) log_flush_interval: Duration,
    pub(crate) repo_locks: Arc<Mutex<BTreeMap<String, Arc<Mutex<()>>>>>,
    pub(crate) telemetry: Telemetry,
}

/// Isolated temporary workspace created for a single host check.
///
/// Automatically removed on drop if [`Self::cleanup`] was not already awaited.
struct HostWorkspace {
    root: PathBuf,
    repo: PathBuf,
    task_outputs: PathBuf,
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
            task_outputs,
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
/// Mirrors `superschematic_tasks::digest_paths` traversal rules so archived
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
    if patterns.is_empty() {
        return Err(Error::Execution(
            "collect output paths: at least one pattern is required".into(),
        ));
    }
    let pats: Vec<&str> = patterns.iter().map(String::as_str).collect();
    for &p in &pats {
        check_pattern(p)?;
    }
    let root_meta = fs::metadata(root)?;
    if !root_meta.is_dir() {
        return Err(Error::Execution(format!(
            "collect output paths: {:?} is not a directory",
            root
        )));
    }

    let mut seen = BTreeSet::new();
    for prefix in start_prefixes(&pats) {
        let (start_path, start_meta) = if prefix.is_empty() {
            (root.to_path_buf(), root_meta.clone())
        } else {
            match resolve_no_follow(root, &prefix)? {
                Some(pair) => pair,
                None => continue,
            }
        };
        if !start_meta.file_type().is_dir() {
            record_matching_path(&prefix, &start_meta, &pats, &mut seen)?;
            continue;
        }
        walk_matching_paths(&start_path, &prefix, &pats, &mut seen)?;
    }

    Ok(seen.into_iter().collect())
}

fn record_matching_path(
    rel: &str,
    meta: &fs::Metadata,
    patterns: &[&str],
    seen: &mut BTreeSet<String>,
) -> Result<(), Error> {
    if seen.contains(rel) || !patterns.iter().any(|p| covers(p, rel)) {
        return Ok(());
    }
    let ft = meta.file_type();
    if ft.is_file() || ft.is_symlink() {
        seen.insert(rel.to_string());
        Ok(())
    } else {
        Err(Error::Execution(format!(
            "collect output paths: {rel:?} has unsupported file mode"
        )))
    }
}

fn walk_matching_paths(
    dir_path: &Path,
    rel_prefix: &str,
    patterns: &[&str],
    seen: &mut BTreeSet<String>,
) -> Result<(), Error> {
    let mut names: Vec<String> = Vec::new();
    for entry in fs::read_dir(dir_path)? {
        let entry = entry?;
        let name = entry.file_name().to_string_lossy().into_owned();
        names.push(name);
    }
    names.sort();
    for name in names {
        let child_path = dir_path.join(&name);
        let child_rel = if rel_prefix.is_empty() {
            name
        } else {
            format!("{rel_prefix}/{name}")
        };
        let meta = fs::symlink_metadata(&child_path)?;
        if meta.file_type().is_dir() {
            walk_matching_paths(&child_path, &child_rel, patterns, seen)?;
        } else {
            record_matching_path(&child_rel, &meta, patterns, seen)?;
        }
    }
    Ok(())
}

fn start_prefixes(patterns: &[&str]) -> Vec<String> {
    let mut raw: Vec<String> = Vec::with_capacity(patterns.len());
    for &p in patterns {
        let pref = literal_prefix(p);
        if pref.is_empty() {
            return vec![String::new()];
        }
        raw.push(pref);
    }
    raw.sort();
    raw.dedup();
    let mut out: Vec<String> = Vec::new();
    for p in raw {
        let redundant = out
            .iter()
            .any(|prev| p == *prev || p.starts_with(&format!("{prev}/")));
        if !redundant {
            out.push(p);
        }
    }
    out
}

fn resolve_no_follow(root: &Path, rel: &str) -> Result<Option<(PathBuf, fs::Metadata)>, Error> {
    let mut cur = root.to_path_buf();
    let parts: Vec<&str> = rel.split('/').filter(|s| !s.is_empty()).collect();
    for (idx, part) in parts.iter().enumerate() {
        cur.push(part);
        let meta = match fs::symlink_metadata(&cur) {
            Ok(m) => m,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(err) => return Err(Error::Io(err)),
        };
        if idx + 1 == parts.len() {
            return Ok(Some((cur, meta)));
        }
        if !meta.file_type().is_dir() {
            return Ok(None);
        }
    }
    Ok(None)
}

/// Returns the root directory where isolated per-check host workspaces live.
pub(crate) fn host_work_root(config: &RunnerConfig) -> PathBuf {
    config
        .host_workdir
        .clone()
        .unwrap_or_else(|| config.output_store.join("work"))
}

/// Executes a claimed check natively on the host inside an isolated workspace,
/// renewing its forge lease in the background and cleaning up all temporary
/// directories before returning.
pub(crate) async fn execute_claimed_check(
    ctx: &HostContext,
    claim: &CheckClaim,
) -> Result<(), Error> {
    let start = Instant::now();
    let is_plan = claim.check.name == "plan";
    let pool = runner_pool_label(&ctx.config);
    let tier = claim.tier.as_deref().unwrap_or("ci");
    let mut root_span = start_check_span(&ctx.telemetry, &ctx.config, claim, is_plan);
    let parent_ctx = root_span.context().cloned();

    let mut lease_guard = CheckLeaseGuard::start(
        ctx.forge.clone(),
        claim.check.id.clone(),
        claim.lease_token.clone(),
        ctx.lease_renew_interval,
    );

    if let Err(err) = validate_claim_for_host(&ctx.config, claim) {
        lease_guard.stop().await;
        report_host_error(
            ctx,
            claim,
            start,
            &format!("host-rejected-{}", sanitize_component(&claim.check.id)),
            &err,
            parent_ctx.as_ref(),
            &pool,
        )
        .await;
        finish_host_root_span(ctx, &mut root_span, is_plan, tier, &pool, Err(&err));
        return Err(err);
    }

    let work_root = host_work_root(&ctx.config);
    let mut ws = match HostWorkspace::create(&work_root, &claim.check.id) {
        Ok(ws) => ws,
        Err(err) => {
            lease_guard.stop().await;
            report_host_error(
                ctx,
                claim,
                start,
                &format!("host-init-{}", sanitize_component(&claim.check.id)),
                &err,
                parent_ctx.as_ref(),
                &pool,
            )
            .await;
            finish_host_root_span(ctx, &mut root_span, is_plan, tier, &pool, Err(&err));
            return Err(err);
        }
    };
    let snapshot_id = ws.snapshot_id.clone();

    let outcome = if is_plan {
        run_plan_on_host(
            ctx,
            &ws,
            claim,
            start,
            &mut lease_guard,
            parent_ctx.as_ref(),
            &pool,
        )
        .await
        .map(|()| CheckResult::Passed)
    } else {
        run_task_on_host(
            ctx,
            &ws,
            claim,
            start,
            &mut lease_guard,
            parent_ctx.as_ref(),
            &mut root_span,
            &pool,
        )
        .await
    };

    ws.cleanup().await;
    lease_guard.stop().await;

    match outcome {
        Ok(result) => {
            finish_host_root_span(ctx, &mut root_span, is_plan, tier, &pool, Ok(&result));
            Ok(())
        }
        Err(err) => {
            report_host_error(
                ctx,
                claim,
                start,
                &snapshot_id,
                &err,
                parent_ctx.as_ref(),
                &pool,
            )
            .await;
            finish_host_root_span(ctx, &mut root_span, is_plan, tier, &pool, Err(&err));
            Err(err)
        }
    }
}

fn finish_host_root_span(
    ctx: &HostContext,
    root_span: &mut crate::telemetry::SpanRecorder,
    is_plan: bool,
    tier: &str,
    pool: &str,
    outcome: Result<&CheckResult, &Error>,
) {
    let outcome_str = match outcome {
        Ok(res) => {
            let s = check_result_outcome(res);
            if *res != CheckResult::Passed {
                root_span.set_error(format!("check finished with outcome {s}"));
            }
            s
        }
        Err(err) => {
            root_span.set_error(err.to_string());
            "errored"
        }
    };
    root_span.set_str("ci.check.outcome", outcome_str);
    let dur = root_span.elapsed_secs();
    if is_plan {
        ctx.telemetry.record_plan_duration(dur, pool, outcome_str);
    } else {
        ctx.telemetry
            .record_check_metrics(dur, tier, pool, "host", outcome_str, false);
    }
}

async fn report_host_error(
    ctx: &HostContext,
    claim: &CheckClaim,
    start: Instant,
    snapshot_id: &str,
    err: &Error,
    parent_ctx: Option<&TraceContext>,
    pool: &str,
) {
    if matches!(err, Error::UnconfirmedReport(_)) {
        return;
    }
    let mut report_span = ctx.telemetry.start_span("ci.check.report", parent_ctx);
    let toolchain = claim.toolchain.clone().or_else(|| {
        if claim.image_digest.is_some() {
            None
        } else {
            ctx.config.toolchain_digest.clone()
        }
    });
    if let Err(rep_err) = ctx
        .forge
        .report_check(
            &claim.check.id,
            ReportCheckInput {
                lease_token: claim.lease_token.clone(),
                result: CheckResult::Errored,
                summary: format!("runner error: {err}"),
                runner_seconds: elapsed_seconds(start),
                provision_seconds: None,
                transfer_seconds: None,
                command_seconds: None,
                image_digest: claim.image_digest.clone(),
                toolchain,
                platform: Some(
                    claim
                        .platform
                        .clone()
                        .unwrap_or_else(|| ctx.config.platform.clone()),
                ),
                evidence: AttestationEvidence {
                    fetched_sha: claim.sha.clone(),
                    snapshot: snapshot_id.to_string(),
                    sandbox: String::from(HOST_SANDBOX_LABEL),
                },
                outputs: Vec::new(),
                test_timings: None,
            },
        )
        .await
    {
        report_span.set_error(rep_err.to_string());
    }
    ctx.telemetry
        .record_phase_duration(report_span.elapsed_secs(), "check.report", pool, false);
    report_span.end();
}

#[allow(clippy::too_many_arguments)]
async fn run_plan_on_host(
    ctx: &HostContext,
    ws: &HostWorkspace,
    claim: &CheckClaim,
    start: Instant,
    lease_guard: &mut CheckLeaseGuard,
    parent_ctx: Option<&TraceContext>,
    pool: &str,
) -> Result<(), Error> {
    let timeout_secs = u64::try_from(claim.timeout_seconds.unwrap_or(1800).max(1)).unwrap_or(1800);
    stage_repo_on_host_traced(ctx, &ws.repo, claim, parent_ctx, pool).await?;

    let mut exec_span = ctx.telemetry.start_span("ci.task.execute", parent_ctx);
    let empty_env = BTreeMap::new();
    let mut env = build_host_env(&ws.root, &ctx.config.host_env_allow, &empty_env);
    apply_task_trace_env(
        &mut env,
        exec_span.traceparent().as_deref(),
        ctx.telemetry.task_otel_endpoint(),
    );
    let argv = vec![
        ctx.config.plan_bin.clone(),
        String::from("tasks"),
        String::from("plan"),
        claim.sha.clone(),
        String::from("--file"),
        ctx.config.task_file.clone(),
    ];
    let exec_res =
        run_host_command_capture_stdout(&argv, &ws.repo, &env, Duration::from_secs(timeout_secs))
            .await;
    let exec = match exec_res {
        Ok(res) => res,
        Err(err) => {
            exec_span.set_error(err.to_string());
            ctx.telemetry.record_phase_duration(
                exec_span.elapsed_secs(),
                "task.execute",
                pool,
                false,
            );
            exec_span.end();
            return Err(err);
        }
    };

    if exec.state != "exited" || exec.exit_code != Some(0) {
        let msg = format!(
            "plan command failed (state={}, exit_code={:?}): {}",
            exec.state,
            exec.exit_code,
            tail_lines(&exec.stderr, 20)
        );
        exec_span.set_error(&msg);
        ctx.telemetry
            .record_phase_duration(exec_span.elapsed_secs(), "task.execute", pool, false);
        exec_span.end();
        return Err(Error::Execution(msg));
    }
    ctx.telemetry
        .record_phase_duration(exec_span.elapsed_secs(), "task.execute", pool, false);
    exec_span.end();

    let task_file_path = ws.repo.join(&ctx.config.task_file);
    let file_bytes = tokio::fs::read(&task_file_path).await?;
    let plan = decode_plan(&exec.stdout)?;
    let file = decode_file(&file_bytes)?;

    let _ = ctx.store.put_plan(&claim.sha, &exec.stdout).await;

    let forge_plan = translate_plan(&plan, &file, &ctx.config, claim)?;

    lease_guard.stop().await;

    let toolchain = claim
        .toolchain
        .clone()
        .or_else(|| ctx.config.toolchain_digest.clone());
    let mut report_span = ctx.telemetry.start_span("ci.check.report", parent_ctx);
    let report_res = ctx
        .forge
        .report_plan(
            &claim.check.id,
            ReportPlanInput {
                lease_token: claim.lease_token.clone(),
                image_digest: None,
                toolchain,
                platform: Some(
                    claim
                        .platform
                        .clone()
                        .unwrap_or_else(|| ctx.config.platform.clone()),
                ),
                runner_seconds: elapsed_seconds(start),
                evidence: AttestationEvidence {
                    fetched_sha: claim.sha.clone(),
                    snapshot: ws.snapshot_id.clone(),
                    sandbox: String::from(HOST_SANDBOX_LABEL),
                },
                plan: forge_plan,
            },
        )
        .await;
    if let Err(ref err) = report_res {
        report_span.set_error(err.to_string());
    }
    ctx.telemetry
        .record_phase_duration(report_span.elapsed_secs(), "check.report", pool, false);
    report_span.end();
    let _ = report_res?;
    Ok(())
}

#[allow(clippy::too_many_arguments)]
async fn run_task_on_host(
    ctx: &HostContext,
    ws: &HostWorkspace,
    claim: &CheckClaim,
    start: Instant,
    lease_guard: &mut CheckLeaseGuard,
    parent_ctx: Option<&TraceContext>,
    root_span: &mut SpanRecorder,
    pool: &str,
) -> Result<CheckResult, Error> {
    let timeout_secs = u64::try_from(claim.timeout_seconds.unwrap_or(1800).max(1)).unwrap_or(1800);
    stage_repo_on_host_traced(ctx, &ws.repo, claim, parent_ctx, pool).await?;

    let task_file_path = ws.repo.join(&ctx.config.task_file);
    let file_bytes = tokio::fs::read(&task_file_path).await?;
    let file = decode_file(&file_bytes)?;
    let cached_plan = load_cached_plan(&ctx.store, &claim.sha).await;
    let spec_name = claim_task_name(claim);
    let spec = resolve_task_spec(spec_name, &file, cached_plan.as_ref())?;
    if spec.run.is_empty() {
        return Err(Error::Execution(format!(
            "task {:?} has empty run argv",
            spec_name
        )));
    }

    restore_uses_on_host_traced(ctx, ws, claim, parent_ctx, pool).await?;

    let mut task_env = spec.env.clone();
    apply_shard_env(&mut task_env, claim);
    if let Some(hints) = claim.test_timings.as_ref().filter(|h| !h.is_empty()) {
        let map: BTreeMap<&str, i64> = hints
            .iter()
            .map(|h| (h.key.as_str(), h.duration_ms))
            .collect();
        let payload = serde_json::to_vec(&map)
            .map_err(|err| Error::Execution(format!("failed to serialize test timings: {err}")))?;
        let timings_path = ws.root.join(".task-timings.json");
        tokio::fs::write(&timings_path, &payload).await?;
        task_env
            .entry("TASK_TEST_TIMINGS".into())
            .or_insert_with(|| timings_path.to_string_lossy().into_owned());
    }

    let mut exec_span = ctx.telemetry.start_span("ci.task.execute", parent_ctx);
    let mut env = build_host_env(&ws.root, &ctx.config.host_env_allow, &task_env);
    apply_task_trace_env(
        &mut env,
        exec_span.traceparent().as_deref(),
        ctx.telemetry.task_otel_endpoint(),
    );
    let streamer = CheckLogStreamer::new(
        ctx.forge.clone(),
        claim.check.id.clone(),
        claim.lease_token.clone(),
    );
    let exec_res = run_host_command_combined_logs(
        &spec.run,
        &ws.repo,
        &env,
        Duration::from_secs(timeout_secs),
        Some((streamer, ctx.log_flush_interval)),
    )
    .await;
    let exec = match exec_res {
        Ok(res) => res,
        Err(err) => {
            exec_span.set_error(err.to_string());
            ctx.telemetry.record_phase_duration(
                exec_span.elapsed_secs(),
                "task.execute",
                pool,
                false,
            );
            exec_span.end();
            return Err(err);
        }
    };

    let mut result = match (exec.state.as_str(), exec.exit_code) {
        ("exited", Some(0)) => CheckResult::Passed,
        ("exited", _) => CheckResult::Failed,
        _ => CheckResult::Errored,
    };
    if result != CheckResult::Passed {
        exec_span.set_error(format!(
            "task exited with state={} exit_code={:?}",
            exec.state, exec.exit_code
        ));
    }
    ctx.telemetry
        .record_phase_duration(exec_span.elapsed_secs(), "task.execute", pool, false);
    exec_span.end();

    let mut report_eval: Option<TestReportEvaluation> = None;
    if !spec.test_reports.is_empty() && matches!(result, CheckResult::Passed | CheckResult::Failed)
    {
        let repo_dir = ws.repo.clone();
        let report_specs = spec.test_reports.clone();
        let eval = tokio::task::spawn_blocking(move || {
            evaluate_test_reports_in_dir(&repo_dir, &report_specs)
        })
        .await
        .map_err(|err| Error::Execution(format!("evaluating host test reports: {err}")))??;
        if result == CheckResult::Passed && !eval.violations.is_empty() {
            result = CheckResult::Failed;
        }
        record_test_report_telemetry(&ctx.telemetry, root_span, &eval);
        report_eval = Some(eval);
    }

    let mut outputs = Vec::new();
    if result == CheckResult::Passed {
        outputs = collect_outputs_on_host_traced(ctx, ws, &spec.outputs, parent_ctx, pool).await?;
    }

    let mut summary = format_host_summary(&exec.state, exec.exit_code, &exec.logs);
    if let Some(ref eval) = report_eval {
        summary.push('\n');
        summary.push_str(&format_test_report_summary(eval));
    }

    lease_guard.stop().await;

    let toolchain = claim
        .toolchain
        .clone()
        .or_else(|| ctx.config.toolchain_digest.clone());
    let test_timings: Option<Vec<TestCaseTiming>> = report_eval
        .as_ref()
        .filter(|eval| !eval.timings.is_empty())
        .map(|eval| {
            eval.timings
                .iter()
                .map(|t| TestCaseTiming {
                    key: t.key.clone(),
                    duration_ms: i64::try_from(t.duration_ms).unwrap_or(86_400_000),
                    outcome: t.outcome.clone(),
                })
                .collect()
        });
    let mut report_span = ctx.telemetry.start_span("ci.check.report", parent_ctx);
    let report_res = ctx
        .forge
        .report_check(
            &claim.check.id,
            ReportCheckInput {
                lease_token: claim.lease_token.clone(),
                result,
                summary,
                runner_seconds: elapsed_seconds(start),
                provision_seconds: Some(0),
                transfer_seconds: None,
                command_seconds: None,
                image_digest: None,
                toolchain,
                platform: Some(
                    claim
                        .platform
                        .clone()
                        .unwrap_or_else(|| ctx.config.platform.clone()),
                ),
                evidence: AttestationEvidence {
                    fetched_sha: claim.sha.clone(),
                    snapshot: ws.snapshot_id.clone(),
                    sandbox: String::from(HOST_SANDBOX_LABEL),
                },
                outputs,
                test_timings,
            },
        )
        .await;
    if let Err(ref err) = report_res {
        report_span.set_error(err.to_string());
    }
    ctx.telemetry
        .record_phase_duration(report_span.elapsed_secs(), "check.report", pool, false);
    report_span.end();
    let _ = report_res?;
    Ok(result)
}

async fn stage_repo_on_host_traced(
    ctx: &HostContext,
    repo_dir: &Path,
    claim: &CheckClaim,
    parent_ctx: Option<&TraceContext>,
    pool: &str,
) -> Result<(), Error> {
    let mut span = ctx.telemetry.start_span("ci.bundle.fetch", parent_ctx);
    span.set_bool("ci.cache.hit", false);
    span.set_int("ci.transfer.bytes", 0);
    let res = stage_repo_on_host(ctx, repo_dir, claim).await;
    if let Err(ref err) = res {
        span.set_error(err.to_string());
    }
    ctx.telemetry
        .record_phase_duration(span.elapsed_secs(), "bundle.fetch", pool, false);
    span.end();
    res
}

async fn load_cached_plan(store: &Arc<dyn OutputStore>, sha: &str) -> Option<Plan> {
    let bytes = store.get_plan(sha).await.ok()??;
    decode_plan(&bytes).ok()
}

async fn stage_repo_on_host(
    ctx: &HostContext,
    repo_dir: &Path,
    claim: &CheckClaim,
) -> Result<(), Error> {
    let git_dir = ctx.config.output_store.join("git");
    let repo_slug = sanitize_component(&claim.repository);
    let clone_url = claim.git_clone_url.clone();
    let sha = claim.sha.clone();
    let base_ref = normalize_base_ref(claim.base_ref.as_deref());
    let base_sha = claim
        .base_sha
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_string);
    let forge_token = ctx.config.forge_token.clone();
    let repo_dir_owned = repo_dir.to_path_buf();

    let lock = {
        let mut locks = ctx.repo_locks.lock().await;
        Arc::clone(
            locks
                .entry(repo_slug.clone())
                .or_insert_with(|| Arc::new(Mutex::new(()))),
        )
    };
    let guard = lock.lock_owned().await;

    let fetched_base_branch = tokio::task::spawn_blocking(move || {
        let _hold_guard = guard;
        fetch_from_host_mirror(
            &git_dir,
            &repo_slug,
            &repo_dir_owned,
            &clone_url,
            &sha,
            base_ref.as_deref(),
            base_sha.as_deref(),
            forge_token.as_deref(),
        )
    })
    .await
    .map_err(|err| Error::Execution(format!("host git stage task failed: {err}")))??;

    // Checkout runs outside the per-repo mirror lock so concurrent checks
    // for the same repository check out their working trees in parallel.
    let repo_checkout = repo_dir.to_path_buf();
    let expected_sha = claim.sha.clone();
    let _ = fetched_base_branch;
    tokio::task::spawn_blocking(move || checkout_staged_repo(&repo_checkout, &expected_sha))
        .await
        .map_err(|err| Error::Execution(format!("host git checkout task failed: {err}")))?
}

#[allow(clippy::too_many_arguments)]
fn fetch_from_host_mirror(
    git_dir: &Path,
    repo_slug: &str,
    repo_dir: &Path,
    clone_url: &str,
    sha: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
    forge_token: Option<&str>,
) -> Result<Option<String>, Error> {
    fs::create_dir_all(git_dir)?;
    let mirror_dir = git_dir.join(format!("{repo_slug}.git"));
    if !mirror_dir.exists() {
        run_host_git(&["init", "--bare", "-q"], Some(&mirror_dir), true)?;
    }
    let mirror_str = mirror_dir.to_string_lossy().into_owned();
    let mut auth_args: Vec<String> = Vec::new();
    if let Some(tok) = forge_token.filter(|t| !t.is_empty()) {
        auth_args.push("-c".to_string());
        auth_args.push(format!("http.extraHeader=Authorization: Bearer {tok}"));
    }

    ensure_commit_in_mirror(&mirror_str, &auth_args, clone_url, sha, None)?;
    let resolved_base =
        resolve_base_commit_in_mirror(&mirror_str, &auth_args, clone_url, base_ref, base_sha);
    let base_branch = resolved_base
        .as_ref()
        .map(|_| base_ref.unwrap_or("main").to_string());

    let repo_dir_buf = repo_dir.to_path_buf();
    run_host_git(&["init", "-q"], Some(&repo_dir_buf), true)?;
    let repo_str = repo_dir.to_string_lossy().into_owned();

    run_host_git_vec(&[
        "-C".into(),
        mirror_str.clone(),
        "update-ref".into(),
        BUNDLE_HEAD_REF.into(),
        sha.into(),
    ])?;

    let mut temp_refs = vec![BUNDLE_HEAD_REF.to_string()];
    let mut fetch_refspecs = vec![format!("+{BUNDLE_HEAD_REF}:{BUNDLE_HEAD_REF}")];
    if let (Some(ref bsha), Some(ref branch)) = (&resolved_base, &base_branch) {
        run_host_git_vec(&[
            "-C".into(),
            mirror_str.clone(),
            "update-ref".into(),
            BUNDLE_BASE_REF.into(),
            bsha.clone(),
        ])?;
        temp_refs.push(BUNDLE_BASE_REF.to_string());
        fetch_refspecs.push(format!("+{BUNDLE_BASE_REF}:refs/remotes/origin/{branch}"));
    }

    let mut fetch_args = vec![
        "-c".into(),
        "safe.directory=*".into(),
        "-C".into(),
        repo_str,
        "fetch".into(),
        "-q".into(),
        "--no-tags".into(),
        mirror_str.clone(),
    ];
    fetch_args.extend(fetch_refspecs);
    let fetch_res = run_host_git_vec(&fetch_args);

    for r in &temp_refs {
        let _ = run_host_git_vec(&[
            "-C".into(),
            mirror_str.clone(),
            "update-ref".into(),
            "-d".into(),
            r.clone(),
        ]);
    }
    fetch_res?;
    Ok(base_branch)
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

async fn restore_uses_on_host_traced(
    ctx: &HostContext,
    ws: &HostWorkspace,
    claim: &CheckClaim,
    parent_ctx: Option<&TraceContext>,
    pool: &str,
) -> Result<(), Error> {
    let mut span = ctx.telemetry.start_span("ci.outputs.restore", parent_ctx);
    let res = restore_uses_on_host(ctx, ws, claim).await;
    match res {
        Ok((artifact_count, total_bytes)) => {
            span.set_int(
                "ci.artifact.count",
                i64::try_from(artifact_count).unwrap_or(i64::MAX),
            );
            span.set_int(
                "ci.transfer.bytes",
                i64::try_from(total_bytes).unwrap_or(i64::MAX),
            );
            ctx.telemetry.record_phase_duration(
                span.elapsed_secs(),
                "outputs.restore",
                pool,
                false,
            );
            if total_bytes > 0 {
                ctx.telemetry
                    .record_transfer_bytes(total_bytes, "outputs.restore", false);
            }
            span.end();
            Ok(())
        }
        Err(err) => {
            span.set_error(err.to_string());
            ctx.telemetry.record_phase_duration(
                span.elapsed_secs(),
                "outputs.restore",
                pool,
                false,
            );
            span.end();
            Err(err)
        }
    }
}

async fn restore_uses_on_host(
    ctx: &HostContext,
    ws: &HostWorkspace,
    claim: &CheckClaim,
) -> Result<(usize, u64), Error> {
    let uses = claim.uses.as_deref().unwrap_or(&[]);
    let (unique_blobs, scalar_files) = partition_claim_uses(uses);
    let artifact_count = unique_blobs.len() + scalar_files.len();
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
        return Ok((artifact_count, total_bytes));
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

    Ok((artifact_count, total_bytes))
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

async fn collect_outputs_on_host_traced(
    ctx: &HostContext,
    ws: &HostWorkspace,
    declared: &[Output],
    parent_ctx: Option<&TraceContext>,
    pool: &str,
) -> Result<Vec<ReportCheckOutputInput>, Error> {
    let mut span = ctx.telemetry.start_span("ci.outputs.upload", parent_ctx);
    let res = collect_outputs_on_host(ctx, ws, declared).await;
    match res {
        Ok((outputs, total_bytes)) => {
            span.set_int(
                "ci.artifact.count",
                i64::try_from(outputs.len()).unwrap_or(i64::MAX),
            );
            span.set_int(
                "ci.transfer.bytes",
                i64::try_from(total_bytes).unwrap_or(i64::MAX),
            );
            ctx.telemetry
                .record_phase_duration(span.elapsed_secs(), "outputs.upload", pool, false);
            if total_bytes > 0 {
                ctx.telemetry
                    .record_transfer_bytes(total_bytes, "outputs.upload", false);
            }
            span.end();
            Ok(outputs)
        }
        Err(err) => {
            span.set_error(err.to_string());
            ctx.telemetry
                .record_phase_duration(span.elapsed_secs(), "outputs.upload", pool, false);
            span.end();
            Err(err)
        }
    }
}

async fn collect_outputs_on_host(
    ctx: &HostContext,
    ws: &HostWorkspace,
    declared: &[Output],
) -> Result<(Vec<ReportCheckOutputInput>, u64), Error> {
    let mut out = Vec::with_capacity(declared.len());
    let mut total_bytes: u64 = 0;
    for decl in declared {
        match decl.kind.as_str() {
            OUTPUT_PATHS | "" => {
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
                total_bytes = total_bytes.saturating_add(size_bytes);
                let store_res = ctx
                    .store
                    .put_blob_from_file(&blob_digest, &tmp_archive)
                    .await;
                let _ = fs::remove_file(&tmp_archive);
                let _ = fs::remove_file(&manifest_path);
                store_res?;

                out.push(ReportCheckOutputInput {
                    name: decl.name.clone(),
                    kind: OutputKind::Paths,
                    value: format!("blob:{blob_digest}"),
                    content_digest: Some(content_digest),
                });
            }
            OUTPUT_VALUE => {
                let path = ws.task_outputs.join(&decl.name);
                let bytes = tokio::fs::read(&path).await.map_err(|err| {
                    Error::Execution(format!(
                        "reading value output {:?} from {}: {err}",
                        decl.name,
                        path.display()
                    ))
                })?;
                total_bytes =
                    total_bytes.saturating_add(u64::try_from(bytes.len()).unwrap_or(u64::MAX));
                let value = String::from_utf8_lossy(&bytes)
                    .trim_end_matches(['\r', '\n'])
                    .to_string();
                let digest = digest_value(&value);
                out.push(ReportCheckOutputInput {
                    name: decl.name.clone(),
                    kind: OutputKind::Value,
                    value,
                    content_digest: Some(digest),
                });
            }
            OUTPUT_IMAGE => {
                let path = ws.task_outputs.join(&decl.name);
                let bytes = tokio::fs::read(&path).await.map_err(|err| {
                    Error::Execution(format!(
                        "reading image output {:?} from {}: {err}",
                        decl.name,
                        path.display()
                    ))
                })?;
                total_bytes =
                    total_bytes.saturating_add(u64::try_from(bytes.len()).unwrap_or(u64::MAX));
                let raw = String::from_utf8_lossy(&bytes);
                let canonical = digest_image(&raw)?;
                out.push(ReportCheckOutputInput {
                    name: decl.name.clone(),
                    kind: OutputKind::Image,
                    value: canonical.clone(),
                    content_digest: Some(canonical),
                });
            }
            other => {
                return Err(Error::Execution(format!(
                    "unsupported output kind {other:?} for output {:?}",
                    decl.name
                )));
            }
        }
    }
    Ok((out, total_bytes))
}

fn pack_and_digest_host_paths(
    repo_dir: &Path,
    paths: &[String],
    manifest_path: &Path,
    archive_path: &Path,
) -> Result<String, Error> {
    let content_digest = digest_paths(repo_dir, paths)?;
    let matched = collect_matching_paths(repo_dir, paths)?;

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

fn format_host_summary(state: &str, exit_code: Option<i64>, logs: &str) -> String {
    let head = format!(
        "state={state} exit_code={} executor=host",
        exit_code
            .map(|c| c.to_string())
            .unwrap_or_else(|| "none".to_string()),
    );
    let succeeded = state == "exited" && exit_code == Some(0);
    let tail = format_log_tail(succeeded, logs);
    if tail.is_empty() {
        head
    } else {
        format!("{head}\n{tail}")
    }
}

fn elapsed_seconds(start: Instant) -> i64 {
    i64::try_from(start.elapsed().as_secs().max(1)).unwrap_or(i64::MAX)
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
