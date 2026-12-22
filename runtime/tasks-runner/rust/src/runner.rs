mod compiler_cache;
mod path_batch;

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::fs;
use std::future::Future;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use sha2::{Digest, Sha256};
use superschematic_tasks::{
    decode_file, decode_plan, digest_image, digest_paths, digest_value, has_wildcard, File, Output,
    Plan, TestReport, OUTPUT_IMAGE, OUTPUT_PATHS, OUTPUT_VALUE,
};
use tokio::sync::Mutex;
use tokio::task::JoinSet;
use tokio::time::MissedTickBehavior;

use crate::bundle_cache::{BundleCacheStats, BundleRequest, PreparedBundle, RepoBundleCache};
use crate::config::{ExecutorMode, GitMode, RunnerConfig, RunnerServiceStatus};
use crate::error::Error;
use crate::forge::{
    AttestationEvidence, CheckClaim, CheckResult, ClaimCheckInput, ForgeClient, OutputKind,
    RegisterRunnerInput, ReportCheckInput, ReportCheckOutputInput, ReportPlanInput, ServiceSpec,
    TestCaseTiming,
};
use crate::health::{HealthServer, RunnerStateHandle};
use crate::host_exec::{host_work_root, HostContext, HOST_SANDBOX_LABEL};
use crate::log_stream::{format_log_tail, CheckLogStreamer, DEFAULT_LIVE_LOG_FLUSH_INTERVAL};
use crate::plan::translate_plan;
use crate::pods::{
    execution_has_attestation, execution_is_terminal, CreatePodInput, CreateTemplateInput,
    CredentialBindingSpec, CredentialDeliveryMode, CredentialSourceKind, ExecutionView,
    PodResourcesInput, PodsClient, ServiceContainerSpec, StartExecutionInput,
};
use crate::restore::{
    ArchiveDownloads, DEFAULT_ARCHIVE_CACHE_MAX_BYTES, DEFAULT_ARCHIVE_CACHE_MAX_ENTRIES,
};
use crate::store::{open_output_store_with_auth, LocalFileStore, OutputStore};
use crate::telemetry::{
    apply_task_trace_env, check_result_outcome, record_test_report_telemetry, runner_pool_label,
    start_check_span, SpanRecorder, Telemetry, TraceContext,
};
use crate::test_reports::{
    build_pack_optional_paths_script, evaluate_test_reports_in_dir, format_test_report_summary,
    TestReportEvaluation, NO_MATCH_MARKER,
};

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
struct WorkerContext {
    config: RunnerConfig,
    forge: ForgeClient,
    pods: Option<PodsClient>,
    store: Arc<dyn OutputStore>,
    downloads: Arc<ArchiveDownloads>,
    default_template_id: Option<String>,
    sandbox_profile: String,
    lease_renew_interval: Duration,
    log_flush_interval: Duration,
    templates: Arc<Mutex<BTreeMap<String, String>>>,
    repo_locks: Arc<Mutex<BTreeMap<String, Arc<Mutex<()>>>>>,
    bundle_cache: Arc<RepoBundleCache>,
    telemetry: Telemetry,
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
                            format!(
                                "sha256:{}",
                                sha256_hex(self.config.pods_image_ref.as_bytes())
                            )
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

    /// Runs the concurrent claim-and-execute pool. In `--once` mode, drains all
    /// available checks until `claim` returns `null` and all in-flight checks
    /// finish, returning the count of executed checks.
    pub async fn run(&mut self) -> Result<usize, Error> {
        self.run_until_shutdown(std::future::pending()).await
    }

    /// Runs the concurrent claim-and-execute pool until `--once` completes or
    /// `shutdown` resolves. When `shutdown` resolves, the runner stops claiming
    /// new checks, flips `/readyz` to `503 Service Unavailable`, waits for all
    /// in-flight checks to finish and clean up pods, and exits cleanly.
    pub async fn run_until_shutdown<F>(&mut self, shutdown: F) -> Result<usize, Error>
    where
        F: Future<Output = ()> + Send,
    {
        let health_server = match self.config.listen_addr.as_deref() {
            Some(addr) => Some(HealthServer::bind(addr, self.state.clone()).await?),
            None => None,
        };
        let result = self.run_pool(shutdown).await;
        if let Some(server) = health_server {
            server.shutdown().await;
        }
        self.telemetry.shutdown().await;
        result
    }

    async fn run_pool<F>(&mut self, shutdown: F) -> Result<usize, Error>
    where
        F: Future<Output = ()> + Send,
    {
        if self.runner_id.is_none() {
            self.bootstrap().await?;
        }
        let runner_id = self.runner_id.as_deref().expect("bootstrapped runner_id");
        let ctx = self.worker_context()?;
        self.state.set_draining(false);
        // Drive presence alongside the entire pool, including slow claim calls
        // and shutdown. Dropping this select also cancels any in-flight renewal.
        tokio::select! {
            biased;
            never = self.renew_presence(runner_id) => match never {},
            result = self.claim_and_drain(runner_id, ctx, shutdown) => result,
        }
    }

    async fn renew_presence(&self, runner_id: &str) -> std::convert::Infallible {
        let interval = self.runner_heartbeat_interval;
        let timeout = interval.min(Duration::from_secs(5));
        let mut ticker = tokio::time::interval(interval);
        ticker.set_missed_tick_behavior(MissedTickBehavior::Skip);
        ticker.tick().await; // Registration already renewed presence.
        let mut failures = 0u64;
        loop {
            ticker.tick().await;
            let beat = self.forge.heartbeat_runner(runner_id);
            let reason = match tokio::time::timeout(timeout, beat).await {
                Ok(Ok(())) => {
                    if failures > 0 {
                        eprintln!("runner heartbeat recovered (previous failures: {failures})");
                        failures = 0;
                    }
                    continue;
                }
                Err(_) => "timeout",
                Ok(Err(_)) => "request failed",
            };
            // SDK errors can carry URLs and remote response bodies.
            failures = failures.saturating_add(1);
            eprintln!("warning: runner heartbeat {reason} (consecutive failures: {failures})");
        }
    }

    async fn claim_and_drain(
        &self,
        runner_id: &str,
        ctx: Arc<WorkerContext>,
        shutdown: impl Future<Output = ()> + Send,
    ) -> Result<usize, Error> {
        let mut join_set: JoinSet<JoinedCheck> = JoinSet::new();
        let mut in_flight_cores: u32 = 0;
        let mut in_flight_memory_gb: u32 = 0;
        let mut processed = 0usize;
        let mut first_error: Option<Error> = None;
        let mut draining = false;

        let poll_interval = Duration::from_millis(self.config.poll_interval_ms.max(1));
        let mut backoff = Duration::from_millis(250);
        let mut retry_at = None;

        tokio::pin!(shutdown);

        loop {
            let now = tokio::time::Instant::now();
            if !draining && first_error.is_none() && retry_at.is_none_or(|at| now >= at) {
                let before = join_set.len();
                let result = {
                    let claims = self.claim_available(
                        runner_id,
                        &ctx,
                        &mut join_set,
                        processed,
                        &mut in_flight_cores,
                        &mut in_flight_memory_gb,
                    );
                    tokio::pin!(claims);
                    tokio::select! {
                        biased;
                        _ = &mut shutdown => {
                            // The forge may already have granted a lease. Finish
                            // the pending request but do not start another one.
                            draining = true;
                            self.state.set_draining(true);
                            claims.await
                        }
                        result = &mut claims => result,
                    }
                };
                if result.is_ok() || join_set.len() > before {
                    backoff = Duration::from_millis(250);
                    retry_at = None;
                }
                match result {
                    Ok(()) => {}
                    Err(failure) if failure.transient && !self.config.once => {
                        // The server may have acquired a lease before the response was lost.
                        // A later poll requests new work. Only the forge can recover a lost lease.
                        let suggested =
                            Duration::from_secs(failure.retry_after.unwrap_or(0).min(300));
                        let delay = backoff
                            .max(suggested)
                            .max(poll_interval.min(Duration::from_secs(30)));
                        eprintln!("warning: transient claim failure, polling again in {delay:?}");
                        retry_at = Some(tokio::time::Instant::now() + delay);
                        backoff = (backoff * 2).min(Duration::from_secs(30));
                    }
                    Err(failure) => first_error = Some(failure.error),
                }
            }
            // Joins and heartbeats still run during backoff. Neither shortens the deadline.
            let next_poll = retry_at.unwrap_or_else(|| tokio::time::Instant::now() + poll_interval);

            if join_set.is_empty() {
                if let Some(err) = first_error {
                    return Err(err);
                }
                if self.config.once || draining {
                    return Ok(processed);
                }
                tokio::select! {
                    biased;
                    _ = &mut shutdown => {
                        draining = true;
                        self.state.set_draining(true);
                    }
                    _ = tokio::time::sleep_until(next_poll) => {}
                }
                continue;
            }

            let can_poll_more = !draining
                && first_error.is_none()
                && join_set.len() < self.config.max_concurrency
                && self.config.cores.saturating_sub(in_flight_cores) > 0
                && self.config.memory_gb.saturating_sub(in_flight_memory_gb) > 0;

            tokio::select! {
                biased;
                _ = &mut shutdown, if !draining => {
                    draining = true;
                    self.state.set_draining(true);
                }
                Some(joined) = join_set.join_next() => {
                    record_joined_check(
                        joined,
                        &mut in_flight_cores,
                        &mut in_flight_memory_gb,
                        &mut processed,
                        &mut first_error,
                    );
                    self.state.set_counts(join_set.len(), processed);
                }
                _ = tokio::time::sleep_until(next_poll), if can_poll_more => {}
            }
        }
    }

    async fn claim_available(
        &self,
        runner_id: &str,
        ctx: &Arc<WorkerContext>,
        join_set: &mut JoinSet<JoinedCheck>,
        processed: usize,
        in_flight_cores: &mut u32,
        in_flight_memory_gb: &mut u32,
    ) -> Result<(), crate::forge::ClaimFailure> {
        while join_set.len() < self.config.max_concurrency && self.state.is_ready() {
            let free_cores = self.config.cores.saturating_sub(*in_flight_cores);
            let free_memory_gb = self.config.memory_gb.saturating_sub(*in_flight_memory_gb);
            if free_cores == 0 || free_memory_gb == 0 {
                break;
            }
            let claimed = self
                .forge
                .poll_claim(ClaimCheckInput {
                    runner_id: runner_id.to_string(),
                    labels: self.config.labels.clone(),
                    free_cores: i64::from(free_cores),
                    free_memory_gb: i64::from(free_memory_gb),
                })
                .await?;
            let Some(claim) = claimed else {
                break;
            };
            let req_cores = claim_resource(claim.cores, free_cores);
            let req_mem = claim_resource(claim.memory_gb, free_memory_gb);
            *in_flight_cores = in_flight_cores.saturating_add(req_cores);
            *in_flight_memory_gb = in_flight_memory_gb.saturating_add(req_mem);
            let worker_ctx = Arc::clone(ctx);
            join_set.spawn(async move {
                let check_id = claim.check.id.clone();
                let task_name = claim.check.name.clone();
                let result = worker_ctx.execute_claimed_check(&claim).await;
                JoinedCheck {
                    req_cores,
                    req_mem,
                    check_id,
                    task_name,
                    result,
                }
            });
            // Publish each acquisition before the next poll can block or retry.
            self.state.set_counts(join_set.len(), processed);
        }
        Ok(())
    }

    /// Executes one claimed check (either `plan` or a concrete task).
    pub async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        let ctx = self.worker_context()?;
        ctx.execute_claimed_check(claim).await
    }
}

struct JoinedCheck {
    req_cores: u32,
    req_mem: u32,
    check_id: String,
    task_name: String,
    result: Result<(), Error>,
}

fn record_joined_check(
    joined: Result<JoinedCheck, tokio::task::JoinError>,
    in_flight_cores: &mut u32,
    in_flight_memory_gb: &mut u32,
    processed: &mut usize,
    first_error: &mut Option<Error>,
) {
    match joined {
        Ok(done) => {
            *in_flight_cores = in_flight_cores.saturating_sub(done.req_cores);
            *in_flight_memory_gb = in_flight_memory_gb.saturating_sub(done.req_mem);
            *processed += 1;
            if let Err(err) = done.result {
                eprintln!(
                    "warning: check {} ({}) errored: {err}",
                    done.check_id, done.task_name
                );
            }
        }
        Err(join_err) => {
            if first_error.is_none() {
                *first_error = Some(Error::Execution(format!(
                    "worker task panicked: {join_err}"
                )));
            }
        }
    }
}

fn claim_resource(requested: Option<i64>, available: u32) -> u32 {
    let raw = requested.unwrap_or(1).max(1);
    u32::try_from(raw).unwrap_or(available).min(available)
}

impl WorkerContext {
    fn pods(&self) -> Result<&PodsClient, Error> {
        self.pods
            .as_ref()
            .ok_or_else(|| Error::Pods("sandbox executor missing pods client".into()))
    }

    async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        if self.config.executor == ExecutorMode::Host {
            let host_ctx = HostContext {
                config: self.config.clone(),
                forge: self.forge.clone(),
                store: Arc::clone(&self.store),
                lease_renew_interval: self.lease_renew_interval,
                log_flush_interval: self.log_flush_interval,
                repo_locks: Arc::clone(&self.repo_locks),
                telemetry: self.telemetry.clone(),
            };
            return crate::host_exec::execute_claimed_check(&host_ctx, claim).await;
        }
        let start = Instant::now();
        let is_plan = claim.check.name == "plan";
        let pool = runner_pool_label(&self.config);
        let tier = claim.tier.as_deref().unwrap_or("ci");
        let mut root_span = start_check_span(&self.telemetry, &self.config, claim, is_plan);
        let parent_ctx = root_span.context().cloned();

        let mut lease_guard = CheckLeaseGuard::start(
            self.forge.clone(),
            claim.check.id.clone(),
            claim.lease_token.clone(),
            self.lease_renew_interval,
        );
        let mut active = None;
        let mut preemption_retried = false;
        let mut outcome: Result<CheckResult, Error> = Err(Error::Execution("not started".into()));
        for attempt in 0..=1u8 {
            let allow_preemption_retry = attempt == 0;
            let ready = self
                .prepare_workspace(
                    claim,
                    parent_ctx.as_ref(),
                    &pool,
                    &mut active,
                    preemption_retried,
                )
                .await;
            let step = match ready {
                Err(err) => Err(err),
                Ok((pod, epoch, checkout, _provision_secs, _stage_secs)) if is_plan => self
                    .run_plan_in_pod(
                        &pod.id,
                        &checkout,
                        claim,
                        start,
                        &mut lease_guard,
                        parent_ctx.as_ref(),
                        epoch,
                        &pool,
                    )
                    .await
                    .map(|()| TaskAttemptOutcome::Reported(CheckResult::Passed)),
                Ok((pod, epoch, checkout, provision_secs, stage_secs)) => {
                    self.run_task_in_pod(
                        pod,
                        &checkout,
                        claim,
                        start,
                        provision_secs,
                        stage_secs,
                        &mut lease_guard,
                        parent_ctx.as_ref(),
                        &mut root_span,
                        epoch,
                        &pool,
                        allow_preemption_retry,
                        preemption_retried,
                    )
                    .await
                }
            };
            match step {
                Ok(TaskAttemptOutcome::Preempted { execution_id }) if allow_preemption_retry => {
                    if let Some(ProvisionedPod { id, .. }) = active.take() {
                        if let Err(err) = self.pods()?.delete_pod(&id).await {
                            eprintln!("warning: failed to terminate preempted pod {id}: {err}");
                        }
                    }
                    eprintln!(
                        "warning: check {} pod preempted/evicted (execution={execution_id}); replaying once on a fresh pod",
                        claim.check.id
                    );
                    root_span.set_bool("ci.check.preemption_retried", true);
                    preemption_retried = true;
                    let _ = self
                        .forge
                        .heartbeat_check(&claim.check.id, &claim.lease_token)
                        .await;
                    continue;
                }
                Ok(TaskAttemptOutcome::Reported(res)) => {
                    outcome = Ok(res);
                    break;
                }
                Ok(TaskAttemptOutcome::Preempted { .. }) => {
                    outcome = Ok(CheckResult::Errored);
                    break;
                }
                Err(err) => {
                    outcome = Err(err);
                    break;
                }
            }
        }
        if let Some(ProvisionedPod { id, .. }) = &active {
            if let Err(err) = self.pods()?.delete_pod(id).await {
                eprintln!("warning: failed to terminate pod {id}: {err}");
            }
        }
        lease_guard.stop().await;
        match outcome {
            Ok(result) => {
                let outcome_str = check_result_outcome(&result);
                root_span.set_str("ci.check.outcome", outcome_str);
                if result != CheckResult::Passed {
                    root_span.set_error(format!("check finished with outcome {outcome_str}"));
                }
                self.record_check_or_plan_metrics(
                    is_plan,
                    root_span.elapsed_secs(),
                    tier,
                    &pool,
                    outcome_str,
                );
                root_span.end();
                Ok(())
            }
            Err(err) => {
                // Best-effort error report so the check does not hang in running state.
                self.report_errored_check(
                    claim,
                    start,
                    active
                        .as_ref()
                        .map_or("unprovisioned", |pod| pod.id.as_str()),
                    &err,
                    parent_ctx.as_ref(),
                    &pool,
                )
                .await;

                root_span.set_str("ci.check.outcome", "errored");
                root_span.set_error(err.to_string());
                self.record_check_or_plan_metrics(
                    is_plan,
                    root_span.elapsed_secs(),
                    tier,
                    &pool,
                    "errored",
                );
                root_span.end();
                Err(err)
            }
        }
    }

    async fn report_errored_check(
        &self,
        claim: &CheckClaim,
        start: Instant,
        snapshot: &str,
        err: &Error,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
    ) {
        if matches!(err, Error::UnconfirmedReport(_)) {
            return;
        }
        let mut report_span = self.telemetry.start_span("ci.check.report", parent_ctx);
        if let Err(rep_err) = self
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
                    image_digest: claim
                        .image_digest
                        .clone()
                        .or_else(|| self.config.plan_image_digest.clone()),
                    toolchain: claim.toolchain.clone(),
                    platform: Some(
                        claim
                            .platform
                            .clone()
                            .unwrap_or_else(|| self.config.platform.clone()),
                    ),
                    evidence: AttestationEvidence {
                        fetched_sha: claim.sha.clone(),
                        snapshot: snapshot.to_string(),
                        sandbox: self.sandbox_profile.clone(),
                    },
                    outputs: Vec::new(),
                    test_timings: None,
                },
            )
            .await
        {
            report_span.set_error(rep_err.to_string());
        }
        self.telemetry.record_phase_duration(
            report_span.elapsed_secs(),
            "check.report",
            pool,
            false,
        );
        report_span.end();
    }

    fn record_check_or_plan_metrics(
        &self,
        is_plan: bool,
        duration_secs: f64,
        tier: &str,
        pool: &str,
        outcome: &str,
    ) {
        if is_plan {
            self.telemetry
                .record_plan_duration(duration_secs, pool, outcome);
        } else {
            self.telemetry.record_check_metrics(
                duration_secs,
                tier,
                pool,
                "sandbox",
                outcome,
                false,
            );
        }
    }

    async fn resolve_template_for_claim(&self, claim: &CheckClaim) -> Result<String, Error> {
        let default_template_id = self
            .default_template_id
            .as_deref()
            .ok_or_else(|| Error::Pods("runner not bootstrapped: missing template_id".into()))?;
        let Some(digest) = claim
            .image_digest
            .as_deref()
            .filter(|d| !d.trim().is_empty())
        else {
            return Ok(default_template_id.to_string());
        };
        let Some(image_ref) = self.config.image_map.get(digest) else {
            return Ok(default_template_id.to_string());
        };

        let mut cache = self.templates.lock().await;
        if let Some(existing) = cache.get(digest) {
            return Ok(existing.clone());
        }
        let short = sha256_hex(digest.as_bytes());
        let name = format!("tasks-runner-{}-{}", self.config.name, &short[..12]);
        let template_id = self
            .pods()?
            .ensure_template(CreateTemplateInput {
                name,
                digest: digest.to_string(),
                image_ref: image_ref.clone(),
                default_workdir: Some(self.config.workspace_dir.clone()),
            })
            .await?;
        cache.insert(digest.to_string(), template_id.clone());
        Ok(template_id)
    }

    async fn provision_pod(
        &self,
        claim: &CheckClaim,
        traceparent: Option<&str>,
        key: &str,
        deadline: Option<tokio::time::Instant>,
        preemption_retried: bool,
    ) -> Result<ProvisionedPod, Error> {
        let template_id = self.resolve_template_for_claim(claim).await?;
        let pipeline_run_id = claim.check.pipeline_run_id.clone().unwrap_or_default();
        let mut context = HashMap::from([
            (String::from("repository"), claim.repository.clone()),
            (String::from("check_id"), claim.check.id.clone()),
            (String::from("pipeline_run_id"), pipeline_run_id),
            (String::from("sha"), claim.sha.clone()),
            (String::from("task"), claim.check.name.clone()),
        ]);
        if preemption_retried {
            context.insert(String::from("preemption_retried"), String::from("true"));
        } else {
            let spot_mode = std::env::var("TASKS_RUNNER_SPOT_MODE").unwrap_or_default();
            let has_services = claim.services.as_ref().is_some_and(|s| !s.is_empty());
            if spot_eligible_for_claim(
                &spot_mode,
                &claim.check.name,
                claim.check.name == "plan",
                has_services,
                preemption_retried,
            ) {
                context.insert(String::from("spot_eligible"), String::from("true"));
            }
        }
        let labels = HashMap::from([
            (String::from("runner"), self.config.name.clone()),
            (String::from("check"), claim.check.name.clone()),
            (String::from("repository"), claim.repository.clone()),
            (String::from("task"), claim.check.name.clone()),
        ]);

        let cache_mounts = if self.config.cache_mounts.is_empty() {
            None
        } else {
            Some(self.config.cache_mounts.clone())
        };
        let services = claim
            .services
            .as_ref()
            .filter(|s| !s.is_empty())
            .map(|specs| specs.iter().map(service_spec_to_container).collect());
        let resources = pod_resources_for_claim(claim);
        let credential_bindings = credential_bindings_for_claim(claim);

        let mut req = CreatePodInput {
            template_id,
            trust_class: Some(self.config.pods_trust_class.clone()),
            base_id: self.config.pods_base_id.clone(),
            workdir: Some(self.config.workspace_dir.clone()),
            resources,
            cache_mounts,
            services,
            credential_bindings,
            context: Some(context),
            labels: Some(labels),
        };
        let mut idempotency_key = key.to_owned();
        let pods = self.pods()?;
        // A compatibility retry is another create request. Do not start one
        // after the replacement has consumed the readiness budget.
        for attempt in 0..=3 {
            if deadline.is_some_and(|end| tokio::time::Instant::now() >= end) {
                return Err(Error::Pods("pod readiness deadline expired".into()));
            }
            match pods
                .create_pod_with_trace(&idempotency_key, req.clone(), traceparent)
                .await
            {
                Ok(id) => {
                    return Ok(ProvisionedPod {
                        id,
                        resources: req.resources,
                    })
                }
                Err(Error::Http {
                    status: 400,
                    ref message,
                    ..
                }) if attempt < 3 => {
                    let had_context = req.context.is_some();
                    let had_others = (
                        req.base_id.is_some(),
                        req.workdir.is_some(),
                        req.resources.is_some(),
                        req.cache_mounts.is_some(),
                        req.services.is_some(),
                        req.credential_bindings.is_some(),
                    );
                    if !strip_unknown_pod_fields(&mut req, message) {
                        return Err(Error::Http {
                            status: 400,
                            url: "pods.create_pod".into(),
                            message: message.clone(),
                        });
                    }
                    let only_context_stripped = had_context
                        && req.context.is_none()
                        && had_others
                            == (
                                req.base_id.is_some(),
                                req.workdir.is_some(),
                                req.resources.is_some(),
                                req.cache_mounts.is_some(),
                                req.services.is_some(),
                                req.credential_bindings.is_some(),
                            );
                    idempotency_key = if attempt == 0 && only_context_stripped {
                        format!("{key}-nocontext")
                    } else {
                        format!("{key}-compat-{}", attempt + 1)
                    };
                }
                Err(err) => return Err(err),
            }
        }
        unreachable!("the last create always returns its result")
    }

    async fn prepare_workspace<'a>(
        &self,
        claim: &CheckClaim,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
        active: &'a mut Option<ProvisionedPod>,
        preemption_retried: bool,
    ) -> Result<(&'a ProvisionedPod, Option<i64>, String, f64, f64), Error> {
        // Only fetch after admission. Always finish readiness, even on a Git
        // error, so the caller can delete the active pod (including a replacement).
        let (accepted, admission) = tokio::sync::oneshot::channel();
        let provision = async {
            let mut prov_span = self.telemetry.start_span("ci.pod.provision", parent_ctx);
            let prov_traceparent = prov_span.traceparent();
            let ready = self
                .provision_ready_pod(
                    claim,
                    prov_traceparent.as_deref(),
                    active,
                    accepted,
                    preemption_retried,
                )
                .await;
            if let Err(ref err) = ready {
                prov_span.set_error(err.to_string());
            }
            let prov_secs = prov_span.elapsed_secs();
            self.telemetry
                .record_phase_duration(prov_secs, "pod.provision", pool, false);
            prov_span.end();
            ready.map(|(pod, epoch)| (pod, epoch, prov_secs))
        };
        let prepare = async {
            if self.config.git_mode == GitMode::Clone {
                return Ok(None);
            }
            admission
                .await
                .map_err(|_| Error::Pods("pod was not admitted".into()))?;
            let mut span = self.telemetry.start_span("ci.bundle.prepare", parent_ctx);
            let result = self.prepare_repo_bundle(claim).await;
            let hit = result.as_ref().is_ok_and(|b| b.cache_hit);
            span.set_bool("ci.cache.hit", hit);
            if let Err(err) = &result {
                span.set_error(err.to_string());
            }
            let elapsed = span.elapsed_secs();
            self.telemetry
                .record_phase_duration(elapsed, "bundle.prepare", pool, hit);
            span.end();
            result.map(|bundle| Some((bundle, elapsed)))
        };
        let (ready, prepared) = tokio::join!(provision, prepare);
        let (pod, epoch, prov_secs) = ready?;
        let stage_start = Instant::now();
        let checkout = self
            .stage_repo_in_pod(pod, claim, prepared?, parent_ctx, pool)
            .await?;
        let stage_secs = stage_start.elapsed().as_secs_f64();
        Ok((pod, epoch, checkout, prov_secs, stage_secs))
    }

    // Keep the active ID in the caller for cleanup on every error path. No
    // repository staging or execution is reachable until this method returns.
    async fn provision_ready_pod<'a>(
        &self,
        claim: &CheckClaim,
        traceparent: Option<&str>,
        active: &'a mut Option<ProvisionedPod>,
        accepted: tokio::sync::oneshot::Sender<()>,
        preemption_retried: bool,
    ) -> Result<(&'a ProvisionedPod, Option<i64>), Error> {
        let pods = self.pods()?;
        // A reacquired check keeps its ID, but the earlier Pod can already be
        // terminal. Scope retries to this acquisition without exposing the lease token.
        let mut bytes = [0; 16];
        getrandom::fill(&mut bytes)
            .map_err(|err| Error::Pods(format!("cannot create pod request key: {err}")))?;
        let key = format!(
            "check-{}-{:032x}",
            claim.check.id,
            u128::from_be_bytes(bytes)
        );
        let id = &active
            .insert(
                self.provision_pod(claim, traceparent, &key, None, preemption_retried)
                    .await?,
            )
            .id;
        let _ = accepted.send(());
        let timeout = Duration::from_secs(self.config.pod_ready_timeout_secs);
        let deadline = tokio::time::Instant::now() + timeout;
        let expired = |_| Error::Pods("timed out waiting for pod readiness".into());
        let ready = tokio::time::timeout_at(deadline, pods.wait_pod_ready(id, timeout))
            .await
            .map_err(expired)?;
        // Only recover an exhausted readiness read. Terminal pod states,
        // ambiguous creation failures and service startup are not replayable.
        let epoch = match ready {
            Err(Error::Http {
                status: code @ (408 | 502..=504),
                ..
            }) if claim.services.as_ref().is_none_or(Vec::is_empty) => {
                let old = id.clone();
                tokio::time::timeout_at(deadline, async {
                    pods.delete_pod(&old).await?;
                    pods.wait_for_termination(&old).await?;
                    *active = None;
                    self.forge
                        .heartbeat_check(&claim.check.id, &claim.lease_token)
                        .await
                })
                .await
                .map_err(expired)??;
                eprintln!(
                    "warning: check {} replacing pod {old} after readiness HTTP {code}",
                    claim.check.id
                );
                // Never abandon an in-flight create. Keep its ID for deletion
                // even when the response arrives after the readiness deadline.
                let id = &active
                    .insert(
                        self.provision_pod(
                            claim,
                            traceparent,
                            &format!("{key}-replacement"),
                            Some(deadline),
                            true,
                        )
                        .await?,
                    )
                    .id;
                if *id == old {
                    return Err(Error::Pods("replacement returned the previous pod".into()));
                }
                let remaining = deadline
                    .checked_duration_since(tokio::time::Instant::now())
                    .ok_or_else(|| Error::Pods("pod readiness deadline expired".into()))?;
                tokio::time::timeout_at(deadline, async {
                    let epoch = pods.wait_pod_ready(id, remaining).await?;
                    self.forge
                        .heartbeat_check(&claim.check.id, &claim.lease_token)
                        .await?;
                    Ok::<_, Error>(epoch)
                })
                .await
                .map_err(expired)??
            }
            result => result?,
        };
        if tokio::time::Instant::now() >= deadline {
            return Err(Error::Pods("pod readiness deadline expired".into()));
        }
        Ok((active.as_ref().expect("ready pod"), epoch))
    }

    #[allow(clippy::too_many_arguments)]
    async fn run_plan_in_pod(
        &self,
        pod_id: &str,
        checkout_cmd: &str,
        claim: &CheckClaim,
        start: Instant,
        lease_guard: &mut CheckLeaseGuard,
        parent_ctx: Option<&TraceContext>,
        runtime_epoch: Option<i64>,
        pool: &str,
    ) -> Result<(), Error> {
        let pods = self.pods()?;
        let timeout_secs = claim.timeout_seconds.unwrap_or(1800).max(60);

        let plan_cmd = format!(
            "{checkout_cmd} && {} tasks plan {} --file {} > \"$WS/plan.json\"",
            shell_quote(&self.config.plan_bin),
            shell_quote(&claim.sha),
            shell_quote(&self.config.task_file),
        );

        let mut exec_span = self.telemetry.start_span("ci.task.execute", parent_ctx);
        let exec_traceparent = exec_span.traceparent();
        let exec_res = self
            .exec_and_wait(
                pod_id,
                &plan_cmd,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
                exec_traceparent.as_deref(),
            )
            .await;
        let (status, logs) = match exec_res {
            Ok(pair) => pair,
            Err(err) => {
                exec_span.set_error(err.to_string());
                self.telemetry.record_phase_duration(
                    exec_span.elapsed_secs(),
                    "task.execute",
                    pool,
                    false,
                );
                exec_span.end();
                return Err(err);
            }
        };
        if status.state != "exited" || status.exit_code != Some(0) {
            let msg = format!(
                "plan command failed (state={}, exit_code={:?}{}): {}",
                status.state,
                status.exit_code,
                execution_diagnostics(&status, timeout_secs),
                tail_lines(&logs, 20)
            );
            exec_span.set_error(&msg);
            self.telemetry.record_phase_duration(
                exec_span.elapsed_secs(),
                "task.execute",
                pool,
                false,
            );
            exec_span.end();
            return Err(Error::Execution(msg));
        }
        self.telemetry
            .record_phase_duration(exec_span.elapsed_secs(), "task.execute", pool, false);
        exec_span.end();

        let tmp_plan = self
            .tmp_dir()
            .join(format!("plan-{}.json", sanitize_component(&claim.check.id)));
        let plan_dl = pods
            .download_file_to_path(
                pod_id,
                "plan.json",
                &tmp_plan,
                None,
                self.config.inline_file_limit_bytes,
            )
            .await;
        let plan_bytes = match plan_dl {
            Ok(_) => {
                let bytes = fs::read(&tmp_plan);
                let _ = fs::remove_file(&tmp_plan);
                bytes?
            }
            Err(err) => {
                let _ = fs::remove_file(&tmp_plan);
                return Err(err);
            }
        };
        let task_file_path = format!("repo/{}", self.config.task_file);
        let file_bytes = pods.get_file(pod_id, &task_file_path).await?;

        let plan = decode_plan(&plan_bytes)?;
        let file = decode_file(&file_bytes)?;

        // Cache the raw decoded plan by commit SHA so downstream expanded
        // family and multi-platform tasks can read their resolved run/env/outputs.
        let _ = self.store.put_plan(&claim.sha, &plan_bytes).await;

        let forge_plan = translate_plan(&plan, &file, &self.config, claim)?;

        lease_guard.stop().await;

        let mut report_span = self.telemetry.start_span("ci.check.report", parent_ctx);
        let report_res = self
            .forge
            .report_plan(
                &claim.check.id,
                ReportPlanInput {
                    lease_token: claim.lease_token.clone(),
                    image_digest: claim
                        .image_digest
                        .clone()
                        .or_else(|| self.config.plan_image_digest.clone()),
                    toolchain: claim.toolchain.clone(),
                    platform: Some(
                        claim
                            .platform
                            .clone()
                            .unwrap_or_else(|| self.config.platform.clone()),
                    ),
                    runner_seconds: elapsed_seconds(start),
                    evidence: AttestationEvidence {
                        fetched_sha: claim.sha.clone(),
                        snapshot: pod_id.to_string(),
                        sandbox: self.sandbox_profile.clone(),
                    },
                    plan: forge_plan,
                },
            )
            .await;
        if let Err(ref err) = report_res {
            report_span.set_error(err.to_string());
        }
        self.telemetry.record_phase_duration(
            report_span.elapsed_secs(),
            "check.report",
            pool,
            false,
        );
        report_span.end();
        let _ = report_res?;
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    async fn run_task_in_pod(
        &self,
        pod: &ProvisionedPod,
        checkout_cmd: &str,
        claim: &CheckClaim,
        start: Instant,
        provision_secs: f64,
        stage_secs: f64,
        lease_guard: &mut CheckLeaseGuard,
        parent_ctx: Option<&TraceContext>,
        root_span: &mut SpanRecorder,
        runtime_epoch: Option<i64>,
        pool: &str,
        allow_preemption_retry: bool,
        preemption_retried: bool,
    ) -> Result<TaskAttemptOutcome, Error> {
        let pod_id = pod.id.as_str();
        let pods = self.pods()?;
        let timeout_secs = claim.timeout_seconds.unwrap_or(1800).max(60);
        let mut transfer_secs = stage_secs;

        let checkout_start = Instant::now();
        let (clone_status, clone_logs) = self
            .exec_and_wait(
                pod_id,
                checkout_cmd,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
                None,
            )
            .await?;
        transfer_secs += checkout_start.elapsed().as_secs_f64();
        if clone_status.state != "exited" || clone_status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "git checkout failed (state={}, exit_code={:?}{}): {}",
                clone_status.state,
                clone_status.exit_code,
                execution_diagnostics(&clone_status, timeout_secs),
                tail_lines(&clone_logs, 20)
            )));
        }

        let task_file_path = format!("repo/{}", self.config.task_file);
        let file_bytes = pods.get_file(pod_id, &task_file_path).await?;
        let file = decode_file(&file_bytes)?;
        let cached_plan = self.load_cached_plan(&claim.sha).await;
        let spec = resolve_task_spec(claim_task_name(claim), &file, cached_plan.as_ref())?;

        // Restore upstream outputs before running the task.
        let restore_start = Instant::now();
        self.restore_uses(pod_id, claim, timeout_secs, runtime_epoch, parent_ctx, pool)
            .await?;
        transfer_secs += restore_start.elapsed().as_secs_f64();

        // Materialize historical per-test timing hints when supplied by the forge
        // so dynamic sharders (e.g. test-shard) can balance suites without stale tables.
        let mut timings_path_in_ws: Option<String> = None;
        if let Some(hints) = claim.test_timings.as_ref().filter(|h| !h.is_empty()) {
            let map: BTreeMap<&str, i64> = hints
                .iter()
                .map(|h| (h.key.as_str(), h.duration_ms))
                .collect();
            let payload = serde_json::to_vec(&map).map_err(|err| {
                Error::Execution(format!("failed to serialize test timings: {err}"))
            })?;
            let rel = ".task-timings.json";
            pods.put_file(pod_id, rel, &payload, Some("0644")).await?;
            timings_path_in_ws = Some(format!(
                "{}/{}",
                self.config.workspace_dir.trim_end_matches('/'),
                rel
            ));
        }

        // Run the task command with its declared environment inside repo,
        // streaming incremental log chunks to the forge while it executes.
        let mut exec_span = self.telemetry.start_span("ci.task.execute", parent_ctx);
        let exec_traceparent = exec_span.traceparent();
        let mut task_env = spec.env.clone();
        pod.apply_task_hints(&mut task_env);
        apply_shard_env(&mut task_env, claim);
        if let Some(ref timings_path) = timings_path_in_ws {
            task_env
                .entry("TASK_TEST_TIMINGS".into())
                .or_insert_with(|| timings_path.clone());
        }
        apply_task_trace_env(
            &mut task_env,
            exec_traceparent.as_deref(),
            self.telemetry.task_otel_endpoint(),
        );
        let run_script = build_task_run_script(&spec.run, &task_env);
        let exec_res = self
            .exec_and_wait_streaming(
                pod_id,
                &run_script,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
                &claim.check.id,
                &claim.lease_token,
                exec_traceparent.as_deref(),
            )
            .await;
        let (exec_status, logs) = match exec_res {
            Ok(pair) => pair,
            Err(err) => {
                exec_span.set_error(err.to_string());
                self.telemetry.record_phase_duration(
                    exec_span.elapsed_secs(),
                    "task.execute",
                    pool,
                    false,
                );
                exec_span.end();
                return Err(err);
            }
        };

        if allow_preemption_retry && is_spot_preemption_or_eviction(&exec_status, &logs) {
            exec_span.set_error(format!(
                "task pod preempted/evicted (execution={}); scheduling single replay",
                exec_status.id
            ));
            self.telemetry.record_phase_duration(
                exec_span.elapsed_secs(),
                "task.execute",
                pool,
                false,
            );
            exec_span.end();
            return Ok(TaskAttemptOutcome::Preempted {
                execution_id: exec_status.id,
            });
        }

        let mut result = match (exec_status.state.as_str(), exec_status.exit_code) {
            ("exited", Some(0)) => CheckResult::Passed,
            ("exited", _) => CheckResult::Failed,
            _ => CheckResult::Errored,
        };
        if result != CheckResult::Passed {
            exec_span.set_error(format!(
                "task exited with state={} exit_code={:?}{}",
                exec_status.state,
                exec_status.exit_code,
                execution_diagnostics(&exec_status, timeout_secs)
            ));
        }
        let command_secs = exec_span.elapsed_secs();
        self.telemetry
            .record_phase_duration(command_secs, "task.execute", pool, false);
        exec_span.end();

        let mut report_eval: Option<TestReportEvaluation> = None;
        if !spec.test_reports.is_empty()
            && matches!(result, CheckResult::Passed | CheckResult::Failed)
        {
            let eval = self
                .evaluate_test_reports_in_pod(
                    pod_id,
                    claim,
                    &spec.test_reports,
                    timeout_secs,
                    runtime_epoch,
                )
                .await?;
            if result == CheckResult::Passed && !eval.violations.is_empty() {
                result = CheckResult::Failed;
            }
            record_test_report_telemetry(&self.telemetry, root_span, &eval);
            report_eval = Some(eval);
        }

        let mut outputs = Vec::new();
        let mut rust_cache = None;
        if result == CheckResult::Passed {
            let upload_start = Instant::now();
            outputs = self
                .collect_outputs(
                    pod_id,
                    claim,
                    &spec.outputs,
                    timeout_secs,
                    runtime_epoch,
                    parent_ctx,
                    pool,
                )
                .await?;
            transfer_secs += upload_start.elapsed().as_secs_f64();
            rust_cache = self
                .rust_cache(pod_id, runtime_epoch, claim, &spec, &exec_status)
                .await;
        }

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

        let mut summary = format_summary(
            &exec_status,
            &logs,
            timeout_secs,
            result == CheckResult::Passed,
            rust_cache,
        );
        if preemption_retried {
            if let Some(nl) = summary.find('\n') {
                summary.insert_str(nl, " preemption_retried=true");
            } else {
                summary.push_str(" preemption_retried=true");
            }
        }
        if let Some(ref eval) = report_eval {
            summary.push('\n');
            summary.push_str(&format_test_report_summary(eval));
        }

        lease_guard.stop().await;

        let mut report_span = self.telemetry.start_span("ci.check.report", parent_ctx);
        let report_res = self
            .forge
            .report_check(
                &claim.check.id,
                ReportCheckInput {
                    lease_token: claim.lease_token.clone(),
                    result,
                    summary,
                    runner_seconds: elapsed_seconds(start),
                    provision_seconds: Some(rounded_seconds(provision_secs)),
                    transfer_seconds: Some(rounded_seconds(transfer_secs)),
                    command_seconds: Some(rounded_seconds(command_secs)),
                    image_digest: claim.image_digest.clone(),
                    toolchain: claim.toolchain.clone(),
                    platform: Some(
                        claim
                            .platform
                            .clone()
                            .unwrap_or_else(|| self.config.platform.clone()),
                    ),
                    evidence: AttestationEvidence {
                        fetched_sha: claim.sha.clone(),
                        snapshot: pod_id.to_string(),
                        sandbox: self.sandbox_profile.clone(),
                    },
                    outputs,
                    test_timings,
                },
            )
            .await;
        if let Err(ref err) = report_res {
            report_span.set_error(err.to_string());
        }
        self.telemetry.record_phase_duration(
            report_span.elapsed_secs(),
            "check.report",
            pool,
            false,
        );
        report_span.end();
        let _ = report_res?;
        Ok(TaskAttemptOutcome::Reported(result))
    }

    #[allow(clippy::too_many_arguments)]
    async fn restore_uses(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
    ) -> Result<(), Error> {
        let mut span = self.telemetry.start_span("ci.outputs.restore", parent_ctx);
        let res = self
            .restore_uses_inner(pod_id, claim, timeout_secs, runtime_epoch)
            .await;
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
                self.telemetry.record_phase_duration(
                    span.elapsed_secs(),
                    "outputs.restore",
                    pool,
                    false,
                );
                if total_bytes > 0 {
                    self.telemetry
                        .record_transfer_bytes(total_bytes, "outputs.restore", false);
                }
                span.end();
                Ok(())
            }
            Err(err) => {
                span.set_error(err.to_string());
                self.telemetry.record_phase_duration(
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

    async fn restore_uses_inner(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<(usize, u64), Error> {
        let uses = claim.uses.as_deref().unwrap_or(&[]);
        let (unique_blobs, scalar_files) = partition_claim_uses(uses);
        let artifact_count = unique_blobs.len() + scalar_files.len();
        let (remote_archives, total_bytes) = self
            .stage_use_files_concurrently(pod_id, &claim.repository, unique_blobs, scalar_files)
            .await?;

        if !remote_archives.is_empty() {
            let script = build_parallel_restore_script(&remote_archives);
            let (status, logs) = self
                .exec_and_wait(
                    pod_id,
                    &script,
                    &self.config.workspace_dir,
                    timeout_secs,
                    runtime_epoch,
                    None,
                )
                .await?;
            if status.state != "exited" || status.exit_code != Some(0) {
                return Err(Error::Execution(format!(
                    "failed to restore upstream outputs (state={}, exit_code={:?}{}): {}",
                    status.state,
                    status.exit_code,
                    execution_diagnostics(&status, timeout_secs),
                    tail_lines(&logs, 20)
                )));
            }
        }
        Ok((artifact_count, total_bytes))
    }

    async fn stage_use_files_concurrently(
        &self,
        pod_id: &str,
        repository: &str,
        unique_blobs: Vec<RestoreBlobJob>,
        scalar_files: Vec<(String, Vec<u8>)>,
    ) -> Result<(Vec<String>, u64), Error> {
        let remote_archives: Vec<String> = unique_blobs
            .iter()
            .map(|job| job.remote_rel.clone())
            .collect();

        let mut tasks: Vec<StageUseTask> =
            Vec::with_capacity(unique_blobs.len() + scalar_files.len());
        for blob in unique_blobs {
            tasks.push(StageUseTask::Blob(blob));
        }
        for (remote_rel, payload) in scalar_files {
            tasks.push(StageUseTask::Scalar {
                remote_rel,
                payload,
            });
        }

        let mut join_set: JoinSet<Result<u64, Error>> = JoinSet::new();
        let mut total_bytes: u64 = 0;

        let tmp_dir = self.tmp_dir();
        let inline_limit = self.config.inline_file_limit_bytes;

        let pods_client = self.pods()?.clone();
        for task in tasks {
            while join_set.len() >= RESTORE_MAX_CONCURRENCY {
                total_bytes = total_bytes.saturating_add(await_stage_task(&mut join_set).await?);
            }
            let pods = pods_client.clone();
            let store = Arc::clone(&self.store);
            let pod_id = pod_id.to_string();
            let downloads = Arc::clone(&self.downloads);
            let repository = repository.to_owned();
            let tmp_dir = tmp_dir.clone();
            join_set.spawn(async move {
                match task {
                    StageUseTask::Blob(job) => {
                        let download = downloads.acquire(&repository, &job.hex);
                        let blob =
                            download
                                .fetch(store.as_ref(), &tmp_dir)
                                .await?
                                .ok_or_else(|| {
                                    Error::Execution(format!(
                                        "missing output blob for {}.{} (blob:{}) in output store",
                                        job.task, job.output, job.hex
                                    ))
                                })?;
                        downloads.remember(&repository, &job.hex, &download, blob.bytes);
                        pods.upload_file_from_path_with_digest(
                            &pod_id,
                            &job.remote_rel,
                            &blob.path,
                            Some("0644"),
                            inline_limit,
                            Some((&job.hex, blob.bytes)),
                        )
                        .await?;
                        Ok(blob.bytes)
                    }
                    StageUseTask::Scalar {
                        remote_rel,
                        payload,
                    } => {
                        let len = u64::try_from(payload.len()).unwrap_or(u64::MAX);
                        pods.put_file(&pod_id, &remote_rel, &payload, Some("0644"))
                            .await?;
                        Ok(len)
                    }
                }
            });
        }
        while !join_set.is_empty() {
            total_bytes = total_bytes.saturating_add(await_stage_task(&mut join_set).await?);
        }
        Ok((remote_archives, total_bytes))
    }

    async fn evaluate_test_reports_in_pod(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        specs: &[TestReport],
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<TestReportEvaluation, Error> {
        let mut all_paths: Vec<String> = Vec::new();
        let mut seen = BTreeSet::new();
        for spec in specs {
            for p in &spec.paths {
                if seen.insert(p.clone()) {
                    all_paths.push(p.clone());
                }
            }
        }

        let remote_rel = ".test-reports.tar.gz";
        let pack_script = build_pack_optional_paths_script(remote_rel, &all_paths);
        let (status, logs) = self
            .exec_and_wait(
                pod_id,
                &pack_script,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
                None,
            )
            .await?;
        if status.state != "exited" || status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "failed to pack test reports (state={}, exit_code={:?}{}): {}",
                status.state,
                status.exit_code,
                execution_diagnostics(&status, timeout_secs),
                tail_lines(&logs, 20)
            )));
        }

        static REPORT_SEQ: AtomicUsize = AtomicUsize::new(0);
        let seq = REPORT_SEQ.fetch_add(1, Ordering::Relaxed);
        let slug = sanitize_component(&claim.check.id);
        let unpack_dir = self
            .tmp_dir()
            .join(format!("reports-{slug}-{}-{seq}", std::process::id()));
        let _ = fs::remove_dir_all(&unpack_dir);
        fs::create_dir_all(&unpack_dir)?;

        let no_match = logs.lines().any(|l| l.trim() == NO_MATCH_MARKER);
        if !no_match {
            let known_size = parse_archive_size_marker(&logs);
            let tmp_archive = self.tmp_dir().join(format!(
                "reports-{slug}-{}-{seq}.tar.gz",
                std::process::id()
            ));
            let dl_res = self
                .pods()?
                .download_file_to_path(
                    pod_id,
                    remote_rel,
                    &tmp_archive,
                    known_size,
                    self.config.inline_file_limit_bytes,
                )
                .await;
            if let Err(err) = dl_res {
                let _ = fs::remove_file(&tmp_archive);
                let _ = fs::remove_dir_all(&unpack_dir);
                return Err(err);
            }
            let archive_clone = tmp_archive.clone();
            let unpack_clone = unpack_dir.clone();
            let extract_res = tokio::task::spawn_blocking(move || {
                let out = Command::new("tar")
                    .arg("-xzf")
                    .arg(&archive_clone)
                    .arg("-C")
                    .arg(&unpack_clone)
                    .output()?;
                if !out.status.success() {
                    return Err(Error::Execution(format!(
                        "failed to unpack test reports archive: {}",
                        String::from_utf8_lossy(&out.stderr).trim()
                    )));
                }
                Ok(())
            })
            .await
            .map_err(|err| Error::Execution(format!("unpacking test reports: {err}")))?;
            let _ = fs::remove_file(&tmp_archive);
            if let Err(err) = extract_res {
                let _ = fs::remove_dir_all(&unpack_dir);
                return Err(err);
            }
        }

        let unpack_eval = unpack_dir.clone();
        let specs_owned = specs.to_vec();
        let eval_res = tokio::task::spawn_blocking(move || {
            evaluate_test_reports_in_dir(&unpack_eval, &specs_owned)
        })
        .await
        .map_err(|err| Error::Execution(format!("evaluating test reports: {err}")))?;
        let _ = fs::remove_dir_all(&unpack_dir);
        eval_res
    }

    #[allow(clippy::too_many_arguments)]
    async fn collect_outputs(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        declared: &[Output],
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
    ) -> Result<Vec<ReportCheckOutputInput>, Error> {
        let mut span = self.telemetry.start_span("ci.outputs.upload", parent_ctx);
        let res = self
            .collect_outputs_inner(pod_id, claim, declared, timeout_secs, runtime_epoch)
            .await;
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
                self.telemetry.record_phase_duration(
                    span.elapsed_secs(),
                    "outputs.upload",
                    pool,
                    false,
                );
                if total_bytes > 0 {
                    self.telemetry
                        .record_transfer_bytes(total_bytes, "outputs.upload", false);
                }
                span.end();
                Ok(outputs)
            }
            Err(err) => {
                span.set_error(err.to_string());
                self.telemetry.record_phase_duration(
                    span.elapsed_secs(),
                    "outputs.upload",
                    pool,
                    false,
                );
                span.end();
                Err(err)
            }
        }
    }

    async fn collect_outputs_inner(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        declared: &[Output],
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<(Vec<ReportCheckOutputInput>, u64), Error> {
        let pods = self.pods()?;
        let mut out = Vec::with_capacity(declared.len());
        let mut total_bytes: u64 = 0;
        let mut sizes = std::collections::VecDeque::new();
        for (index, decl) in declared.iter().enumerate() {
            match decl.kind.as_str() {
                OUTPUT_PATHS | "" => {
                    let remote_rel = format!(".out-{}.tar.gz", decl.name);
                    if sizes.is_empty() {
                        let (pack_script, count) = path_batch::build_batch(&declared[index..])?;
                        let (status, logs) = self
                            .exec_and_wait(
                                pod_id,
                                &pack_script,
                                &self.config.workspace_dir,
                                timeout_secs,
                                runtime_epoch,
                                None,
                            )
                            .await?;
                        if status.state != "exited" || status.exit_code != Some(0) {
                            // Successful archives leave a size marker in order. Retain
                            // the candidate list if the execution log was truncated.
                            let completed = logs
                                .lines()
                                .filter(|line| line.trim().starts_with(ARCHIVE_SIZE_MARKER))
                                .count();
                            let first = if completed < count { completed } else { 0 };
                            let names: Vec<_> = declared[index + first..index + count]
                                .iter()
                                .map(|output| output.name.as_str())
                                .collect();
                            return Err(Error::Execution(format!(
                                "failed to pack paths output (pending {names:?}) (state={}, exit_code={:?}{}): {}",
                                status.state,
                                status.exit_code,
                                execution_diagnostics(&status, timeout_secs),
                                tail_lines(&logs, 20)
                            )));
                        }
                        sizes = path_batch::archive_sizes(&logs, count);
                    }
                    let known_size = sizes.pop_front().flatten();
                    let tmp_archive = self.tmp_dir().join(format!(
                        "out-{}-{}.tar.gz",
                        sanitize_component(&claim.check.id),
                        sanitize_component(&decl.name)
                    ));
                    let dl_res = pods
                        .download_file_to_path(
                            pod_id,
                            &remote_rel,
                            &tmp_archive,
                            known_size,
                            self.config.inline_file_limit_bytes,
                        )
                        .await;
                    let (blob_digest, size_bytes) = match dl_res {
                        Ok(pair) => pair,
                        Err(err) => {
                            let _ = fs::remove_file(&tmp_archive);
                            return Err(err);
                        }
                    };
                    total_bytes = total_bytes.saturating_add(size_bytes);
                    let archive_clone = tmp_archive.clone();
                    let paths_clone = decl.paths.clone();
                    let tmp_root = self.tmp_dir();
                    let canonical_res = tokio::task::spawn_blocking(move || {
                        canonical_paths_digest_from_archive(&archive_clone, &paths_clone, &tmp_root)
                    })
                    .await
                    .map_err(|err| Error::Execution(format!("digesting output archive: {err}")))?;
                    let content_digest = match canonical_res {
                        Ok(d) => d,
                        Err(err) => {
                            let _ = fs::remove_file(&tmp_archive);
                            return Err(err);
                        }
                    };
                    let store_res = self
                        .store
                        .put_blob_from_file(&blob_digest, &tmp_archive)
                        .await;
                    let _ = fs::remove_file(&tmp_archive);
                    store_res?;
                    out.push(ReportCheckOutputInput {
                        name: decl.name.clone(),
                        kind: OutputKind::Paths,
                        value: format!("blob:{blob_digest}"),
                        content_digest: Some(content_digest),
                    });
                }
                OUTPUT_VALUE => {
                    let remote_rel = format!(".task-outputs/{}", decl.name);
                    let bytes = pods.get_file(pod_id, &remote_rel).await?;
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
                    let remote_rel = format!(".task-outputs/{}", decl.name);
                    let bytes = pods.get_file(pod_id, &remote_rel).await?;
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

    async fn exec_and_wait(
        &self,
        pod_id: &str,
        shell: &str,
        cwd: &str,
        timeout_seconds: i64,
        expected_runtime_epoch: Option<i64>,
        traceparent: Option<&str>,
    ) -> Result<(ExecutionView, String), Error> {
        let pods = self.pods()?;
        let exec_id = pods
            .start_execution_with_trace(
                pod_id,
                StartExecutionInput {
                    argv: None,
                    shell: Some(shell.to_string()),
                    cwd: Some(cwd.to_string()),
                    environment: None,
                    timeout_seconds: Some(timeout_seconds),
                    expected_runtime_epoch,
                },
                traceparent,
            )
            .await?;

        let status = loop {
            let st = pods.get_execution(pod_id, &exec_id).await?;
            if execution_is_terminal(&st) {
                break st;
            }
            tokio::time::sleep(pods.poll_interval()).await;
        };

        let logs = pods
            .read_execution_events(pod_id, &exec_id)
            .await
            .unwrap_or_default();
        Ok((status, logs))
    }

    #[allow(clippy::too_many_arguments)]
    async fn exec_and_wait_streaming(
        &self,
        pod_id: &str,
        shell: &str,
        cwd: &str,
        timeout_seconds: i64,
        expected_runtime_epoch: Option<i64>,
        check_id: &str,
        lease_token: &str,
        traceparent: Option<&str>,
    ) -> Result<(ExecutionView, String), Error> {
        let pods = self.pods()?;
        let exec_id = pods
            .start_execution_with_trace(
                pod_id,
                StartExecutionInput {
                    argv: None,
                    shell: Some(shell.to_string()),
                    cwd: Some(cwd.to_string()),
                    environment: None,
                    timeout_seconds: Some(timeout_seconds),
                    expected_runtime_epoch,
                },
                traceparent,
            )
            .await?;

        let mut streamer = CheckLogStreamer::new(
            self.forge.clone(),
            check_id.to_string(),
            lease_token.to_string(),
        );
        let mut event_cursor: i64 = 0;
        let mut full_logs = String::new();
        let mut last_stream_poll: Option<Instant> = None;

        let status = loop {
            let st = pods.get_execution(pod_id, &exec_id).await?;
            if execution_is_terminal(&st) {
                break st;
            }
            if streamer.is_supported()
                && last_stream_poll.is_none_or(|t| t.elapsed() >= self.log_flush_interval)
            {
                if let Ok((chunk, next_cursor)) = pods
                    .read_execution_events_since(pod_id, &exec_id, event_cursor)
                    .await
                {
                    event_cursor = next_cursor;
                    if !chunk.is_empty() {
                        full_logs.push_str(&chunk);
                        streamer.push(&chunk);
                    }
                }
                if streamer.pending_len() > 0 {
                    streamer.flush().await;
                }
                last_stream_poll = Some(Instant::now());
            }
            tokio::time::sleep(pods.poll_interval()).await;
        };

        if let Ok((tail, _)) = pods
            .read_execution_events_since(pod_id, &exec_id, event_cursor)
            .await
        {
            if !tail.is_empty() {
                full_logs.push_str(&tail);
                streamer.push(&tail);
            }
        }
        streamer.finish().await;
        Ok((status, full_logs))
    }

    async fn stage_repo_in_pod(
        &self,
        pod: &ProvisionedPod,
        claim: &CheckClaim,
        bundle: Option<(PreparedBundle, f64)>,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
    ) -> Result<String, Error> {
        let mut span = self.telemetry.start_span("ci.bundle.fetch", parent_ctx);
        let warm_base = self.config.pods_base_id.is_some();
        match bundle {
            None => {
                span.set_bool("ci.cache.hit", false);
                span.set_int("ci.transfer.bytes", 0);
                self.telemetry.record_phase_duration(
                    span.elapsed_secs(),
                    "bundle.fetch",
                    pool,
                    false,
                );
                span.end();
                Ok(build_clone_checkout_script(
                    &claim.git_clone_url,
                    &claim.sha,
                    claim.base_ref.as_deref(),
                    claim.base_sha.as_deref(),
                    warm_base,
                ))
            }
            Some((prepared, prepare_secs)) => {
                let cache_hit = prepared.cache_hit;
                let size_bytes = prepared.size_bytes;
                span.set_bool("ci.cache.hit", cache_hit);
                span.set_int(
                    "ci.transfer.bytes",
                    i64::try_from(size_bytes).unwrap_or(i64::MAX),
                );
                let upload_res = self
                    .pods()?
                    .upload_repo_bundle(
                        &pod.id,
                        claim,
                        &prepared,
                        self.config.inline_file_limit_bytes,
                    )
                    .await;
                let upload_secs = span.elapsed_secs();
                if let Ok(upload) = &upload_res {
                    span.set_bool("ci.bundle.reused", upload.reused);
                    eprintln!(
                        "bundle check={:?} hit={cache_hit} bytes={size_bytes} prepare_s={prepare_secs:.3} upload_s={upload_secs:.3} ok=true reused={} controller_bytes={}",
                        claim.check.id, upload.reused, upload.controller_bytes
                    );
                }
                if let Err(err) = upload_res {
                    eprintln!(
                        "bundle check={:?} hit={cache_hit} bytes={size_bytes} prepare_s={prepare_secs:.3} upload_s={upload_secs:.3} ok=false",
                        claim.check.id
                    );
                    span.set_error(err.to_string());
                    self.telemetry.record_phase_duration(
                        span.elapsed_secs(),
                        "bundle.fetch",
                        pool,
                        cache_hit,
                    );
                    span.end();
                    return Err(err);
                }
                self.telemetry.record_phase_duration(
                    span.elapsed_secs(),
                    "bundle.fetch",
                    pool,
                    cache_hit,
                );
                if size_bytes > 0 {
                    self.telemetry
                        .record_transfer_bytes(size_bytes, "bundle.fetch", cache_hit);
                }
                span.end();
                let base_ref = prepared
                    .base_branch
                    .as_deref()
                    .map(|branch| (BUNDLE_BASE_REF, branch));
                if self.config.git_mode == GitMode::Shallow {
                    Ok(build_shallow_checkout_script(
                        &prepared.head_ref,
                        &claim.sha,
                        base_ref,
                        warm_base,
                        pod.checkout_workers(),
                    ))
                } else {
                    Ok(build_bundle_checkout_script(
                        &prepared.head_ref,
                        &claim.sha,
                        base_ref,
                        warm_base,
                        pod.checkout_workers(),
                    ))
                }
            }
        }
    }

    async fn prepare_repo_bundle(&self, claim: &CheckClaim) -> Result<PreparedBundle, Error> {
        let req = BundleRequest {
            git_dir: self.git_dir(),
            repo_slug: sanitize_component(&claim.repository),
            clone_url: claim.git_clone_url.clone(),
            sha: claim.sha.clone(),
            base_ref: normalize_base_ref(claim.base_ref.as_deref()),
            base_sha: claim
                .base_sha
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_string),
            forge_token: self.config.forge_token.clone(),
            shallow: self.config.git_mode == GitMode::Shallow,
        };
        self.bundle_cache.get_or_build(req, &self.repo_locks).await
    }

    fn git_dir(&self) -> PathBuf {
        self.config.output_store.join("git")
    }

    fn tmp_dir(&self) -> PathBuf {
        self.config.output_store.join("tmp")
    }

    async fn load_cached_plan(&self, sha: &str) -> Option<Plan> {
        let bytes = self.store.get_plan(sha).await.ok()??;
        decode_plan(&bytes).ok()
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

enum StageUseTask {
    Blob(RestoreBlobJob),
    Scalar {
        remote_rel: String,
        payload: Vec<u8>,
    },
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

async fn await_stage_task(join_set: &mut JoinSet<Result<u64, Error>>) -> Result<u64, Error> {
    if let Some(joined) = join_set.join_next().await {
        match joined {
            Ok(res) => return res,
            Err(err) => {
                return Err(Error::Execution(format!(
                    "restore use staging task panicked: {err}"
                )));
            }
        }
    }
    Ok(0)
}

pub(crate) fn normalize_base_ref(raw: Option<&str>) -> Option<String> {
    let trimmed = raw?.trim();
    if trimmed.is_empty() {
        return None;
    }
    let stripped = trimmed
        .strip_prefix("refs/heads/")
        .or_else(|| trimmed.strip_prefix("refs/remotes/origin/"))
        .or_else(|| trimmed.strip_prefix("origin/"))
        .unwrap_or(trimmed);
    if stripped.is_empty() {
        None
    } else {
        Some(stripped.to_string())
    }
}

pub(crate) const MIRROR_LATEST_REF: &str = "refs/ci-mirror/latest";
const MIRROR_BASE_REF: &str = "refs/ci-mirror/base";

pub(crate) fn ensure_commit_in_mirror(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    sha: &str,
    base_sha: Option<&str>,
) -> Result<(), Error> {
    ensure_commit_in_mirror_with_depth(mirror_str, auth_args, clone_url, sha, base_sha, false)
}

pub(crate) fn ensure_commit_in_mirror_with_depth(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    sha: &str,
    base_sha: Option<&str>,
    shallow: bool,
) -> Result<(), Error> {
    ensure_commit_in_mirror_inner(
        mirror_str,
        auth_args,
        clone_url,
        sha,
        base_sha,
        shallow,
        shallow.then_some(MIRROR_LATEST_REF),
    )
}

fn ensure_commit_in_mirror_inner(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    sha: &str,
    base_sha: Option<&str>,
    shallow: bool,
    record_ref: Option<&str>,
) -> Result<(), Error> {
    let check_commit = |id: &str| {
        run_host_git_vec(&[
            "-C".into(),
            mirror_str.into(),
            "cat-file".into(),
            "-e".into(),
            format!("{id}^{{commit}}"),
        ])
    };
    let record_tip = |id: &str| {
        if let Some(target_ref) = record_ref {
            let _ = run_host_git_vec(&[
                "-C".into(),
                mirror_str.into(),
                "update-ref".into(),
                target_ref.into(),
                id.into(),
            ]);
        }
    };
    if check_commit(sha).is_ok() {
        record_tip(sha);
        return Ok(());
    }

    let has_latest = check_commit(MIRROR_LATEST_REF).is_ok();
    let has_saved_base = check_commit(MIRROR_BASE_REF).is_ok();
    let fetch = |tips: &[&str]| {
        let mut args: Vec<String> = vec!["-C".into(), mirror_str.into()];
        args.extend(auth_args.iter().cloned());
        args.extend(["fetch".into(), "-q".into(), "--no-tags".into()]);
        if shallow {
            args.push("--depth=1".into());
        }
        for tip in tips {
            args.push(format!("--negotiation-tip={tip}"));
        }
        args.extend([clone_url.into(), sha.into()]);
        run_host_git_vec(&args)
    };
    // A direct SHA fetch leaves no branch after we remove the bundle refs.
    // Give Git the claim's local, immutable base and the mirror's saved
    // commits so subsequent runs transfer only incremental deltas.
    let mut tips: Vec<&str> = Vec::new();
    if let Some(base) = base_sha.filter(|s| {
        matches!(s.len(), 40 | 64)
            && s.bytes().all(|c| c.is_ascii_hexdigit())
            && check_commit(s).is_ok()
    }) {
        tips.push(base);
    }
    if has_latest {
        tips.push(MIRROR_LATEST_REF);
    }
    if has_saved_base {
        tips.push(MIRROR_BASE_REF);
    }
    // Preserve the plain SHA fetch for older clients and servers.
    if fetch(&tips).is_err() && (tips.is_empty() || fetch(&[]).is_err()) {
        let mut fallback_args: Vec<String> = vec!["-C".into(), mirror_str.into()];
        fallback_args.extend(auth_args.iter().cloned());
        fallback_args.extend(["fetch".into(), "-q".into(), "--no-tags".into()]);
        if shallow {
            fallback_args.push("--depth=1".into());
        }
        fallback_args.extend([
            clone_url.into(),
            "+refs/heads/*:refs/heads/*".into(),
            "+refs/tags/*:refs/tags/*".into(),
        ]);
        run_host_git_vec(&fallback_args)?;
    }

    check_commit(sha)?;
    record_tip(sha);
    Ok(())
}

pub(crate) fn resolve_base_commit_in_mirror(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
) -> Option<String> {
    resolve_base_commit_in_mirror_with_depth(
        mirror_str, auth_args, clone_url, base_ref, base_sha, false,
    )
}

pub(crate) fn resolve_base_commit_in_mirror_with_depth(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
    shallow: bool,
) -> Option<String> {
    if let Some(bsha) = base_sha {
        if ensure_commit_in_mirror_inner(
            mirror_str,
            auth_args,
            clone_url,
            bsha,
            None,
            shallow,
            shallow.then_some(MIRROR_BASE_REF),
        )
        .is_ok()
        {
            return Some(bsha.to_string());
        }
        return None;
    }
    let branch = base_ref?;
    let refspec = format!("+refs/heads/{branch}:refs/heads/{branch}");
    let mut fetch_args: Vec<String> = vec!["-C".into(), mirror_str.into()];
    fetch_args.extend(auth_args.iter().cloned());
    fetch_args.extend(["fetch".into(), "-q".into(), "--no-tags".into()]);
    if shallow {
        fetch_args.push("--depth=1".into());
    }
    fetch_args.extend([clone_url.into(), refspec]);
    let _ = run_host_git_vec(&fetch_args);

    let output = Command::new("git")
        .args([
            "-C",
            mirror_str,
            "rev-parse",
            "--verify",
            &format!("refs/heads/{branch}^{{commit}}"),
        ])
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let sha = String::from_utf8_lossy(&output.stdout).trim().to_string();
    if sha.is_empty() {
        None
    } else {
        Some(sha)
    }
}

fn build_clone_checkout_script(
    clone_url: &str,
    sha: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
    warm_base: bool,
) -> String {
    let url_q = shell_quote(clone_url);
    let sha_q = shell_quote(sha);
    let base_branch = normalize_base_ref(base_ref);
    let base_sha = base_sha.map(str::trim).filter(|s| !s.is_empty());
    let base_snippet = if let Some(bsha) = base_sha {
        let branch = base_branch.as_deref().unwrap_or("main");
        let bsha_q = shell_quote(bsha);
        let target_ref_q = shell_quote(&format!("refs/remotes/origin/{branch}"));
        format!(
            "; if ! git cat-file -e {bsha_q}'^{{commit}}' 2>/dev/null; then \
               git fetch -q --no-tags {url_q} {bsha_q}; \
             fi; \
             git update-ref {target_ref_q} {bsha_q}"
        )
    } else if let Some(branch) = base_branch.as_deref() {
        let refspec_q = shell_quote(&format!(
            "+refs/heads/{branch}:refs/remotes/origin/{branch}"
        ));
        format!("; git fetch -q --no-tags {url_q} {refspec_q} || true")
    } else {
        String::new()
    };

    if warm_base {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; \
             if [ ! -d \"$WS/repo/.git\" ]; then git clone {url_q} \"$WS/repo\"; fi; \
             cd \"$WS/repo\"; \
             if ! git checkout -q --detach {sha_q} 2>/dev/null; then \
               git fetch -q --no-tags {url_q} {sha_q} && git checkout -q --detach FETCH_HEAD; \
             fi; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]{base_snippet}"
        )
    } else {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; rm -rf \"$WS/repo\"; git clone {url_q} \"$WS/repo\"; cd \"$WS/repo\"; \
             if ! git checkout --detach {sha_q} 2>/dev/null; then \
               git fetch --depth 1 origin {sha_q} && git checkout --detach FETCH_HEAD; \
             fi; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]{base_snippet}"
        )
    }
}

fn build_bundle_checkout_script(
    ref_name: &str,
    sha: &str,
    base_bundle_ref: Option<(&str, &str)>,
    warm_base: bool,
    checkout_workers: i64,
) -> String {
    let ref_q = shell_quote(ref_name);
    let sha_q = shell_quote(sha);
    let base_fetch = match base_bundle_ref {
        Some((bundle_ref, branch)) => {
            let refspec = shell_quote(&format!("+{bundle_ref}:refs/remotes/origin/{branch}"));
            format!("git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {refspec}; ")
        }
        None => String::new(),
    };
    let init = if warm_base {
        r#"if [ ! -d "$WS/repo/.git" ]; then git init -q "$WS/repo"; fi"#
    } else {
        r#"rm -rf "$WS/repo"; git init -q "$WS/repo""#
    };
    format!(
        "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
         WS=\"$PWD\"; {init}; \
         git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {ref_q}; \
         git -C \"$WS/repo\" -c checkout.workers={checkout_workers} checkout -q --detach FETCH_HEAD; \
         {base_fetch}rm -f \"$WS/.repo.bundle\"; \
         cd \"$WS/repo\"; \
         actual=$(git rev-parse HEAD); \
         [ \"$actual\" = {sha_q} ]"
    )
}

pub fn build_shallow_checkout_script(
    ref_name: &str,
    sha: &str,
    base_bundle_ref: Option<(&str, &str)>,
    warm_base: bool,
    checkout_workers: i64,
) -> String {
    let ref_q = shell_quote(ref_name);
    let sha_q = shell_quote(sha);
    let base_update = match base_bundle_ref {
        Some((bundle_ref, branch)) => {
            let target_ref_q = shell_quote(&format!("refs/remotes/origin/{branch}"));
            let src_ref_q = shell_quote(bundle_ref);
            format!(
                "git -C \"$WS/repo\" update-ref {target_ref_q} {src_ref_q}; \
                 git -C \"$WS/repo\" update-ref -d {src_ref_q} || true; "
            )
        }
        None => String::new(),
    };
    let prep = if warm_base {
        r#"rm -rf "$WS/repo/.git"; mkdir -p "$WS/repo/.git""#
    } else {
        r#"rm -rf "$WS/repo"; mkdir -p "$WS/repo/.git""#
    };
    format!(
        "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
         WS=\"$PWD\"; {prep}; \
         tar -xf \"$WS/.repo.bundle\" -C \"$WS/repo/.git\"; \
         rm -f \"$WS/.repo.bundle\"; \
         git -C \"$WS/repo\" config core.bare false; \
         git -C \"$WS/repo\" -c checkout.workers={checkout_workers} checkout -f -q --detach {ref_q}; \
         git -C \"$WS/repo\" update-ref -d {ref_q} || true; \
         {base_update}cd \"$WS/repo\"; \
         actual=$(git rev-parse HEAD); \
         [ \"$actual\" = {sha_q} ]"
    )
}

fn service_spec_to_container(spec: &ServiceSpec) -> ServiceContainerSpec {
    ServiceContainerSpec {
        name: spec.name.clone(),
        image: spec.image.clone(),
        command: spec.command.clone().filter(|c| !c.is_empty()),
        env: spec.env.clone(),
        ports: spec.ports.clone(),
        tmpfs_mount: spec.tmpfs_mount.clone(),
        rootless_builder: spec.rootless_builder,
        privileged: spec.privileged.filter(|&b| b),
        run_as_user: spec.run_as_user,
        run_as_group: spec.run_as_group,
        ephemeral_mounts: spec.ephemeral_mounts.clone(),
        resources: spec.resources.clone(),
    }
}

fn pod_resources_for_claim(claim: &CheckClaim) -> Option<PodResourcesInput> {
    let vcpu_millis = claim
        .cores
        .filter(|&c| c > 0)
        .map(|c| c.saturating_mul(1000));
    let memory_mib = claim
        .memory_gb
        .filter(|&m| m > 0)
        .map(|m| m.saturating_mul(1024));
    if vcpu_millis.is_none() && memory_mib.is_none() {
        return None;
    }
    Some(PodResourcesInput {
        vcpu_millis,
        memory_mib,
        disk_gib: None,
    })
}

fn credential_bindings_for_claim(claim: &CheckClaim) -> Option<Vec<CredentialBindingSpec>> {
    let refs = claim.credential_bindings.as_ref()?;
    let bindings: Vec<CredentialBindingSpec> = refs
        .iter()
        .map(|s| s.trim())
        .filter(|s| !s.is_empty())
        .map(|policy_ref| CredentialBindingSpec {
            name: policy_ref.to_string(),
            delivery_mode: Some(CredentialDeliveryMode::Proxy),
            source_kind: Some(CredentialSourceKind::Identityref),
            source_ref: policy_ref.to_string(),
            source_version: None,
            policy_ref: Some(policy_ref.to_string()),
            upstream_ref: None,
            target_env: None,
            base_url_env: None,
            target_path: None,
            file_mode: None,
        })
        .collect();
    if bindings.is_empty() {
        None
    } else {
        Some(bindings)
    }
}

fn strip_unknown_pod_fields(req: &mut CreatePodInput, message: &str) -> bool {
    let lower = message.to_ascii_lowercase();
    if !lower.contains("unknown") {
        return false;
    }
    let mut changed = false;
    if req.context.is_some() && lower.contains("context") {
        req.context = None;
        changed = true;
    }
    if req.base_id.is_some() && (lower.contains("baseid") || lower.contains("base_id")) {
        req.base_id = None;
        changed = true;
    }
    if req.workdir.is_some() && lower.contains("workdir") {
        req.workdir = None;
        changed = true;
    }
    if req.resources.is_some() && lower.contains("resources") {
        req.resources = None;
        changed = true;
    }
    if req.cache_mounts.is_some()
        && (lower.contains("cachemounts") || lower.contains("cache_mounts"))
    {
        req.cache_mounts = None;
        changed = true;
    }
    if req.services.is_some() && lower.contains("services") {
        req.services = None;
        changed = true;
    }
    if req.credential_bindings.is_some()
        && (lower.contains("credentialbindings") || lower.contains("credential_bindings"))
    {
        req.credential_bindings = None;
        changed = true;
    }
    if !changed {
        // Fallback: if the server rejected unknown fields without naming one
        // we matched above, strip any remaining optional extension fields.
        for slot in [
            req.context.is_some(),
            req.base_id.is_some(),
            req.workdir.is_some(),
            req.resources.is_some(),
            req.cache_mounts.is_some(),
            req.services.is_some(),
            req.credential_bindings.is_some(),
        ] {
            if slot {
                changed = true;
            }
        }
        req.context = None;
        req.base_id = None;
        req.workdir = None;
        req.resources = None;
        req.cache_mounts = None;
        req.services = None;
        req.credential_bindings = None;
    }
    changed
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

pub(crate) fn run_host_git(
    args: &[&str],
    target_dir: Option<&PathBuf>,
    create_dir: bool,
) -> Result<(), Error> {
    let mut cmd = Command::new("git");
    cmd.args(args);
    if let Some(dir) = target_dir {
        if create_dir {
            cmd.arg(dir);
        }
    }
    let output = cmd.output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(Error::Execution(format!(
            "host git {:?} failed (status {:?}): {}",
            args,
            output.status.code(),
            stderr.trim()
        )));
    }
    Ok(())
}

pub(crate) fn run_host_git_vec(args: &[String]) -> Result<(), Error> {
    let output = Command::new("git").args(args).output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        // Never leak Authorization headers if an auth-bearing command fails.
        let safe_args: Vec<&str> = args
            .iter()
            .map(|a| {
                if a.starts_with("http.extraHeader=") {
                    "http.extraHeader=<redacted>"
                } else {
                    a.as_str()
                }
            })
            .collect();
        return Err(Error::Execution(format!(
            "host git {safe_args:?} failed (status {:?}): {}",
            output.status.code(),
            stderr.trim()
        )));
    }
    Ok(())
}

/// Builds the shell script executed inside a pod to run a task's command with
/// its declared environment. Exports `SOURCE_DATE_EPOCH=0` by default for
/// reproducible build outputs before applying task-specific `env` overrides.
pub fn build_task_run_script(argv: &[String], env: &BTreeMap<String, String>) -> String {
    let mut parts = vec![
        String::from("set -e"),
        String::from(
            "export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'",
        ),
        String::from("export SOURCE_DATE_EPOCH=0"),
        String::from("WS=\"$PWD\""),
        String::from("mkdir -p \"$WS/.task-outputs\" \"$WS/.task-uses\""),
        String::from("export TASK_OUTPUTS=\"$WS/.task-outputs\""),
        String::from("export TASK_USES=\"$WS/.task-uses\""),
        String::from("cd \"$WS/repo\""),
    ];
    for (k, v) in env {
        parts.push(format!("export {k}={}", shell_quote(v)));
    }
    let cmd = argv
        .iter()
        .map(|arg| shell_quote(arg))
        .collect::<Vec<_>>()
        .join(" ");
    parts.push(format!("exec {cmd}"));
    parts.join("; ")
}

/// Builds the shell script executed inside a pod to pack a declared `paths`
/// output into `remote_rel` (relative to `$WS`). Missing candidate paths or
/// unmatched globs are skipped. Empty matches and unsafe paths fail.
pub fn build_pack_paths_script(remote_rel: &str, paths: &[String]) -> String {
    if remote_rel.contains('/') || superschematic_tasks::check_path(remote_rel).is_err() {
        return "echo 'invalid output archive name' >&2; exit 1".to_string();
    }
    if paths
        .iter()
        .any(|p| superschematic_tasks::check_pattern(p).is_err())
    {
        return "echo 'invalid output pattern' >&2; exit 1".to_string();
    }
    let script = render_pack_script(remote_rel, paths, false);
    if script.len() <= path_batch::BATCH_BYTES {
        return script;
    }
    // Drop redundant quotes on long lists of simple relative paths before
    // rejecting a command that no longer fits after the safety checks.
    render_pack_script(remote_rel, paths, true)
}

fn render_pack_script(remote_rel: &str, paths: &[String], compact: bool) -> String {
    let quote = |p: &String| {
        if compact
            && p.bytes()
                .all(|c| c.is_ascii_alphanumeric() || b"_-./".contains(&c))
        {
            p.clone()
        } else if has_wildcard(p) {
            shell_glob(p)
        } else {
            shell_quote(p)
        }
    };
    // A final symlink is itself an output. Tar must never walk through a
    // symlink on the way to a selected file, including a glob match.
    let check_parents = r#"parent=$p; while [ "${parent%/*}" != "$parent" ]; do parent=${parent%/*}; if [ -L "$parent" ]; then echo "symlink in output path: $p" >&2; exit 1; fi; done"#;
    let any_glob = paths.iter().any(|p| has_wildcard(p));
    let rel_q = shell_quote(remote_rel);
    // A task can leave hard links or symlinks at the archive destinations.
    // Unlink existing names so packing one output cannot overwrite another.
    let setup = format!(
        r#"set -e; WS="$PWD"; dest="$WS/"{rel_q}; if [ -e "$dest" ] || [ -L "$dest" ]; then rm -f -- "$dest"; fi; cd "$WS/repo""#
    );
    let size_suffix =
        format!("sz=$(wc -c < \"$dest\" | tr -d ' '); echo \"{ARCHIVE_SIZE_MARKER}$sz\"");
    let args = paths.iter().map(quote).collect::<Vec<_>>().join(" ");
    if any_glob {
        format!(
            "{setup}; bash -e -c {} _ \"$dest\"; {size_suffix}",
            shell_quote(&format!(
                "shopt -s nullglob dotglob; shopt -s globstar 2>/dev/null || true; existing=(); \
                 for p in {args}; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then {check_parents}; existing+=(\"$p\"); fi; done; \
                 if [ \"${{#existing[@]}}\" -eq 0 ]; then echo \"no output paths matched\" >&2; exit 1; fi; \
                 tar -czf \"$1\" -- \"${{existing[@]}}\""
            ))
        )
    } else {
        format!(
            "{setup}; set -- {args}; found=0; \
             for p in \"$@\"; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then {check_parents}; set -- \"$@\" \"$p\"; found=1; fi; shift; done; \
             if [ \"$found\" -eq 0 ]; then echo \"no output paths matched\" >&2; exit 1; fi; \
             tar -czf \"$dest\" -- \"$@\"; {size_suffix}"
        )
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

enum TaskAttemptOutcome {
    Reported(CheckResult),
    Preempted { execution_id: String },
}

/// Returns true only when `pods-api` confirmed the workload pod disappeared due
/// to Kubernetes node preemption or eviction (never OOMKilled, timeout, or
/// ambiguous network loss), making a single replay safe for CI tasks.
pub(crate) fn is_spot_preemption_or_eviction(status: &ExecutionView, logs: &str) -> bool {
    status.state == "lost"
        && status.oom_killed != Some(true)
        && (logs.contains("termination=Preempted") || logs.contains("termination=Evicted"))
}

// Keep terminal metadata ahead of truncated logs, including when the final SSE
// read fails. Only the sandbox response can establish an OOM, never task text.
fn execution_diagnostics(status: &ExecutionView, timeout_secs: i64) -> String {
    let mut notes = String::new();
    if status.oom_killed == Some(true) {
        notes.push_str(" oom_killed=true");
    }
    if matches!(status.state.as_str(), "lost" | "timed_out") {
        notes.push_str(&format!(
            " execution={} outcome=unknown replay_suppressed=true",
            status.id
        ));
    }
    if status.state == "timed_out" {
        notes.push_str(&format!(" timeout_seconds={timeout_secs}"));
    }
    notes
}

fn execution_rate(status: &ExecutionView) -> Option<(&str, &str)> {
    let cost = status.cost.as_ref()?;
    let rate = cost.rate_per_second.as_ref()?.as_str();
    let currency = cost.currency.as_deref()?;
    // Generic.Decimal canonicalizes zero to "0" and never uses exponents.
    (rate != "0"
        && !rate.starts_with('-')
        && currency.len() == 3
        && currency.bytes().all(|b| b.is_ascii_uppercase()))
    .then_some((rate, currency))
}

// These are scheduling hints from the terminal sandbox response. Never
// substitute the rate of another execution or parse task output for usage.
fn append_task_measurements(head: &mut String, status: &ExecutionView) {
    if let Some((rate, currency)) = execution_rate(status) {
        head.push_str(&format!(" rate_per_second={rate} currency={currency}"));
    }
    let Some(attestation) = status.attestation.as_ref() else {
        return;
    };
    let positive = |key: &str| attestation.get(key)?.as_i64().filter(|&n| n > 0);
    if let Some(peak) = positive("memoryPeakBytes") {
        head.push_str(&format!(" memory_peak_bytes={peak}"));
    }
    if let (Some(cpu), Some(elapsed)) = (positive("cpuUsageUsec"), positive("elapsedUsec")) {
        head.push_str(&format!(" cpu_usage_usec={cpu} elapsed_usec={elapsed}"));
    }
}

fn build_parallel_restore_script(remote_archives: &[String]) -> String {
    if remote_archives.len() <= 1 {
        let q = shell_quote(&remote_archives[0]);
        return format!(
            "set -e; WS=\"$PWD\"; tar -xzf \"$WS/\"{q} -C \"$WS/repo\" && rm -f \"$WS/\"{q}"
        );
    }
    // Extract each archive concurrently into an isolated per-archive staging
    // directory so parallel `tar` workers never race on `mkdir` of shared
    // parent paths (such as a shared `dist/...` tree under gVisor), then
    // merge into `$WS/repo` via hardlinks (falling back to copy when needed).
    // Uses a compact loop so tasks with 70+ upstream outputs stay well under
    // the sandbox 16 KiB shell-command limit.
    let mut args = String::new();
    for rel in remote_archives {
        args.push(' ');
        args.push_str(&shell_quote(rel));
    }
    format!(
        "set -e; WS=\"$PWD\"; S=\"$WS/.restore-tmp\"; rm -rf \"$S\"; mkdir -p \"$S\"; i=0; p=\"\"\n\
f(){{ mkdir -p \"$S/$1\" && tar -xzf \"$WS/$2\" -C \"$S/$1\" && rm -f \"$WS/$2\"; }}\n\
m(){{ for d in \"$S\"/*; do [ -d \"$d\" ] || continue; cp -alf \"$d/.\" \"$WS/repo/\" 2>/dev/null || cp -af \"$d/.\" \"$WS/repo/\"; rm -rf \"$d\"; done; }}\n\
w(){{ rc=0; for x in $p; do wait \"$x\" || rc=1; done; [ \"$rc\" -eq 0 ] || {{ rm -rf \"$S\"; exit \"$rc\"; }}; m; p=\"\"; }}\n\
for a in{args}; do f \"$i\" \"$a\" & p=\"$p $!\"; i=$((i+1)); if [ $((i % {RESTORE_MAX_CONCURRENCY})) -eq 0 ]; then w; fi; done\n\
w; rm -rf \"$S\"\n"
    )
}

fn rounded_seconds(secs: f64) -> i64 {
    if !secs.is_finite() || secs <= 0.0 {
        return 0;
    }
    (secs.round() as i64).clamp(0, 604_800)
}

fn format_summary(
    status: &ExecutionView,
    logs: &str,
    timeout_secs: i64,
    passed: bool,
    rust_cache: Option<compiler_cache::RustCache>,
) -> String {
    let att_note = if execution_has_attestation(status) {
        "attestation=present"
    } else {
        "attestation=none"
    };
    let mut head = format!(
        "state={} exit_code={} {}{}",
        status.state,
        status
            .exit_code
            .map(|c| c.to_string())
            .unwrap_or_else(|| "none".to_string()),
        att_note,
        execution_diagnostics(status, timeout_secs)
    );
    if passed && status.oom_killed != Some(true) {
        append_task_measurements(&mut head, status);
        if let Some(cache) = rust_cache {
            if cache.hits > 0 || cache.misses > 0 {
                head.push_str(&format!(
                    " compiler_cache_hits={} compiler_cache_misses={}",
                    cache.hits, cache.misses
                ));
            }
            if let Some(bytes) = cache.scratch_bytes {
                head.push_str(&format!(" scratch_bytes={bytes}"));
            }
        }
    }
    let succeeded = status.state == "exited" && status.exit_code == Some(0);
    let tail = format_log_tail(succeeded, logs);
    if tail.is_empty() {
        head
    } else {
        format!("{head}\n{tail}")
    }
}

pub(crate) fn tail_lines(text: &str, max_lines: usize) -> String {
    let lines: Vec<&str> = text.lines().collect();
    let start = lines.len().saturating_sub(max_lines);
    lines[start..].join("\n")
}

fn elapsed_seconds(start: Instant) -> i64 {
    i64::try_from(start.elapsed().as_secs().max(1)).unwrap_or(i64::MAX)
}

/// POSIX single-quote shell escaping.
pub(crate) fn shell_quote(s: &str) -> String {
    if s.is_empty() {
        return "''".to_string();
    }
    let mut out = String::with_capacity(s.len() + 2);
    out.push('\'');
    for ch in s.chars() {
        if ch == '\'' {
            out.push_str("'\\''");
        } else {
            out.push(ch);
        }
    }
    out.push('\'');
    out
}

/// Escapes a repository-relative glob pattern for bash expansion while keeping
/// `*`, `?`, `[`, `]` unquoted.
pub(crate) fn shell_glob(pattern: &str) -> String {
    let mut out = String::with_capacity(pattern.len() + 4);
    let mut chunk = String::new();
    let flush = |chunk: &mut String, out: &mut String| {
        if !chunk.is_empty() {
            out.push_str(&shell_quote(chunk));
            chunk.clear();
        }
    };
    for ch in pattern.chars() {
        if matches!(ch, '*' | '?' | '[' | ']') {
            flush(&mut chunk, &mut out);
            out.push(ch);
        } else {
            chunk.push(ch);
        }
    }
    flush(&mut chunk, &mut out);
    out
}

fn sha256_hex(bytes: &[u8]) -> String {
    let digest = Sha256::digest(bytes);
    let mut out = String::with_capacity(64);
    for b in digest {
        out.push_str(&format!("{b:02x}"));
    }
    out
}

/// Decides whether a check attempt is eligible for Spot/preemptible placement.
///
/// Never routes `plan`, checks requiring service sidecars, or preemption replays
/// onto Spot so replayed checks always finish on On-Demand nodes.
fn spot_eligible_for_claim(
    mode: &str,
    check_name: &str,
    is_plan: bool,
    has_services: bool,
    preemption_retried: bool,
) -> bool {
    if is_plan || has_services || preemption_retried {
        return false;
    }
    match mode.trim().to_ascii_lowercase().as_str() {
        "shards" => check_name.contains("-shard-"),
        "all_non_plan" | "all" => true,
        _ => false,
    }
}

#[cfg(test)]
mod restore_script_tests {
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
