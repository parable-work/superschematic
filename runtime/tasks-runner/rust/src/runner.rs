use std::collections::BTreeMap;
use std::fs;
use std::future::Future;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use serde_json::json;
use sha2::{Digest, Sha256};
use superschematic_tasks::{
    decode_file, decode_plan, digest_image, digest_paths, digest_value, has_wildcard, File, Output,
    Plan, OUTPUT_IMAGE, OUTPUT_PATHS, OUTPUT_VALUE,
};
use tokio::sync::Mutex;
use tokio::task::JoinSet;
use tokio::time::MissedTickBehavior;

use crate::config::{GitMode, RunnerConfig, RunnerServiceStatus};
use crate::error::Error;
use crate::forge::{
    AttestationEvidence, CheckClaim, CheckResult, ClaimCheckInput, ForgeClient, OutputKind,
    RegisterRunnerInput, ReportCheckInput, ReportCheckOutputInput, ReportPlanInput, ServiceSpec,
};
use crate::health::{HealthServer, RunnerStateHandle};
use crate::plan::translate_plan;
use crate::pods::{
    execution_has_attestation, execution_is_terminal, CreatePodInput, CreateTemplateInput,
    ExecutionView, PodResourcesInput, PodsClient, ServiceContainerSpec, StartExecutionInput,
};
use crate::store::{open_output_store_with_auth, LocalFileStore, OutputStore};

const LEASE_RENEW_INTERVAL: Duration = Duration::from_secs(15);
const ARCHIVE_SIZE_MARKER: &str = "__TASKS_RUNNER_ARCHIVE_BYTES__=";

/// Stateful CI runner orchestrating the concurrent forge claim pool and pod executions.
pub struct Runner {
    config: RunnerConfig,
    forge: ForgeClient,
    pods: PodsClient,
    store: Arc<dyn OutputStore>,
    runner_id: Option<String>,
    template_id: Option<String>,
    sandbox_profile: String,
    state: RunnerStateHandle,
    lease_renew_interval: Duration,
    templates: Arc<Mutex<BTreeMap<String, String>>>,
    repo_locks: Arc<Mutex<BTreeMap<String, Arc<Mutex<()>>>>>,
}

/// Immutable shared context cloned into each concurrent check execution task.
#[derive(Clone)]
struct WorkerContext {
    config: RunnerConfig,
    forge: ForgeClient,
    pods: PodsClient,
    store: Arc<dyn OutputStore>,
    default_template_id: String,
    sandbox_profile: String,
    lease_renew_interval: Duration,
    templates: Arc<Mutex<BTreeMap<String, String>>>,
    repo_locks: Arc<Mutex<BTreeMap<String, Arc<Mutex<()>>>>>,
}

/// Background lease-renewal guard scoped to a single claimed check.
///
/// Renews the check lease throughout pod provisioning, readiness polling,
/// repository staging, output restoration, execution, and output collection.
/// Call [`Self::stop`] right before reporting the check so an in-flight
/// heartbeat never races with lease release.
struct CheckLeaseGuard {
    cancel_tx: Option<tokio::sync::oneshot::Sender<()>>,
    handle: Option<tokio::task::JoinHandle<()>>,
}

impl CheckLeaseGuard {
    fn start(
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

    async fn stop(&mut self) {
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
struct ResolvedTaskSpec {
    run: Vec<String>,
    env: BTreeMap<String, String>,
    outputs: Vec<Output>,
}

impl Runner {
    /// Creates a runner from `config`.
    pub fn new(config: RunnerConfig) -> Result<Self, Error> {
        let forge = ForgeClient::new(config.forge_url.clone(), config.forge_token.clone())?;
        let pods = PodsClient::new(config.pods_url.clone(), config.pods_token.clone())?;
        let store = open_output_store_with_auth(
            config.output_store_url.as_deref(),
            &config.output_store,
            config.output_store_token.as_deref(),
            config.gcs_metadata_url.as_deref(),
        )?;
        let state = RunnerStateHandle::from_config(&config);
        Ok(Self {
            config,
            forge,
            pods,
            store,
            runner_id: None,
            template_id: None,
            sandbox_profile: String::from("default"),
            state,
            lease_renew_interval: LEASE_RENEW_INTERVAL,
            templates: Arc::new(Mutex::new(BTreeMap::new())),
            repo_locks: Arc::new(Mutex::new(BTreeMap::new())),
        })
    }

    /// Creates a runner with custom clients (useful in tests).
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

    /// Creates a runner with custom clients and output store (useful in tests).
    pub fn with_clients_and_store(
        config: RunnerConfig,
        forge: ForgeClient,
        pods: PodsClient,
        store: Arc<dyn OutputStore>,
    ) -> Self {
        let state = RunnerStateHandle::from_config(&config);
        Self {
            config,
            forge,
            pods,
            store,
            runner_id: None,
            template_id: None,
            sandbox_profile: String::from("default"),
            state,
            lease_renew_interval: LEASE_RENEW_INTERVAL,
            templates: Arc::new(Mutex::new(BTreeMap::new())),
            repo_locks: Arc::new(Mutex::new(BTreeMap::new())),
        }
    }

    /// Overrides the interval between background check lease heartbeats (useful in tests).
    pub fn with_lease_renew_interval(mut self, interval: Duration) -> Self {
        self.lease_renew_interval = interval;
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

    /// Queries pod capabilities, ensures a pod template exists, and registers
    /// this runner with the forge.
    pub async fn bootstrap(&mut self) -> Result<String, Error> {
        fs::create_dir_all(self.config.output_store.join("blobs"))?;
        fs::create_dir_all(self.config.output_store.join("plans"))?;
        fs::create_dir_all(self.config.output_store.join("git"))?;
        fs::create_dir_all(self.config.output_store.join("tmp"))?;

        if let Ok(caps) = self.pods.capabilities().await {
            if let Some(first) = caps.profiles.first() {
                if !first.profile_id.is_empty() {
                    self.sandbox_profile = first.profile_id.clone();
                }
            }
        }

        let template_id = match &self.config.pods_template_id {
            Some(id) if !id.is_empty() => id.clone(),
            _ => {
                let digest = self.config.plan_image_digest.clone().unwrap_or_else(|| {
                    format!(
                        "sha256:{}",
                        sha256_hex(self.config.pods_image_ref.as_bytes())
                    )
                });
                self.pods
                    .ensure_template(CreateTemplateInput {
                        name: format!("tasks-runner-{}", self.config.name),
                        digest,
                        image_ref: self.config.pods_image_ref.clone(),
                        default_workdir: Some(self.config.workspace_dir.clone()),
                    })
                    .await?
            }
        };
        self.template_id = Some(template_id.clone());

        let runner_id = self
            .forge
            .register(RegisterRunnerInput {
                name: self.config.name.clone(),
                trust_class: self.config.trust_class.clone(),
                labels: self.config.labels.clone(),
                platforms: vec![self.config.platform.clone()],
                cores: i64::from(self.config.cores),
                memory_gb: i64::from(self.config.memory_gb),
            })
            .await?;
        self.runner_id = Some(runner_id.clone());
        self.state
            .set_bootstrapped(runner_id.clone(), template_id, self.sandbox_profile.clone());
        Ok(runner_id)
    }

    fn worker_context(&self) -> Result<Arc<WorkerContext>, Error> {
        let default_template_id = self
            .template_id
            .clone()
            .ok_or_else(|| Error::Pods("runner not bootstrapped: missing template_id".into()))?;
        Ok(Arc::new(WorkerContext {
            config: self.config.clone(),
            forge: self.forge.clone(),
            pods: self.pods.clone(),
            store: Arc::clone(&self.store),
            default_template_id,
            sandbox_profile: self.sandbox_profile.clone(),
            lease_renew_interval: self.lease_renew_interval,
            templates: Arc::clone(&self.templates),
            repo_locks: Arc::clone(&self.repo_locks),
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
        result
    }

    async fn run_pool<F>(&mut self, shutdown: F) -> Result<usize, Error>
    where
        F: Future<Output = ()> + Send,
    {
        if self.runner_id.is_none() {
            self.bootstrap().await?;
        }
        let runner_id = self.runner_id.clone().expect("bootstrapped runner_id");
        let ctx = self.worker_context()?;

        let mut join_set: JoinSet<(u32, u32, Result<(), Error>)> = JoinSet::new();
        let mut in_flight_cores: u32 = 0;
        let mut in_flight_memory_gb: u32 = 0;
        let mut processed = 0usize;
        let mut first_error: Option<Error> = None;
        let mut draining = false;

        let poll_interval = Duration::from_millis(self.config.poll_interval_ms.max(1));
        let mut heartbeat = tokio::time::interval(LEASE_RENEW_INTERVAL);
        heartbeat.set_missed_tick_behavior(MissedTickBehavior::Delay);
        // Consume the immediate first tick so we heartbeat after one full interval.
        heartbeat.tick().await;

        tokio::pin!(shutdown);

        loop {
            if !draining && first_error.is_none() {
                self.claim_available(
                    &runner_id,
                    &ctx,
                    &mut join_set,
                    &mut in_flight_cores,
                    &mut in_flight_memory_gb,
                    &mut first_error,
                )
                .await;
                self.state.set_counts(join_set.len(), processed);
            }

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
                    _ = heartbeat.tick() => {
                        let _ = self.forge.heartbeat_runner(&runner_id).await;
                    }
                    _ = tokio::time::sleep(poll_interval) => {}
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
                _ = heartbeat.tick() => {
                    let _ = self.forge.heartbeat_runner(&runner_id).await;
                }
                _ = tokio::time::sleep(poll_interval), if can_poll_more => {}
            }
        }
    }

    async fn claim_available(
        &self,
        runner_id: &str,
        ctx: &Arc<WorkerContext>,
        join_set: &mut JoinSet<(u32, u32, Result<(), Error>)>,
        in_flight_cores: &mut u32,
        in_flight_memory_gb: &mut u32,
        first_error: &mut Option<Error>,
    ) {
        while join_set.len() < self.config.max_concurrency {
            let free_cores = self.config.cores.saturating_sub(*in_flight_cores);
            let free_memory_gb = self.config.memory_gb.saturating_sub(*in_flight_memory_gb);
            if free_cores == 0 || free_memory_gb == 0 {
                break;
            }
            let claimed = match self
                .forge
                .claim(ClaimCheckInput {
                    runner_id: runner_id.to_string(),
                    labels: self.config.labels.clone(),
                    free_cores: i64::from(free_cores),
                    free_memory_gb: i64::from(free_memory_gb),
                })
                .await
            {
                Ok(c) => c,
                Err(err) => {
                    *first_error = Some(err);
                    break;
                }
            };
            let Some(claim) = claimed else {
                break;
            };
            let req_cores = claim_resource(claim.cores, free_cores);
            let req_mem = claim_resource(claim.memory_gb, free_memory_gb);
            *in_flight_cores = in_flight_cores.saturating_add(req_cores);
            *in_flight_memory_gb = in_flight_memory_gb.saturating_add(req_mem);
            let worker_ctx = Arc::clone(ctx);
            join_set.spawn(async move {
                let res = worker_ctx.execute_claimed_check(&claim).await;
                (req_cores, req_mem, res)
            });
        }
    }

    /// Executes one claimed check (either `plan` or a concrete task).
    pub async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        let ctx = self.worker_context()?;
        ctx.execute_claimed_check(claim).await
    }
}

fn record_joined_check(
    joined: Result<(u32, u32, Result<(), Error>), tokio::task::JoinError>,
    in_flight_cores: &mut u32,
    in_flight_memory_gb: &mut u32,
    processed: &mut usize,
    first_error: &mut Option<Error>,
) {
    match joined {
        Ok((req_cores, req_mem, res)) => {
            *in_flight_cores = in_flight_cores.saturating_sub(req_cores);
            *in_flight_memory_gb = in_flight_memory_gb.saturating_sub(req_mem);
            match res {
                Ok(()) => *processed += 1,
                Err(err) => {
                    if first_error.is_none() {
                        *first_error = Some(err);
                    }
                }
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
    async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        let start = Instant::now();
        let mut lease_guard = CheckLeaseGuard::start(
            self.forge.clone(),
            claim.check.id.clone(),
            claim.lease_token.clone(),
            self.lease_renew_interval,
        );
        let pod_id = match self.provision_pod(claim).await {
            Ok(id) => id,
            Err(err) => {
                lease_guard.stop().await;
                return Err(err);
            }
        };
        let outcome = if claim.check.name == "plan" {
            self.run_plan_in_pod(&pod_id, claim, start, &mut lease_guard)
                .await
        } else {
            self.run_task_in_pod(&pod_id, claim, start, &mut lease_guard)
                .await
        };
        let delete_res = self.pods.delete_pod(&pod_id).await;
        if let Err(ref err) = delete_res {
            eprintln!("warning: failed to terminate pod {pod_id}: {err}");
        }
        lease_guard.stop().await;
        if let Err(ref err) = outcome {
            // Best-effort error report so the check does not hang in running state.
            let _ = self
                .forge
                .report_check(
                    &claim.check.id,
                    ReportCheckInput {
                        lease_token: claim.lease_token.clone(),
                        result: CheckResult::Errored,
                        summary: format!("runner error: {err}"),
                        runner_seconds: elapsed_seconds(start),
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
                            snapshot: pod_id.clone(),
                            sandbox: self.sandbox_profile.clone(),
                        },
                        outputs: Vec::new(),
                    },
                )
                .await;
        }
        outcome
    }

    async fn resolve_template_for_claim(&self, claim: &CheckClaim) -> Result<String, Error> {
        let Some(digest) = claim
            .image_digest
            .as_deref()
            .filter(|d| !d.trim().is_empty())
        else {
            return Ok(self.default_template_id.clone());
        };
        let Some(image_ref) = self.config.image_map.get(digest) else {
            return Ok(self.default_template_id.clone());
        };

        let mut cache = self.templates.lock().await;
        if let Some(existing) = cache.get(digest) {
            return Ok(existing.clone());
        }
        let short = sha256_hex(digest.as_bytes());
        let name = format!("tasks-runner-{}-{}", self.config.name, &short[..12]);
        let template_id = self
            .pods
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

    async fn provision_pod(&self, claim: &CheckClaim) -> Result<String, Error> {
        let template_id = self.resolve_template_for_claim(claim).await?;
        let pipeline_run_id = claim.check.pipeline_run_id.clone().unwrap_or_default();
        let context = json!({
            "repository": claim.repository,
            "check_id": claim.check.id,
            "pipeline_run_id": pipeline_run_id,
            "sha": claim.sha,
            "task": claim.check.name,
        });
        let labels = json!({
            "runner": self.config.name,
            "check": claim.check.name,
            "repository": claim.repository,
            "task": claim.check.name,
        });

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

        let mut req = CreatePodInput {
            template_id,
            trust_class: Some(self.config.pods_trust_class.clone()),
            base_id: self.config.pods_base_id.clone(),
            workdir: Some(self.config.workspace_dir.clone()),
            resources,
            cache_mounts,
            services,
            context: Some(context),
            labels: Some(labels),
        };
        let mut idempotency_key = format!("check-{}", claim.check.id);
        for attempt in 0..3 {
            match self.pods.create_pod(&idempotency_key, req.clone()).await {
                Ok(pod_id) => return Ok(pod_id),
                Err(Error::Http {
                    status: 400,
                    ref message,
                    ..
                }) => {
                    let had_context = req.context.is_some();
                    let had_others = (
                        req.base_id.is_some(),
                        req.workdir.is_some(),
                        req.resources.is_some(),
                        req.cache_mounts.is_some(),
                        req.services.is_some(),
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
                            );
                    idempotency_key = if attempt == 0 && only_context_stripped {
                        format!("check-{}-nocontext", claim.check.id)
                    } else {
                        format!("check-{}-compat-{}", claim.check.id, attempt + 1)
                    };
                }
                Err(err) => return Err(err),
            }
        }
        self.pods.create_pod(&idempotency_key, req).await
    }

    async fn run_plan_in_pod(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        start: Instant,
        lease_guard: &mut CheckLeaseGuard,
    ) -> Result<(), Error> {
        let ready_timeout = Duration::from_secs(self.config.pod_ready_timeout_secs);
        let runtime_epoch = self.pods.wait_pod_ready(pod_id, ready_timeout).await?;
        let timeout_secs = claim.timeout_seconds.unwrap_or(1800).max(60);

        let checkout_cmd = self.stage_repo_in_pod(pod_id, claim).await?;
        let plan_cmd = format!(
            "{checkout_cmd} && {} tasks plan {} --file {} > \"$WS/plan.json\"",
            shell_quote(&self.config.plan_bin),
            shell_quote(&claim.sha),
            shell_quote(&self.config.task_file),
        );

        let (status, logs) = self
            .exec_and_wait(
                pod_id,
                &plan_cmd,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
            )
            .await?;

        if status.state != "exited" || status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "plan command failed (state={}, exit_code={:?}): {}",
                status.state,
                status.exit_code,
                tail_lines(&logs, 20)
            )));
        }

        let tmp_plan = self
            .tmp_dir()
            .join(format!("plan-{}.json", sanitize_component(&claim.check.id)));
        let plan_dl = self
            .pods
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
        let file_bytes = self.pods.get_file(pod_id, &task_file_path).await?;

        let plan = decode_plan(&plan_bytes)?;
        let file = decode_file(&file_bytes)?;

        // Cache the raw decoded plan by commit SHA so downstream expanded
        // family and multi-platform tasks can read their resolved run/env/outputs.
        let _ = self.store.put_plan(&claim.sha, &plan_bytes).await;

        let forge_plan = translate_plan(&plan, &file, &self.config, claim)?;

        lease_guard.stop().await;

        let _ = self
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
            .await?;
        Ok(())
    }

    async fn run_task_in_pod(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        start: Instant,
        lease_guard: &mut CheckLeaseGuard,
    ) -> Result<(), Error> {
        let ready_timeout = Duration::from_secs(self.config.pod_ready_timeout_secs);
        let runtime_epoch = self.pods.wait_pod_ready(pod_id, ready_timeout).await?;
        let timeout_secs = claim.timeout_seconds.unwrap_or(1800).max(60);

        let checkout_cmd = self.stage_repo_in_pod(pod_id, claim).await?;
        let (clone_status, clone_logs) = self
            .exec_and_wait(
                pod_id,
                &checkout_cmd,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
            )
            .await?;
        if clone_status.state != "exited" || clone_status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "git checkout failed (state={}, exit_code={:?}): {}",
                clone_status.state,
                clone_status.exit_code,
                tail_lines(&clone_logs, 20)
            )));
        }

        let task_file_path = format!("repo/{}", self.config.task_file);
        let file_bytes = self.pods.get_file(pod_id, &task_file_path).await?;
        let file = decode_file(&file_bytes)?;
        let cached_plan = self.load_cached_plan(&claim.sha).await;
        let spec = resolve_task_spec(&claim.check.name, &file, cached_plan.as_ref())?;

        // Restore upstream outputs before running the task.
        self.restore_uses(pod_id, claim, timeout_secs, runtime_epoch)
            .await?;

        // Run the task command with its declared environment inside repo.
        let run_script = build_task_run_script(&spec.run, &spec.env);
        let (exec_status, logs) = self
            .exec_and_wait(
                pod_id,
                &run_script,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
            )
            .await?;

        let result = match (exec_status.state.as_str(), exec_status.exit_code) {
            ("exited", Some(0)) => CheckResult::Passed,
            ("exited", _) => CheckResult::Failed,
            _ => CheckResult::Errored,
        };

        let mut outputs = Vec::new();
        if result == CheckResult::Passed {
            outputs = self
                .collect_outputs(pod_id, claim, &spec.outputs, timeout_secs, runtime_epoch)
                .await?;
        }

        let summary = format_summary(&exec_status, &logs);

        lease_guard.stop().await;

        let _ = self
            .forge
            .report_check(
                &claim.check.id,
                ReportCheckInput {
                    lease_token: claim.lease_token.clone(),
                    result,
                    summary,
                    runner_seconds: elapsed_seconds(start),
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
                },
            )
            .await?;
        Ok(())
    }

    async fn restore_uses(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<(), Error> {
        let mut restore_cmds = Vec::new();
        let uses = claim.uses.as_deref().unwrap_or(&[]);
        for (idx, u) in uses.iter().enumerate() {
            let Some(val) = u.value.as_deref() else {
                continue;
            };
            if let Some(hex) = val.strip_prefix("blob:") {
                let tmp_blob = self.tmp_dir().join(format!(
                    "restore-{}-{idx}-{}.tar.gz",
                    sanitize_component(&claim.check.id),
                    &hex[..hex.len().min(12)]
                ));
                let found = self.store.get_blob_to_file(hex, &tmp_blob).await?;
                if !found {
                    return Err(Error::Execution(format!(
                        "missing output blob for {}.{} ({val}) in output store",
                        u.task, u.output
                    )));
                }
                let remote_rel = format!(".restore-{idx}.tar.gz");
                let upload_res = self
                    .pods
                    .upload_file_from_path(
                        pod_id,
                        &remote_rel,
                        &tmp_blob,
                        Some("0644"),
                        self.config.inline_file_limit_bytes,
                    )
                    .await;
                let _ = fs::remove_file(&tmp_blob);
                upload_res?;
                restore_cmds.push(format!("tar -xzf \"$WS/{remote_rel}\" -C \"$WS/repo\""));
            } else {
                let remote_rel = format!(".task-uses/{}/{}", u.task, u.output);
                let mut payload = val.as_bytes().to_vec();
                if !payload.ends_with(b"\n") {
                    payload.push(b'\n');
                }
                self.pods
                    .put_file(pod_id, &remote_rel, &payload, Some("0644"))
                    .await?;
            }
        }
        if !restore_cmds.is_empty() {
            let script = format!("set -e; WS=\"$PWD\"; {}", restore_cmds.join(" && "));
            let (status, logs) = self
                .exec_and_wait(
                    pod_id,
                    &script,
                    &self.config.workspace_dir,
                    timeout_secs,
                    runtime_epoch,
                )
                .await?;
            if status.state != "exited" || status.exit_code != Some(0) {
                return Err(Error::Execution(format!(
                    "failed to restore upstream outputs (state={}, exit_code={:?}): {}",
                    status.state,
                    status.exit_code,
                    tail_lines(&logs, 20)
                )));
            }
        }
        Ok(())
    }

    async fn collect_outputs(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        declared: &[Output],
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<Vec<ReportCheckOutputInput>, Error> {
        let mut out = Vec::with_capacity(declared.len());
        for decl in declared {
            match decl.kind.as_str() {
                OUTPUT_PATHS | "" => {
                    let remote_rel = format!(".out-{}.tar.gz", decl.name);
                    let pack_script = build_pack_paths_script(&remote_rel, &decl.paths);
                    let (status, logs) = self
                        .exec_and_wait(
                            pod_id,
                            &pack_script,
                            &self.config.workspace_dir,
                            timeout_secs,
                            runtime_epoch,
                        )
                        .await?;
                    if status.state != "exited" || status.exit_code != Some(0) {
                        return Err(Error::Execution(format!(
                            "failed to pack paths output {:?} (state={}, exit_code={:?}): {}",
                            decl.name,
                            status.state,
                            status.exit_code,
                            tail_lines(&logs, 20)
                        )));
                    }
                    let known_size = parse_archive_size_marker(&logs);
                    let tmp_archive = self.tmp_dir().join(format!(
                        "out-{}-{}.tar.gz",
                        sanitize_component(&claim.check.id),
                        sanitize_component(&decl.name)
                    ));
                    let dl_res = self
                        .pods
                        .download_file_to_path(
                            pod_id,
                            &remote_rel,
                            &tmp_archive,
                            known_size,
                            self.config.inline_file_limit_bytes,
                        )
                        .await;
                    let (blob_digest, _size) = match dl_res {
                        Ok(pair) => pair,
                        Err(err) => {
                            let _ = fs::remove_file(&tmp_archive);
                            return Err(err);
                        }
                    };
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
                    let bytes = self.pods.get_file(pod_id, &remote_rel).await?;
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
                    let bytes = self.pods.get_file(pod_id, &remote_rel).await?;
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
        Ok(out)
    }

    async fn exec_and_wait(
        &self,
        pod_id: &str,
        shell: &str,
        cwd: &str,
        timeout_seconds: i64,
        expected_runtime_epoch: Option<i64>,
    ) -> Result<(ExecutionView, String), Error> {
        let exec_id = self
            .pods
            .start_execution(
                pod_id,
                StartExecutionInput {
                    argv: None,
                    shell: Some(shell.to_string()),
                    cwd: Some(cwd.to_string()),
                    environment: None,
                    timeout_seconds: Some(timeout_seconds),
                    expected_runtime_epoch,
                },
            )
            .await?;

        let status = loop {
            let st = self.pods.get_execution(pod_id, &exec_id).await?;
            if execution_is_terminal(&st) {
                break st;
            }
            tokio::time::sleep(self.pods.poll_interval()).await;
        };

        let logs = self
            .pods
            .read_execution_events(pod_id, &exec_id)
            .await
            .unwrap_or_default();
        Ok((status, logs))
    }

    async fn stage_repo_in_pod(&self, pod_id: &str, claim: &CheckClaim) -> Result<String, Error> {
        let warm_base = self.config.pods_base_id.is_some();
        match self.config.git_mode {
            GitMode::Clone => Ok(build_clone_checkout_script(
                &claim.git_clone_url,
                &claim.sha,
                warm_base,
            )),
            GitMode::Bundle => {
                let (ref_name, bundle_path) = self.prepare_repo_bundle(claim).await?;
                let upload_res = self
                    .pods
                    .upload_file_from_path(
                        pod_id,
                        ".repo.bundle",
                        &bundle_path,
                        Some("0600"),
                        self.config.inline_file_limit_bytes,
                    )
                    .await;
                let _ = fs::remove_file(&bundle_path);
                upload_res?;
                Ok(build_bundle_checkout_script(
                    &ref_name, &claim.sha, warm_base,
                ))
            }
        }
    }

    async fn repo_lock(&self, repo_slug: &str) -> Arc<Mutex<()>> {
        let mut locks = self.repo_locks.lock().await;
        Arc::clone(
            locks
                .entry(repo_slug.to_string())
                .or_insert_with(|| Arc::new(Mutex::new(()))),
        )
    }

    async fn prepare_repo_bundle(&self, claim: &CheckClaim) -> Result<(String, PathBuf), Error> {
        let git_dir = self.git_dir();
        let repo_slug = sanitize_component(&claim.repository);
        let check_slug = sanitize_component(&claim.check.id);
        let clone_url = claim.git_clone_url.clone();
        let sha = claim.sha.clone();
        let forge_token = self.config.forge_token.clone();

        // Serialize git mirror operations per repository so concurrent checks
        // for the same repository never contend on `.git` lockfiles.
        let lock = self.repo_lock(&repo_slug).await;
        let _guard = lock.lock_owned().await;

        tokio::task::spawn_blocking(move || {
            let _hold_guard = _guard;
            fs::create_dir_all(&git_dir)?;
            let mirror_dir = git_dir.join(format!("{repo_slug}.git"));
            if !mirror_dir.exists() {
                run_host_git(&["init", "--bare", "-q"], Some(&mirror_dir), true)?;
            }

            let mut auth_args: Vec<String> = Vec::new();
            if let Some(ref tok) = forge_token {
                if !tok.is_empty() {
                    auth_args.push("-c".to_string());
                    auth_args.push(format!("http.extraHeader=Authorization: Bearer {tok}"));
                }
            }

            // Try direct SHA fetch first; fall back to fetching all heads/tags
            // for git servers that do not allow uploadpack.allowReachableSHA1InWant.
            let mirror_str = mirror_dir.to_string_lossy().into_owned();
            let mut direct_args: Vec<String> = vec!["-C".into(), mirror_str.clone()];
            direct_args.extend(auth_args.iter().cloned());
            direct_args.extend([
                "fetch".into(),
                "-q".into(),
                "--no-tags".into(),
                clone_url.clone(),
                sha.clone(),
            ]);

            if run_host_git_vec(&direct_args).is_err() {
                let mut fallback_args: Vec<String> = vec!["-C".into(), mirror_str.clone()];
                fallback_args.extend(auth_args.iter().cloned());
                fallback_args.extend([
                    "fetch".into(),
                    "-q".into(),
                    "--no-tags".into(),
                    clone_url.clone(),
                    "+refs/heads/*:refs/heads/*".into(),
                    "+refs/tags/*:refs/tags/*".into(),
                ]);
                run_host_git_vec(&fallback_args)?;
            }

            let commit_obj = format!("{sha}^{{commit}}");
            run_host_git_vec(&[
                "-C".into(),
                mirror_str.clone(),
                "cat-file".into(),
                "-e".into(),
                commit_obj,
            ])?;

            let ref_name = format!("refs/tmp/{check_slug}");
            let bundle_path = git_dir.join(format!("{check_slug}.bundle"));
            let _ = fs::remove_file(&bundle_path);

            run_host_git_vec(&[
                "-C".into(),
                mirror_str.clone(),
                "update-ref".into(),
                ref_name.clone(),
                sha.clone(),
            ])?;

            let bundle_str = bundle_path.to_string_lossy().into_owned();
            let create_res = run_host_git_vec(&[
                "-C".into(),
                mirror_str.clone(),
                "bundle".into(),
                "create".into(),
                "-q".into(),
                bundle_str,
                ref_name.clone(),
            ]);
            let _ = run_host_git_vec(&[
                "-C".into(),
                mirror_str,
                "update-ref".into(),
                "-d".into(),
                ref_name.clone(),
            ]);
            create_res?;

            Ok((ref_name, bundle_path))
        })
        .await
        .map_err(|err| Error::Execution(format!("host git bundle task failed: {err}")))?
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

fn resolve_task_spec(
    name: &str,
    file: &File,
    cached_plan: Option<&Plan>,
) -> Result<ResolvedTaskSpec, Error> {
    if let Some(plan) = cached_plan {
        if let Some(pt) = plan.tasks.get(name) {
            if let Some(ref run) = pt.run {
                if !run.is_empty() {
                    return Ok(ResolvedTaskSpec {
                        run: run.clone(),
                        env: pt.env.clone().unwrap_or_default(),
                        outputs: pt.outputs.clone().unwrap_or_default(),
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
        run: task.run.clone(),
        env: task.env.clone(),
        outputs: task.outputs.clone(),
    })
}

fn build_clone_checkout_script(clone_url: &str, sha: &str, warm_base: bool) -> String {
    let url_q = shell_quote(clone_url);
    let sha_q = shell_quote(sha);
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
             [ \"$actual\" = {sha_q} ]"
        )
    } else {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; rm -rf \"$WS/repo\"; git clone {url_q} \"$WS/repo\"; cd \"$WS/repo\"; \
             if ! git checkout --detach {sha_q} 2>/dev/null; then \
               git fetch --depth 1 origin {sha_q} && git checkout --detach FETCH_HEAD; \
             fi; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]"
        )
    }
}

fn build_bundle_checkout_script(ref_name: &str, sha: &str, warm_base: bool) -> String {
    let ref_q = shell_quote(ref_name);
    let sha_q = shell_quote(sha);
    if warm_base {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; \
             if [ ! -d \"$WS/repo/.git\" ]; then git init -q \"$WS/repo\"; fi; \
             git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {ref_q}; \
             git -C \"$WS/repo\" checkout -q --detach FETCH_HEAD; \
             rm -f \"$WS/.repo.bundle\"; \
             cd \"$WS/repo\"; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]"
        )
    } else {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; rm -rf \"$WS/repo\"; \
             git init -q \"$WS/repo\"; \
             git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {ref_q}; \
             git -C \"$WS/repo\" checkout -q --detach FETCH_HEAD; \
             rm -f \"$WS/.repo.bundle\"; \
             cd \"$WS/repo\"; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]"
        )
    }
}

fn service_spec_to_container(spec: &ServiceSpec) -> ServiceContainerSpec {
    ServiceContainerSpec {
        name: spec.name.clone(),
        image: spec.image.clone(),
        env: spec.env.clone(),
        ports: spec.ports.clone(),
        tmpfs_mount: spec.tmpfs_mount.clone(),
    }
}

fn pod_resources_for_claim(claim: &CheckClaim) -> Option<PodResourcesInput> {
    let vcpu_millis = claim
        .cores
        .filter(|&c| c > 1)
        .map(|c| c.saturating_mul(1000));
    let memory_mib = claim
        .memory_gb
        .filter(|&m| m > 2)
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
    }
    changed
}

fn sanitize_component(raw: &str) -> String {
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

fn run_host_git(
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

fn run_host_git_vec(args: &[String]) -> Result<(), Error> {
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
/// unmatched globs are skipped; the script fails only when zero entries match.
pub fn build_pack_paths_script(remote_rel: &str, paths: &[String]) -> String {
    let any_glob = paths.iter().any(|p| has_wildcard(p));
    let rel_q = shell_quote(remote_rel);
    let size_suffix =
        format!("sz=$(wc -c < \"$WS/\"{rel_q} | tr -d ' '); echo \"{ARCHIVE_SIZE_MARKER}$sz\"");
    if any_glob {
        let globs = paths
            .iter()
            .map(|p| shell_glob(p))
            .collect::<Vec<_>>()
            .join(" ");
        format!(
            "set -e; WS=\"$PWD\"; cd \"$WS/repo\"; bash -e -c {} _ \"$WS/{}\"; {size_suffix}",
            shell_quote(&format!(
                "shopt -s nullglob dotglob; shopt -s globstar 2>/dev/null || true; existing=(); \
                 for p in {globs}; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then existing+=(\"$p\"); fi; done; \
                 if [ \"${{#existing[@]}}\" -eq 0 ]; then echo \"no output paths matched\" >&2; exit 1; fi; \
                 tar -czf \"$1\" -- \"${{existing[@]}}\""
            )),
            remote_rel
        )
    } else {
        let args = paths
            .iter()
            .map(|p| shell_quote(p))
            .collect::<Vec<_>>()
            .join(" ");
        format!(
            "set -e; WS=\"$PWD\"; cd \"$WS/repo\"; set -- {args}; found=0; \
             for p in \"$@\"; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then set -- \"$@\" \"$p\"; found=1; fi; shift; done; \
             if [ \"$found\" -eq 0 ]; then echo \"no output paths matched\" >&2; exit 1; fi; \
             tar -czf \"$WS/\"{rel_q} -- \"$@\"; {size_suffix}"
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

fn format_summary(status: &ExecutionView, logs: &str) -> String {
    let att_note = if execution_has_attestation(status) {
        "attestation=present"
    } else {
        "attestation=none"
    };
    let head = format!(
        "state={} exit_code={} {}",
        status.state,
        status
            .exit_code
            .map(|c| c.to_string())
            .unwrap_or_else(|| "none".to_string()),
        att_note
    );
    let tail = tail_lines(logs, 20);
    if tail.is_empty() {
        head
    } else {
        format!("{head}\n{tail}")
    }
}

fn tail_lines(text: &str, max_lines: usize) -> String {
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
fn shell_glob(pattern: &str) -> String {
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
