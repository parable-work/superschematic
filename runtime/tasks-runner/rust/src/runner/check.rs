//! The check lifecycle is identical after each transport has staged a
//! workspace. A pod can replay once after a confirmed spot eviction.
use std::collections::BTreeMap;
use std::path::PathBuf;
use std::time::Instant;

use superschematic_tasks::{
    decode_file, decode_plan, digest_image, digest_value, Output, Plan, TestReport, OUTPUT_IMAGE,
    OUTPUT_PATHS, OUTPUT_VALUE,
};

pub(crate) use super::report::Execution;
use super::report::{Outcome, Timing};
use super::sandbox::PodExecutor;
use super::{
    apply_shard_env, claim_task_name, partition_claim_uses, resolve_task_spec, sanitize_component,
    CheckClaim, CheckLeaseGuard, Error, ExecutorMode, ProvisionedPod, RestoreBlobJob,
    WorkerContext,
};
use crate::forge::{CheckResult, OutputKind, ReportCheckOutputInput};
use crate::host_exec::{validate_claim_for_host, HostExecutor};
use crate::plan::translate_plan;
use crate::store::OutputStore;
use crate::telemetry::{
    apply_task_trace_env, check_result_outcome, executor_label, record_test_report_telemetry,
    runner_pool_label, start_check_span, SpanRecorder, TraceContext,
};
use crate::test_reports::TestReportEvaluation;

pub(crate) struct PackedPaths {
    pub path: PathBuf,
    pub content_digest: String,
    pub blob_digest: String,
    pub bytes: u64,
}

/// All paths below are relative to the workspace. The transport owns file
/// movement, command isolation, and any batching of consecutive archives.
pub(crate) trait Executor {
    async fn checkout(&self) -> Result<(), Error>;
    async fn read_file(&self, path: &str) -> Result<Vec<u8>, Error>;
    async fn put_input(&self, path: &str, bytes: &[u8]) -> Result<String, Error>;
    async fn restore(
        &self,
        blobs: Vec<RestoreBlobJob>,
        scalars: Vec<(String, Vec<u8>)>,
    ) -> Result<u64, Error>;
    fn environment(&self, declared: &BTreeMap<String, String>) -> BTreeMap<String, String>;
    /// Host plans return stdout directly. Pods redirect to plan.json.
    async fn plan(
        &self,
        argv: &[String],
        traceparent: Option<&str>,
    ) -> Result<Option<Vec<u8>>, Error>;
    async fn run(
        &self,
        argv: &[String],
        env: &BTreeMap<String, String>,
        traceparent: Option<&str>,
    ) -> Result<Execution, Error>;
    async fn evaluate(&self, reports: &[TestReport]) -> Result<TestReportEvaluation, Error>;
    async fn pack_paths(&mut self, remaining: &[Output]) -> Result<PackedPaths, Error>;
}

pub(super) struct Check<'a> {
    pub worker: &'a WorkerContext,
    pub claim: &'a CheckClaim,
    pub started: Instant,
    pub lease: CheckLeaseGuard,
    pub pool: String,
    pub parent: Option<TraceContext>,
    pub snapshot: String,
    root: SpanRecorder,
    timeout: i64,
}

enum Attempt {
    Reported(CheckResult),
    Preempted(String),
}

pub(super) fn command_timeout(seconds: Option<i64>) -> i64 {
    seconds.unwrap_or(1800).max(1)
}

async fn load_cached_plan(store: &dyn OutputStore, sha: &str) -> Result<Option<Plan>, Error> {
    // Only a real miss may resolve against the source file. Falling back
    // after a failed lookup could run a different task than the forge planned.
    let bytes = store.get_plan(sha).await?;
    Ok(bytes.as_deref().map(decode_plan).transpose()?)
}

impl WorkerContext {
    pub(super) async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        let started = Instant::now();
        let is_plan = claim.check.name == "plan";
        let root = start_check_span(&self.telemetry, &self.config, claim, is_plan);
        let mut check = Check {
            worker: self,
            claim,
            started,
            pool: runner_pool_label(&self.config),
            lease: CheckLeaseGuard::start(
                self.forge.clone(),
                claim.check.id.clone(),
                claim.lease_token.clone(),
                self.lease_renew_interval,
            ),
            parent: root.context().cloned(),
            root,
            snapshot: "unprovisioned".into(),
            timeout: command_timeout(claim.timeout_seconds),
        };
        let result = match self.config.executor {
            ExecutorMode::Host => check.run_on_host().await,
            ExecutorMode::Sandbox => check.run_in_pods().await,
        };
        check.lease.stop().await;
        let outcome = match &result {
            Ok(result) => {
                let label = check_result_outcome(result);
                if *result != CheckResult::Passed {
                    check
                        .root
                        .set_error(format!("check finished with outcome {label}"));
                }
                label
            }
            Err(err) => {
                // An unconfirmed report may already have released its lease.
                if !matches!(err, Error::UnconfirmedReport(_)) {
                    let _ = check.report(Outcome::RunnerError(err.to_string())).await;
                }
                check.root.set_error(err.to_string());
                "errored"
            }
        };
        check.root.set_str("ci.check.outcome", outcome);
        let duration = check.root.elapsed_secs();
        if is_plan {
            self.telemetry
                .record_plan_duration(duration, &check.pool, outcome);
        } else {
            self.telemetry.record_check_metrics(
                duration,
                claim.tier.as_deref().unwrap_or("ci"),
                &check.pool,
                executor_label(self.config.executor),
                outcome,
                false,
            );
        }
        check.root.end();
        result.map(|_| ())
    }
}

impl Check<'_> {
    async fn run_on_host(&mut self) -> Result<CheckResult, Error> {
        let slug = sanitize_component(&self.claim.check.id);
        self.snapshot = format!("host-rejected-{slug}");
        validate_claim_for_host(&self.worker.config, self.claim)?;
        self.snapshot = format!("host-init-{slug}");
        let mut host = HostExecutor::create(self.worker, self.claim, self.timeout)?;
        self.snapshot = host.snapshot().to_owned();
        let started = Instant::now();
        let mut phase =
            self.worker
                .telemetry
                .phase("bundle.fetch", self.parent.as_ref(), &self.pool);
        phase.cache_hit(false);
        phase.transfer(0);
        let stage = phase.finish(host.stage().await);
        let result = match stage {
            Err(err) => Err(err),
            Ok(()) => {
                self.run_check(
                    &mut host,
                    Timing {
                        transfer: started.elapsed().as_secs_f64(),
                        ..Timing::default()
                    },
                    false,
                )
                .await
            }
        };
        host.cleanup().await;
        match result? {
            Attempt::Reported(result) => Ok(result),
            Attempt::Preempted(_) => unreachable!("host executions cannot be preempted by Pods"),
        }
    }

    async fn run_in_pods(&mut self) -> Result<CheckResult, Error> {
        let mut retried = false;
        loop {
            let mut active: Option<ProvisionedPod> = None;
            self.snapshot = "unprovisioned".into();
            let ready = self
                .worker
                .prepare_workspace(
                    self.claim,
                    self.parent.as_ref(),
                    &self.pool,
                    &mut active,
                    retried,
                )
                .await;
            let result = match ready {
                Ok((pod, epoch, checkout, provision, transfer)) => {
                    self.snapshot = pod.id.clone();
                    let mut executor = PodExecutor::new(
                        self.worker,
                        self.claim,
                        pod,
                        epoch,
                        checkout,
                        self.timeout,
                    );
                    self.run_check(
                        &mut executor,
                        Timing {
                            provision,
                            transfer,
                            ..Timing::default()
                        },
                        retried,
                    )
                    .await
                }
                Err(err) => Err(err),
            };
            // The final active pod may be a replacement or only partly ready.
            if let Some(pod) = active {
                self.snapshot = pod.id;
                if let Err(err) = self.worker.pods()?.delete_pod(&self.snapshot).await {
                    eprintln!("warning: failed to terminate pod {}: {err}", self.snapshot);
                }
            }
            match result? {
                Attempt::Reported(result) => return Ok(result),
                Attempt::Preempted(id) => {
                    eprintln!(
                        "warning: check {} pod preempted/evicted (execution={id}); replaying once on a fresh pod",
                        self.claim.check.id
                    );
                    self.root.set_bool("ci.check.preemption_retried", true);
                    retried = true;
                    let _ = self
                        .worker
                        .forge
                        .heartbeat_check(&self.claim.check.id, &self.claim.lease_token)
                        .await;
                }
            }
        }
    }

    async fn run_check(
        &mut self,
        executor: &mut impl Executor,
        timing: Timing,
        retried: bool,
    ) -> Result<Attempt, Error> {
        if self.claim.check.name == "plan" {
            self.run_plan(executor).await.map(Attempt::Reported)
        } else {
            self.run_task_check(executor, timing, retried).await
        }
    }

    async fn run_plan(&mut self, executor: &impl Executor) -> Result<CheckResult, Error> {
        let config = &self.worker.config;
        let claim = self.claim;
        let args = [
            config.plan_bin.clone(),
            "tasks".into(),
            "plan".into(),
            claim.sha.clone(),
            "--file".into(),
            config.task_file.clone(),
        ];
        let phase = self
            .worker
            .telemetry
            .phase("task.execute", self.parent.as_ref(), &self.pool);
        let command = executor
            .plan(&args, phase.span.traceparent().as_deref())
            .await;
        let bytes = match phase.finish(command)? {
            Some(bytes) => bytes,
            None => executor.read_file("plan.json").await?,
        };
        let file = executor
            .read_file(&format!("repo/{}", config.task_file))
            .await?;
        let plan = decode_plan(&bytes)?;
        let file = decode_file(&file)?;
        let translated = translate_plan(&plan, &file, config, claim)?;
        self.worker.store.put_plan(&claim.sha, &bytes).await?;
        self.report(Outcome::Plan(translated)).await
    }

    async fn restore(&self, executor: &impl Executor) -> Result<(), Error> {
        let mut phase =
            self.worker
                .telemetry
                .phase("outputs.restore", self.parent.as_ref(), &self.pool);
        let (blobs, scalars) = partition_claim_uses(self.claim.uses.as_deref().unwrap_or_default());
        let count = blobs.len() + scalars.len();
        let bytes = executor.restore(blobs, scalars).await;
        if let Ok(bytes) = bytes {
            phase.artifacts(count, bytes);
        }
        phase.finish(bytes).map(|_| ())
    }

    async fn task_env(
        &self,
        executor: &impl Executor,
        declared: &BTreeMap<String, String>,
    ) -> Result<BTreeMap<String, String>, Error> {
        let mut env = declared.clone();
        apply_shard_env(&mut env, self.claim);
        if let Some(hints) = self.claim.test_timings.as_ref().filter(|h| !h.is_empty()) {
            let hints: BTreeMap<&str, i64> = hints
                .iter()
                .map(|h| (h.key.as_str(), h.duration_ms))
                .collect();
            let bytes = serde_json::to_vec(&hints).map_err(|err| {
                Error::Execution(format!("failed to serialize test timings: {err}"))
            })?;
            let path = executor.put_input(".task-timings.json", &bytes).await?;
            env.entry("TASK_TEST_TIMINGS".into()).or_insert(path);
        }
        Ok(executor.environment(&env))
    }

    async fn run_task_check(
        &mut self,
        executor: &mut impl Executor,
        mut timing: Timing,
        retried: bool,
    ) -> Result<Attempt, Error> {
        let worker = self.worker;
        let claim = self.claim;
        let checkout = Instant::now();
        executor.checkout().await?;
        timing.transfer += checkout.elapsed().as_secs_f64();
        let file = executor
            .read_file(&format!("repo/{}", worker.config.task_file))
            .await?;
        let file = decode_file(&file)?;
        let plan = load_cached_plan(worker.store.as_ref(), &claim.sha).await?;
        let name = claim_task_name(claim);
        let spec = resolve_task_spec(name, &file, plan.as_ref())?;
        if spec.run.is_empty() {
            return Err(Error::Execution(format!(
                "task {name:?} has empty run argv"
            )));
        }

        let restore = Instant::now();
        self.restore(executor).await?;
        let mut env = self.task_env(executor, &spec.env).await?;
        timing.transfer += restore.elapsed().as_secs_f64();

        let mut phase = worker
            .telemetry
            .phase("task.execute", self.parent.as_ref(), &self.pool);
        let traceparent = phase.span.traceparent();
        apply_task_trace_env(
            &mut env,
            traceparent.as_deref(),
            worker.telemetry.task_otel_endpoint(),
        );
        let execution = executor.run(&spec.run, &env, traceparent.as_deref()).await;
        if let Ok(exec) = &execution {
            if let Execution::Pod {
                status,
                preempted: true,
                ..
            } = exec
            {
                if !retried {
                    phase.span.set_error(format!(
                        "task pod preempted/evicted (execution={}); scheduling single replay",
                        status.id
                    ));
                    return phase.finish(Ok(Attempt::Preempted(status.id.clone())));
                }
            }
            if exec.result() != CheckResult::Passed {
                phase.span.set_error(exec.failure(self.timeout));
            }
        }
        timing.command = phase.span.elapsed_secs();
        let execution = phase.finish(execution)?;
        let mut result = execution.result();
        let tests = if !spec.test_reports.is_empty()
            && matches!(result, CheckResult::Passed | CheckResult::Failed)
        {
            let eval = executor.evaluate(&spec.test_reports).await?;
            if result == CheckResult::Passed && !eval.violations.is_empty() {
                result = CheckResult::Failed;
            }
            record_test_report_telemetry(&worker.telemetry, &mut self.root, &eval);
            Some(eval)
        } else {
            None
        };

        let passed = result == CheckResult::Passed;
        let mut outputs = Vec::new();
        let mut cache = None;
        if passed {
            let start = Instant::now();
            let mut phase =
                worker
                    .telemetry
                    .phase("outputs.upload", self.parent.as_ref(), &self.pool);
            let uploaded = self.collect_outputs(executor, &spec.outputs).await;
            if let Ok((values, bytes)) = &uploaded {
                phase.artifacts(values.len(), *bytes);
            }
            (outputs, _) = phase.finish(uploaded)?;
            timing.transfer += start.elapsed().as_secs_f64();
            if let Execution::Pod { status, epoch, .. } = &execution {
                cache = worker
                    .rust_cache(&self.snapshot, *epoch, claim, &spec, status)
                    .await;
            }
        }

        let summary = execution.summary(self.timeout, passed, cache, retried, tests.as_ref());
        self.report(Outcome::Task {
            result,
            summary,
            timing,
            outputs,
            tests,
        })
        .await
        .map(Attempt::Reported)
    }

    async fn collect_outputs(
        &self,
        executor: &mut impl Executor,
        declared: &[Output],
    ) -> Result<(Vec<ReportCheckOutputInput>, u64), Error> {
        let mut outputs = Vec::with_capacity(declared.len());
        let mut total_bytes = 0u64;
        for (index, decl) in declared.iter().enumerate() {
            let (kind, value, digest, bytes) = match decl.kind.as_str() {
                OUTPUT_PATHS | "" => {
                    let packed = executor.pack_paths(&declared[index..]).await?;
                    let stored = self
                        .worker
                        .store
                        .put_blob_from_file(&packed.blob_digest, &packed.path)
                        .await;
                    let _ = tokio::fs::remove_file(&packed.path).await;
                    stored?;
                    (
                        OutputKind::Paths,
                        format!("blob:{}", packed.blob_digest),
                        packed.content_digest,
                        packed.bytes,
                    )
                }
                OUTPUT_VALUE | OUTPUT_IMAGE => {
                    let bytes = executor
                        .read_file(&format!(".task-outputs/{}", decl.name))
                        .await?;
                    let len = u64::try_from(bytes.len()).unwrap_or(u64::MAX);
                    let raw = String::from_utf8_lossy(&bytes);
                    if decl.kind == OUTPUT_IMAGE {
                        let canonical = digest_image(&raw)?;
                        (OutputKind::Image, canonical.clone(), canonical, len)
                    } else {
                        let value = raw.trim_end_matches(['\r', '\n']).to_owned();
                        let digest = digest_value(&value);
                        (OutputKind::Value, value, digest, len)
                    }
                }
                other => {
                    return Err(Error::Execution(format!(
                        "unsupported output kind {other:?} for output {:?}",
                        decl.name
                    )))
                }
            };
            outputs.push(ReportCheckOutputInput {
                name: decl.name.clone(),
                kind,
                value,
                content_digest: Some(digest),
            });
            total_bytes = total_bytes.saturating_add(bytes);
        }
        Ok((outputs, total_bytes))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::LocalFileStore;

    #[test]
    fn both_executors_honor_short_timeouts() {
        assert_eq!(command_timeout(None), 1800);
        assert_eq!(command_timeout(Some(-1)), 1);
        assert_eq!(command_timeout(Some(0)), 1);
        assert_eq!(command_timeout(Some(2)), 2);
        assert_eq!(command_timeout(Some(120)), 120);
    }

    #[tokio::test]
    async fn only_a_cache_miss_can_fall_back_to_the_source_file() {
        let dir = tempfile::tempdir().unwrap();
        let store = LocalFileStore::new(dir.path());
        let sha = "a".repeat(40);
        assert!(load_cached_plan(&store, &sha).await.unwrap().is_none());
        store.put_plan(&sha, b"invalid json").await.unwrap();
        assert!(load_cached_plan(&store, &sha).await.is_err());
        let err = load_cached_plan(&store, "bad-sha").await.unwrap_err();
        assert!(err.to_string().contains("invalid commit sha"));
    }
}
