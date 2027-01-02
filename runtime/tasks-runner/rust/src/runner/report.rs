//! Produce a forge report from the check outcome, with the same evidence,
//! timing, and lease-release rules for both execution transports.
use std::time::Instant;

use super::check::Check;
use super::{compiler_cache, execution_has_attestation, Error, ExecutionView};
use crate::config::ExecutorMode;
use crate::forge::{
    AttestationEvidence, CheckResult, ReportCheckInput, ReportCheckOutputInput, ReportPlanInput,
    SubmittedPlan, TestCaseTiming,
};
use crate::log_stream::format_log_tail;
use crate::test_reports::{format_test_report_summary, TestReportEvaluation};

#[derive(Default)]
pub(super) struct Timing {
    pub provision: f64,
    pub transfer: f64,
    pub command: f64,
}

pub(super) enum Outcome {
    Plan(SubmittedPlan),
    Task {
        result: CheckResult,
        summary: String,
        timing: Timing,
        outputs: Vec<ReportCheckOutputInput>,
        tests: Option<TestReportEvaluation>,
    },
    RunnerError(String),
}

impl Check<'_> {
    pub(super) async fn report(&mut self, outcome: Outcome) -> Result<CheckResult, Error> {
        // Ensure no final heartbeat can race lease release.
        self.lease.stop().await;
        let ctx = self.worker;
        let claim = self.claim;
        let host = ctx.config.executor == ExecutorMode::Host;
        let lease_token = claim.lease_token.clone();
        let mut image_digest = claim.image_digest.clone();
        let mut toolchain = claim.toolchain.clone();
        if host {
            // A rejected claim must carry its original image in the error
            // report. An accepted host execution attests its toolchain only.
            if !matches!(outcome, Outcome::RunnerError(_)) {
                image_digest = None;
            }
            if image_digest.is_none() && toolchain.is_none() {
                toolchain = ctx.config.toolchain_digest.clone();
            }
        } else if image_digest.is_none() && !matches!(outcome, Outcome::Task { .. }) {
            image_digest = ctx.config.plan_image_digest.clone();
        }
        let platform = Some(
            claim
                .platform
                .clone()
                .unwrap_or_else(|| ctx.config.platform.clone()),
        );
        let evidence = AttestationEvidence {
            fetched_sha: claim.sha.clone(),
            snapshot: self.snapshot.clone(),
            sandbox: ctx.sandbox_profile.clone(),
        };
        let runner_seconds = elapsed_seconds(self.started);
        let phase = ctx
            .telemetry
            .phase("check.report", self.parent.as_ref(), &self.pool);
        let (result, summary, timing, outputs, tests) = match outcome {
            Outcome::Plan(plan) => {
                let report = ReportPlanInput {
                    lease_token,
                    image_digest,
                    toolchain,
                    platform,
                    runner_seconds,
                    evidence,
                    plan,
                };
                return phase
                    .finish(ctx.forge.report_plan(&claim.check.id, report).await)
                    .map(|_| CheckResult::Passed);
            }
            Outcome::Task {
                result,
                summary,
                timing,
                outputs,
                tests,
            } => (result, summary, Some(timing), outputs, tests),
            Outcome::RunnerError(message) => (
                CheckResult::Errored,
                format!("runner error: {message}"),
                None,
                Vec::new(),
                None,
            ),
        };

        let report = ReportCheckInput {
            lease_token,
            result,
            summary,
            runner_seconds,
            provision_seconds: timing.as_ref().map(|t| rounded_seconds(t.provision)),
            transfer_seconds: timing.as_ref().map(|t| rounded_seconds(t.transfer)),
            command_seconds: timing.as_ref().map(|t| rounded_seconds(t.command)),
            image_digest,
            toolchain,
            platform,
            evidence,
            outputs,
            test_timings: tests.filter(|eval| !eval.timings.is_empty()).map(|eval| {
                eval.timings
                    .into_iter()
                    .map(|t| TestCaseTiming {
                        key: t.key,
                        duration_ms: i64::try_from(t.duration_ms).unwrap_or(86_400_000),
                        outcome: t.outcome,
                    })
                    .collect()
            }),
        };
        phase
            .finish(ctx.forge.report_check(&claim.check.id, report).await)
            .map(|_| result)
    }
}

pub(crate) enum Execution {
    Host {
        state: String,
        exit_code: Option<i64>,
        logs: String,
    },
    Pod {
        status: Box<ExecutionView>,
        logs: String,
        preempted: bool,
        epoch: Option<i64>,
    },
}

impl Execution {
    fn status(&self) -> (&str, Option<i64>) {
        match self {
            Self::Host {
                state, exit_code, ..
            } => (state, *exit_code),
            Self::Pod { status, .. } => (&status.state, status.exit_code),
        }
    }

    pub(super) fn result(&self) -> CheckResult {
        match self.status() {
            ("exited", Some(0)) => CheckResult::Passed,
            ("exited", _) => CheckResult::Failed,
            _ => CheckResult::Errored,
        }
    }

    pub(super) fn failure(&self, timeout: i64) -> String {
        let (state, code) = self.status();
        let details = match self {
            Self::Pod { status, .. } => execution_diagnostics(status, timeout),
            Self::Host { .. } => String::new(),
        };
        format!("task exited with state={state} exit_code={code:?}{details}")
    }

    pub(super) fn summary(
        &self,
        timeout: i64,
        passed: bool,
        rust_cache: Option<compiler_cache::RustCache>,
        retried: bool,
        tests: Option<&TestReportEvaluation>,
    ) -> String {
        let (state, code) = self.status();
        let exit = code
            .map(|c| c.to_string())
            .unwrap_or_else(|| "none".to_owned());
        let mut summary = format!("state={state} exit_code={exit}");
        let logs = match self {
            Self::Host { logs, .. } => {
                summary.push_str(" executor=host");
                logs
            }
            Self::Pod { status, logs, .. } => {
                summary.push_str(if execution_has_attestation(status) {
                    " attestation=present"
                } else {
                    " attestation=none"
                });
                summary.push_str(&execution_diagnostics(status, timeout));
                if passed && status.oom_killed != Some(true) {
                    append_task_measurements(&mut summary, status, rust_cache);
                }
                logs
            }
        };
        if retried {
            summary.push_str(" preemption_retried=true");
        }
        let tail = format_log_tail(self.result() == CheckResult::Passed, logs);
        if !tail.is_empty() {
            summary.push('\n');
            summary.push_str(&tail);
        }
        if let Some(eval) = tests {
            summary.push('\n');
            summary.push_str(&format_test_report_summary(eval));
        }
        summary
    }
}

// Keep terminal metadata ahead of truncated logs, including when the final SSE
// read fails. Only the sandbox response can establish an OOM, never task text.
pub(super) fn execution_diagnostics(status: &ExecutionView, timeout_secs: i64) -> String {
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
fn append_task_measurements(
    head: &mut String,
    status: &ExecutionView,
    rust_cache: Option<compiler_cache::RustCache>,
) {
    append_pod_measurements(head, status);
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

fn append_pod_measurements(head: &mut String, status: &ExecutionView) {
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

fn rounded_seconds(secs: f64) -> i64 {
    if !secs.is_finite() || secs <= 0.0 {
        return 0;
    }
    (secs.round() as i64).clamp(0, 604_800)
}

fn elapsed_seconds(start: Instant) -> i64 {
    i64::try_from(start.elapsed().as_secs().max(1)).unwrap_or(i64::MAX)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn both_transports_report_the_same_exit_and_log_tail() {
        for (state, code, want) in [
            ("exited", Some(0), CheckResult::Passed),
            ("exited", Some(1), CheckResult::Failed),
            ("timed_out", None, CheckResult::Errored),
        ] {
            let host = Execution::Host {
                state: state.into(),
                exit_code: code,
                logs: "last line".into(),
            };
            let pod = Execution::Pod {
                status: Box::new(ExecutionView {
                    id: "exec".into(),
                    pod_id: None,
                    state: state.into(),
                    exit_code: code,
                    signal: None,
                    oom_killed: None,
                    attestation: None,
                    cost: None,
                }),
                logs: "last line".into(),
                preempted: false,
                epoch: None,
            };
            for execution in [host, pod] {
                assert_eq!(execution.result(), want);
                let summary = execution.summary(2, want == CheckResult::Passed, None, false, None);
                assert!(summary.starts_with(&format!("state={state} exit_code=")));
                assert!(summary.ends_with("\nlast line"));
            }
        }
    }
}
