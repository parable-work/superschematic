pub(crate) mod check;
mod claims;
mod compiler_cache;
mod git;
mod path_batch;
mod poll;
mod provision;
mod report;
mod sandbox;
mod scripts;

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;

use superschematic_tasks::{digest_paths, digest_value, File, Output, Plan, TestReport};
use tokio::sync::Mutex;
use tokio::time::MissedTickBehavior;

use crate::bundle_cache::{BundleCacheStats, RepoBundleCache};
use crate::config::{ExecutorMode, RunnerConfig, RunnerServiceStatus};
use crate::error::Error;
use crate::forge::{CheckClaim, ForgeClient, RegisterRunnerInput};
use crate::health::RunnerStateHandle;
use crate::host_exec::{host_work_root, HOST_SANDBOX_LABEL};
use crate::log_stream::DEFAULT_LIVE_LOG_FLUSH_INTERVAL;
use crate::pods::{
    execution_has_attestation, CreateTemplateInput, ExecutionView, PodResourcesInput, PodsClient,
};
use crate::restore::{
    ArchiveDownloads, DEFAULT_ARCHIVE_CACHE_MAX_BYTES, DEFAULT_ARCHIVE_CACHE_MAX_ENTRIES,
};
use crate::store::{open_output_store_with_auth, LocalFileStore, OutputStore};
use crate::telemetry::Telemetry;

pub(crate) use git::{
    ensure_commit_in_mirror_with_depth, normalize_base_ref,
    resolve_base_commit_in_mirror_with_depth, run_host_git, run_host_git_vec,
};
pub use scripts::{build_pack_paths_script, build_shallow_checkout_script, build_task_run_script};
pub(crate) use scripts::{shell_glob, shell_quote};

/// Both executors keep only a bounded tail for diagnostics. Live logs go to the forge.
pub(crate) const MAX_CAPTURED_LOG_BYTES: usize = 256 * 1024;
const LEASE_RENEW_INTERVAL: Duration = Duration::from_secs(15);
pub(crate) const ARCHIVE_SIZE_MARKER: &str = "__TASKS_RUNNER_ARCHIVE_BYTES__=";
pub(crate) const RESTORE_MAX_CONCURRENCY: usize = 8;
pub(crate) const BUNDLE_HEAD_REF: &str = "refs/tasks/head";
pub(crate) const BUNDLE_BASE_REF: &str = "refs/tasks/base";

/// Stateful CI runner orchestrating the concurrent forge claim pool and
/// sandbox or native host executions.
pub struct Runner {
    config: RunnerConfig,
    forge: ForgeClient,
    pods: Option<PodsClient>,
    store: Arc<dyn OutputStore>,
    runner_id: Option<String>,
    template_id: Option<String>,
    sandbox_profile: String,
    state: RunnerStateHandle,
    runner_heartbeat_interval: Duration,
    lease_renew_interval: Duration,
    log_flush_interval: Duration,
    templates: Arc<Mutex<BTreeMap<String, String>>>,
    repo_locks: Arc<Mutex<BTreeMap<String, Arc<Mutex<()>>>>>,
    bundle_cache: Arc<RepoBundleCache>,
    downloads: Arc<ArchiveDownloads>,
    telemetry: Telemetry,
}

/// Preserve the accepted request. A compatibility retry can drop resources.
struct ProvisionedPod {
    id: String,
    resources: Option<PodResourcesInput>,
}

impl ProvisionedPod {
    // Use the allocation Pods accepted, including compatibility fallbacks.
    // Never let Git size the worker pool from the node's CPU count.
    fn checkout_workers(&self) -> i64 {
        let millis = self
            .resources
            .as_ref()
            .and_then(|r| r.vcpu_millis)
            .unwrap_or_default();
        (millis / 1000).clamp(1, 4)
    }

    fn apply_task_hints(&self, env: &mut BTreeMap<String, String>) {
        let Some(resources) = &self.resources else {
            return;
        };
        if let Some(millis) = resources.vcpu_millis {
            env.entry("TASK_CPU_CORES".into())
                .or_insert_with(|| (millis / 1000).to_string());
        }
        if let Some(mib) = resources.memory_mib {
            env.entry("TASK_MEMORY_MIB".into())
                .or_insert_with(|| mib.to_string());
        }
    }
}

/// Immutable shared context cloned into each concurrent check execution task.
#[derive(Clone)]
pub(crate) struct WorkerContext {
    pub(crate) config: RunnerConfig,
    pub(crate) forge: ForgeClient,
    pods: Option<PodsClient>,
    pub(crate) store: Arc<dyn OutputStore>,
    downloads: Arc<ArchiveDownloads>,
    default_template_id: Option<String>,
    sandbox_profile: String,
    lease_renew_interval: Duration,
    pub(crate) log_flush_interval: Duration,
    templates: Arc<Mutex<BTreeMap<String, String>>>,
    pub(crate) repo_locks: Arc<Mutex<BTreeMap<String, Arc<Mutex<()>>>>>,
    bundle_cache: Arc<RepoBundleCache>,
    pub(crate) telemetry: Telemetry,
}

/// Background lease-renewal guard scoped to a single claimed check.
///
/// Renews the check lease throughout pod provisioning, readiness polling,
/// repository staging, output restoration, execution, and output collection.
/// Call [`Self::stop`] right before reporting the check so an in-flight
/// heartbeat never races with lease release.
pub(crate) struct CheckLeaseGuard {
    cancel_tx: Option<tokio::sync::oneshot::Sender<()>>,
    handle: Option<tokio::task::JoinHandle<()>>,
}

impl CheckLeaseGuard {
    pub(crate) fn start(
        forge: ForgeClient,
        check_id: String,
        lease_token: String,
        interval: Duration,
    ) -> Self {
        let interval = interval.max(Duration::from_millis(1));
        let (cancel_tx, mut cancel_rx) = tokio::sync::oneshot::channel();
        let handle = tokio::spawn(async move {
            let mut ticker = tokio::time::interval(interval);
            ticker.set_missed_tick_behavior(MissedTickBehavior::Delay);
            // Consume the immediate tick so renewals happen after each full interval.
            ticker.tick().await;
            loop {
                tokio::select! {
                    biased;
                    _ = &mut cancel_rx => break,
                    _ = ticker.tick() => {
                        tokio::select! {
                            biased;
                            _ = &mut cancel_rx => break,
                            _ = forge.heartbeat_check(&check_id, &lease_token) => {}
                        }
                    }
                }
            }
        });
        Self {
            cancel_tx: Some(cancel_tx),
            handle: Some(handle),
        }
    }

    pub(crate) async fn stop(&mut self) {
        if let Some(tx) = self.cancel_tx.take() {
            let _ = tx.send(());
        }
        if let Some(handle) = self.handle.take() {
            let _ = handle.await;
        }
    }
}

impl Drop for CheckLeaseGuard {
    fn drop(&mut self) {
        if let Some(tx) = self.cancel_tx.take() {
            let _ = tx.send(());
        }
        if let Some(handle) = self.handle.take() {
            handle.abort();
        }
    }
}

#[derive(Debug, Clone)]
pub(crate) struct ResolvedTaskSpec {
    rust_inputs: bool,
    pub(crate) run: Vec<String>,
    pub(crate) env: BTreeMap<String, String>,
    pub(crate) outputs: Vec<Output>,
    pub(crate) test_reports: Vec<TestReport>,
}

impl Runner {
    /// Creates a runner from `config`.
    pub fn new(config: RunnerConfig) -> Result<Self, Error> {
        let forge = ForgeClient::new(config.forge_url.clone(), config.forge_token.clone())?;
        let pods = match config.executor {
            ExecutorMode::Sandbox => {
                if config.pods_url.trim().is_empty() {
                    return Err(Error::Config(
                        "--pods-url is required for --executor sandbox".into(),
                    ));
                }
                Some(PodsClient::new(
                    config.pods_url.clone(),
                    config.pods_token.clone(),
                )?)
            }
            ExecutorMode::Host => None,
        };
        let store = open_output_store_with_auth(
            config.output_store_url.as_deref(),
            &config.output_store,
            config.output_store_token.as_deref(),
            config.gcs_metadata_url.as_deref(),
        )?;
        let sandbox_profile = match config.executor {
            ExecutorMode::Sandbox => String::from("default"),
            ExecutorMode::Host => String::from(HOST_SANDBOX_LABEL),
        };
        let state = RunnerStateHandle::from_config(&config);
        Ok(Self {
            config,
            forge,
            pods,
            store,
            runner_id: None,
            template_id: None,
            sandbox_profile,
            state,
            runner_heartbeat_interval: LEASE_RENEW_INTERVAL,
            lease_renew_interval: LEASE_RENEW_INTERVAL,
            log_flush_interval: DEFAULT_LIVE_LOG_FLUSH_INTERVAL,
            templates: Arc::new(Mutex::new(BTreeMap::new())),
            repo_locks: Arc::new(Mutex::new(BTreeMap::new())),
            bundle_cache: Arc::new(RepoBundleCache::new()),
            downloads: Arc::new(ArchiveDownloads::with_cache_budget(
                DEFAULT_ARCHIVE_CACHE_MAX_ENTRIES,
                DEFAULT_ARCHIVE_CACHE_MAX_BYTES,
            )),
            telemetry: Telemetry::from_env(),
        })
    }

    /// Creates a runner with custom forge and pods clients (useful in tests).
    pub fn with_clients(config: RunnerConfig, forge: ForgeClient, pods: PodsClient) -> Self {
        let store = open_output_store_with_auth(
            config.output_store_url.as_deref(),
            &config.output_store,
            config.output_store_token.as_deref(),
            config.gcs_metadata_url.as_deref(),
        )
        .unwrap_or_else(|_| Arc::new(LocalFileStore::new(&config.output_store)));
        Self::with_clients_and_store(config, forge, pods, store)
    }

    /// Creates a runner with custom forge and pods clients and output store (useful in tests).
    pub fn with_clients_and_store(
        config: RunnerConfig,
        forge: ForgeClient,
        pods: PodsClient,
        store: Arc<dyn OutputStore>,
    ) -> Self {
        let sandbox_profile = match config.executor {
            ExecutorMode::Sandbox => String::from("default"),
            ExecutorMode::Host => String::from(HOST_SANDBOX_LABEL),
        };
        let state = RunnerStateHandle::from_config(&config);
        Self {
            config,
            forge,
            pods: Some(pods),
            store,
            runner_id: None,
            template_id: None,
            sandbox_profile,
            state,
            runner_heartbeat_interval: LEASE_RENEW_INTERVAL,
            lease_renew_interval: LEASE_RENEW_INTERVAL,
            log_flush_interval: DEFAULT_LIVE_LOG_FLUSH_INTERVAL,
            templates: Arc::new(Mutex::new(BTreeMap::new())),
            repo_locks: Arc::new(Mutex::new(BTreeMap::new())),
            bundle_cache: Arc::new(RepoBundleCache::new()),
            downloads: Arc::new(ArchiveDownloads::with_cache_budget(
                DEFAULT_ARCHIVE_CACHE_MAX_ENTRIES,
                DEFAULT_ARCHIVE_CACHE_MAX_BYTES,
            )),
            telemetry: Telemetry::disabled(),
        }
    }

    /// Creates a host-executor runner with a custom forge client and output store
    /// without instantiating a pods client.
    pub fn with_forge_and_store(
        config: RunnerConfig,
        forge: ForgeClient,
        store: Arc<dyn OutputStore>,
    ) -> Self {
        let sandbox_profile = match config.executor {
            ExecutorMode::Sandbox => String::from("default"),
            ExecutorMode::Host => String::from(HOST_SANDBOX_LABEL),
        };
        let state = RunnerStateHandle::from_config(&config);
        Self {
            config,
            forge,
            pods: None,
            store,
            runner_id: None,
            template_id: None,
            sandbox_profile,
            state,
            runner_heartbeat_interval: LEASE_RENEW_INTERVAL,
            lease_renew_interval: LEASE_RENEW_INTERVAL,
            log_flush_interval: DEFAULT_LIVE_LOG_FLUSH_INTERVAL,
            templates: Arc::new(Mutex::new(BTreeMap::new())),
            repo_locks: Arc::new(Mutex::new(BTreeMap::new())),
            bundle_cache: Arc::new(RepoBundleCache::new()),
            downloads: Arc::new(ArchiveDownloads::with_cache_budget(
                DEFAULT_ARCHIVE_CACHE_MAX_ENTRIES,
                DEFAULT_ARCHIVE_CACHE_MAX_BYTES,
            )),
            telemetry: Telemetry::disabled(),
        }
    }

    /// Overrides the runner's OpenTelemetry exporter handle (useful in tests).
    pub fn with_telemetry(mut self, telemetry: Telemetry) -> Self {
        self.telemetry = telemetry;
        self
    }

    /// Returns a reference to this runner's OpenTelemetry handle.
    pub fn telemetry(&self) -> &Telemetry {
        &self.telemetry
    }

    /// Overrides the runner presence interval independently of check leases.
    pub fn with_runner_heartbeat_interval(mut self, interval: Duration) -> Self {
        self.runner_heartbeat_interval = interval.max(Duration::from_millis(1));
        self
    }

    /// Overrides the interval between background check lease heartbeats (useful in tests).
    pub fn with_lease_renew_interval(mut self, interval: Duration) -> Self {
        self.lease_renew_interval = interval;
        self
    }

    /// Overrides the interval between live check-log flushes (useful in tests).
    pub fn with_log_flush_interval(mut self, interval: Duration) -> Self {
        self.log_flush_interval = interval;
        self
    }

    /// Returns a thread-safe handle to live runner health and status state.
    pub fn state_handle(&self) -> RunnerStateHandle {
        self.state.clone()
    }

    /// Returns a snapshot of this runner's service status.
    pub fn status(&self) -> RunnerServiceStatus {
        self.state.snapshot()
    }

    /// Returns cumulative local repository bundle cache statistics.
    pub fn bundle_cache_stats(&self) -> BundleCacheStats {
        self.bundle_cache.stats()
    }

    /// Initializes local directories, prepares executor state (ensuring a pod
    /// template in sandbox mode or creating the host work root in host mode),
    /// and registers this runner with the forge.
    pub async fn bootstrap(&mut self) -> Result<String, Error> {
        fs::create_dir_all(self.config.output_store.join("blobs"))?;
        fs::create_dir_all(self.config.output_store.join("plans"))?;
        fs::create_dir_all(self.config.output_store.join("git"))?;
        fs::create_dir_all(self.config.output_store.join("tmp"))?;

        let template_id = match self.config.executor {
            ExecutorMode::Host => {
                fs::create_dir_all(host_work_root(&self.config))?;
                self.sandbox_profile = String::from(HOST_SANDBOX_LABEL);
                self.template_id = None;
                None
            }
            ExecutorMode::Sandbox => {
                let pods = self
                    .pods
                    .as_ref()
                    .ok_or_else(|| Error::Pods("sandbox executor missing pods client".into()))?;
                if let Ok(caps) = pods.capabilities().await {
                    if let Some(first) = caps.profiles.first() {
                        if !first.profile_id.is_empty() {
                            self.sandbox_profile = first.profile_id.clone();
                        }
                    }
                }

                let id = match &self.config.pods_template_id {
                    Some(id) if !id.is_empty() => id.clone(),
                    _ => {
                        let digest = self.config.plan_image_digest.clone().unwrap_or_else(|| {
                            format!("sha256:{}", digest_value(&self.config.pods_image_ref))
                        });
                        pods.ensure_template(CreateTemplateInput {
                            name: format!("tasks-runner-{}", self.config.name),
                            digest,
                            image_ref: self.config.pods_image_ref.clone(),
                            default_workdir: Some(self.config.workspace_dir.clone()),
                        })
                        .await?
                    }
                };
                self.template_id = Some(id.clone());
                Some(id)
            }
        };

        let runner_id = self
            .forge
            .register(RegisterRunnerInput {
                name: self.config.name.clone(),
                trust_class: self.config.trust_class.clone(),
                labels: self.config.labels.clone(),
                platforms: vec![self.config.platform.clone()],
                cores: i64::from(self.config.cores),
                memory_gb: i64::from(self.config.memory_gb),
                hardware_class: self.config.hardware_class.clone(),
                runtime_class: self.config.runtime_class.clone(),
                storage_tier: self.config.storage_tier.clone(),
            })
            .await?;
        self.runner_id = Some(runner_id.clone());
        self.state
            .set_bootstrapped(runner_id.clone(), template_id, self.sandbox_profile.clone());
        Ok(runner_id)
    }

    fn worker_context(&self) -> Result<Arc<WorkerContext>, Error> {
        if self.config.executor == ExecutorMode::Sandbox {
            if self.pods.is_none() {
                return Err(Error::Pods("sandbox executor missing pods client".into()));
            }
            if self.template_id.is_none() {
                return Err(Error::Pods(
                    "runner not bootstrapped: missing template_id".into(),
                ));
            }
        }
        Ok(Arc::new(WorkerContext {
            config: self.config.clone(),
            forge: self.forge.clone(),
            pods: self.pods.clone(),
            store: Arc::clone(&self.store),
            downloads: Arc::clone(&self.downloads),
            default_template_id: self.template_id.clone(),
            sandbox_profile: self.sandbox_profile.clone(),
            lease_renew_interval: self.lease_renew_interval,
            log_flush_interval: self.log_flush_interval,
            templates: Arc::clone(&self.templates),
            repo_locks: Arc::clone(&self.repo_locks),
            bundle_cache: Arc::clone(&self.bundle_cache),
            telemetry: self.telemetry.clone(),
        }))
    }

    /// Executes one claimed check (either `plan` or a concrete task).
    pub async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        let ctx = self.worker_context()?;
        ctx.execute_claimed_check(claim).await
    }
}

impl WorkerContext {
    fn pods(&self) -> Result<&PodsClient, Error> {
        self.pods
            .as_ref()
            .ok_or_else(|| Error::Pods("sandbox executor missing pods client".into()))
    }

    fn tmp_dir(&self) -> PathBuf {
        self.config.output_store.join("tmp")
    }
}

pub(crate) fn claim_task_name(claim: &CheckClaim) -> &str {
    claim
        .task_name
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or(&claim.check.name)
}

pub(crate) fn apply_shard_env(env: &mut BTreeMap<String, String>, claim: &CheckClaim) {
    if let (Some(idx), Some(total)) = (claim.shard_index, claim.shard_total) {
        if idx >= 1 && total >= 1 {
            let idx_s = idx.to_string();
            let total_s = total.to_string();
            env.insert(String::from("SHARD_INDEX"), idx_s.clone());
            env.insert(String::from("SHARD_TOTAL"), total_s.clone());
            env.insert(String::from("TASK_SHARD_INDEX"), idx_s);
            env.insert(String::from("TASK_SHARD_TOTAL"), total_s);
        }
    }
}

pub(crate) fn resolve_task_spec(
    name: &str,
    file: &File,
    cached_plan: Option<&Plan>,
) -> Result<ResolvedTaskSpec, Error> {
    if let Some(plan) = cached_plan {
        if let Some(pt) = plan.tasks.get(name) {
            if let Some(ref run) = pt.run {
                if !run.is_empty() {
                    return Ok(ResolvedTaskSpec {
                        rust_inputs: pt.inputs.iter().any(|input| input.kind == "rust-crate")
                            || pt.unit_file.rsplit('/').next() == Some("Cargo.toml"),
                        run: run.clone(),
                        env: pt.env.clone().unwrap_or_default(),
                        outputs: pt.outputs.clone().unwrap_or_default(),
                        test_reports: pt.test_reports.clone().unwrap_or_default(),
                    });
                }
            }
        }
    }
    let task = file.tasks.get(name).ok_or_else(|| {
        Error::Execution(format!(
            "task {name:?} not found in task file or cached plan"
        ))
    })?;
    Ok(ResolvedTaskSpec {
        rust_inputs: task.inputs.iter().any(|input| input.kind == "rust-crate"),
        run: task.run.clone(),
        env: task.env.clone(),
        outputs: task.outputs.clone(),
        test_reports: task.test_reports.clone(),
    })
}

pub(crate) struct RestoreBlobJob {
    pub(crate) index: usize,
    pub(crate) hex: String,
    pub(crate) task: String,
    pub(crate) output: String,
    pub(crate) remote_rel: String,
}

pub(crate) fn partition_claim_uses(
    uses: &[crate::forge::ClaimedUsedOutput],
) -> (Vec<RestoreBlobJob>, Vec<(String, Vec<u8>)>) {
    let mut seen_blobs = BTreeSet::new();
    let mut blobs = Vec::new();
    let mut scalars = Vec::new();
    for u in uses {
        let Some(val) = u.value.as_deref() else {
            continue;
        };
        if let Some(hex) = val.strip_prefix("blob:") {
            if seen_blobs.insert(hex.to_string()) {
                let index = blobs.len();
                blobs.push(RestoreBlobJob {
                    index,
                    hex: hex.to_string(),
                    task: u.task.clone(),
                    output: u.output.clone(),
                    remote_rel: format!(".restore-{index}.tar.gz"),
                });
            }
        } else {
            let remote_rel = format!(".task-uses/{}/{}", u.task, u.output);
            let mut payload = val.as_bytes().to_vec();
            if !payload.ends_with(b"\n") {
                payload.push(b'\n');
            }
            scalars.push((remote_rel, payload));
        }
    }
    (blobs, scalars)
}

pub(crate) fn sanitize_component(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        if ch.is_ascii_alphanumeric() || matches!(ch, '-' | '_') {
            out.push(ch);
        } else {
            out.push('_');
        }
    }
    if out.is_empty() {
        String::from("repo")
    } else {
        out
    }
}

/// Unpacks a captured `.tar.gz` output archive into a temporary directory under
/// `tmp_root` and computes its canonical `superschematic_tasks::digest_paths`
/// content digest (independent of file mtimes and gzip header timestamps).
pub fn canonical_paths_digest_from_archive(
    archive_path: &Path,
    paths: &[String],
    tmp_root: &Path,
) -> Result<String, Error> {
    static UNPACK_SEQ: AtomicUsize = AtomicUsize::new(0);
    let seq = UNPACK_SEQ.fetch_add(1, Ordering::Relaxed);
    let unpack_dir = tmp_root.join(format!("unpack-{}-{seq}", std::process::id()));
    let _ = fs::remove_dir_all(&unpack_dir);
    fs::create_dir_all(&unpack_dir)?;
    let extract_res = Command::new("tar")
        .arg("-xzf")
        .arg(archive_path)
        .arg("-C")
        .arg(&unpack_dir)
        .output();
    let digest_res = match extract_res {
        Ok(out) if out.status.success() => digest_paths(&unpack_dir, paths).map_err(Error::from),
        Ok(out) => Err(Error::Execution(format!(
            "failed to unpack output archive {}: {}",
            archive_path.display(),
            String::from_utf8_lossy(&out.stderr).trim()
        ))),
        Err(err) => Err(Error::Io(err)),
    };
    let _ = fs::remove_dir_all(&unpack_dir);
    digest_res
}

fn parse_archive_size_marker(logs: &str) -> Option<u64> {
    for line in logs.lines().rev() {
        if let Some(rest) = line.trim().strip_prefix(ARCHIVE_SIZE_MARKER) {
            if let Ok(sz) = rest.trim().parse::<u64>() {
                return Some(sz);
            }
        }
    }
    None
}

pub(crate) fn tail_lines(text: &str, max_lines: usize) -> String {
    let lines: Vec<&str> = text.lines().collect();
    let start = lines.len().saturating_sub(max_lines);
    lines[start..].join("\n")
}

#[cfg(test)]
mod restore_script_tests {
    use super::poll::is_spot_preemption_or_eviction;
    use super::provision::spot_eligible_for_claim;
    use super::scripts::build_parallel_restore_script;
    use super::*;
    use std::fs;
    use std::process::Command;

    #[test]
    fn parallel_restore_script_extracts_multiple_archives_with_shared_parent_dirs() {
        let dir = tempfile::tempdir().unwrap();
        let ws = dir.path();
        let src = ws.join("src");
        let repo = ws.join("repo");
        fs::create_dir_all(src.join("dist/types/a")).unwrap();
        fs::create_dir_all(src.join("dist/types/b")).unwrap();
        fs::create_dir_all(src.join("dist/types/c")).unwrap();
        fs::create_dir_all(repo.join("dist/types/a")).unwrap();
        fs::write(repo.join("dist/types/a/f.txt"), "stale").unwrap();
        fs::write(src.join("dist/types/a/f.txt"), "alpha").unwrap();
        fs::write(src.join("dist/types/b/f.txt"), "beta").unwrap();
        fs::write(src.join("dist/types/c/f.txt"), "gamma").unwrap();

        let archives = vec!["a.tar.gz".into(), "b.tar.gz".into(), "c.tar.gz".into()];
        for (name, rel) in [
            ("a.tar.gz", "dist/types/a"),
            ("b.tar.gz", "dist/types/b"),
            ("c.tar.gz", "dist/types/c"),
        ] {
            let status = Command::new("tar")
                .args([
                    "-czf",
                    ws.join(name).to_str().unwrap(),
                    "-C",
                    src.to_str().unwrap(),
                    rel,
                ])
                .status()
                .unwrap();
            assert!(status.success());
        }

        let script = build_parallel_restore_script(&archives);
        let output = Command::new("sh")
            .args(["-c", &script])
            .current_dir(ws)
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "restore script failed: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert_eq!(
            fs::read_to_string(repo.join("dist/types/a/f.txt")).unwrap(),
            "alpha"
        );
        assert_eq!(
            fs::read_to_string(repo.join("dist/types/b/f.txt")).unwrap(),
            "beta"
        );
        assert_eq!(
            fs::read_to_string(repo.join("dist/types/c/f.txt")).unwrap(),
            "gamma"
        );
        for name in &archives {
            assert!(!ws.join(name).exists());
        }
        assert!(!ws.join(".restore-tmp").exists());

        // 100 upstream archives must stay well under the 16 KiB sandbox shell cap.
        let many: Vec<String> = (0..100)
            .map(|i| format!(".task-outputs/archive-{i:03}.tar.gz"))
            .collect();
        assert!(build_parallel_restore_script(&many).len() < 8_192);
    }

    #[test]
    fn spot_preemption_classifier_only_matches_non_oom_preempted_or_evicted_losses() {
        let base = |state: &str, oom: Option<bool>| ExecutionView {
            id: "exec-1".to_owned(),
            pod_id: None,
            state: state.to_owned(),
            exit_code: None,
            signal: None,
            oom_killed: oom,
            attestation: None,
            cost: None,
        };
        assert!(is_spot_preemption_or_eviction(
            &base("lost", None),
            "{\"phase\":\"lost\",\"reason\":\"workload termination=Preempted container_exit_code=143\"}"
        ));
        assert!(is_spot_preemption_or_eviction(
            &base("lost", Some(false)),
            "workload termination=Evicted container_exit_code=137"
        ));
        // Never replay OOMKilled, timed_out, exited, or ambiguous lost streams.
        assert!(!is_spot_preemption_or_eviction(
            &base("lost", Some(true)),
            "workload termination=Preempted"
        ));
        assert!(!is_spot_preemption_or_eviction(
            &base("lost", None),
            "workload termination=Error container_exit_code=137"
        ));
        assert!(!is_spot_preemption_or_eviction(
            &base("timed_out", None),
            "workload termination=Preempted"
        ));
        assert!(!is_spot_preemption_or_eviction(
            &base("exited", None),
            "workload termination=Preempted"
        ));
    }

    #[test]
    fn spot_eligibility_routes_only_stateless_first_attempt_leaves() {
        assert!(!spot_eligible_for_claim(
            "off",
            "page-shard-1-of-12",
            false,
            false,
            false
        ));
        assert!(!spot_eligible_for_claim(
            "",
            "page-shard-1-of-12",
            false,
            false,
            false
        ));
        assert!(spot_eligible_for_claim(
            "shards",
            "page-shard-1-of-12",
            false,
            false,
            false
        ));
        assert!(!spot_eligible_for_claim(
            "shards",
            "rust-deps",
            false,
            false,
            false
        ));
        assert!(!spot_eligible_for_claim(
            "shards", "plan", true, false, false
        ));
        assert!(!spot_eligible_for_claim(
            "shards",
            "e2e-shard-1-of-4",
            false,
            true,
            false
        ));
        // Preemption replay ALWAYS forces On-Demand placement.
        assert!(!spot_eligible_for_claim(
            "shards",
            "page-shard-1-of-12",
            false,
            false,
            true
        ));
        assert!(spot_eligible_for_claim(
            "all_non_plan",
            "rust-deps",
            false,
            false,
            false
        ));
        assert!(!spot_eligible_for_claim(
            "all_non_plan",
            "plan",
            true,
            false,
            false
        ));
        assert!(!spot_eligible_for_claim(
            "all_non_plan",
            "rust-deps",
            false,
            false,
            true
        ));
    }
}
