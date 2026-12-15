use superschematic_tasks_forge_api_sdk::namespaces::checks::ReadCheckLogQueryParams;
use superschematic_tasks_forge_api_sdk::{ClientConfig, SDKError, TasksForgeApiSdk};
pub use superschematic_tasks_forge_api_types::{
    AppendCheckLogInput, AppendCheckLogResult, AttestationEvidence, CheckClaim,
    CheckHeartbeatInput, CheckHeartbeatResult, CheckLogView, CheckOutputListView, CheckOutputView,
    CheckResult, CheckView, ClaimCheckInput, ClaimedCheck, ClaimedUsedOutput, EphemeralMountSpec,
    InputDigest, OutputKeyBy, OutputKind, PlannedTask, PlannedTaskUse, RegisterRunnerInput,
    ReportCheckInput, ReportCheckOutputInput, ReportPlanInput, ReportPlanResult, RunnerListView,
    RunnerStatus, RunnerView, ServiceResourcesSpec, ServiceSpec, SubmittedPlan,
};

use crate::error::{format_api_error, Error};

const DEFAULT_FORGE_TIMEOUT_MS: u64 = 60_000;

/// HTTP client for the schema-defined `tasks-forge-api` runner contract.
#[derive(Clone)]
pub struct ForgeClient {
    base_url: String,
    sdk: TasksForgeApiSdk,
}

impl ForgeClient {
    /// Creates a new forge client pointed at `base_url` with an optional Bearer token.
    pub fn new(base_url: impl Into<String>, token: Option<String>) -> Result<Self, Error> {
        let base_url = base_url.into().trim_end_matches('/').to_string();
        let token = token.filter(|t| !t.trim().is_empty());
        let config =
            ClientConfig::with_base_url(base_url.clone(), token, Some(DEFAULT_FORGE_TIMEOUT_MS));
        let sdk = TasksForgeApiSdk::new(config).map_err(|err| map_sdk_error("forge.init", err))?;
        Ok(Self { base_url, sdk })
    }

    pub fn base_url(&self) -> &str {
        &self.base_url
    }

    pub fn sdk(&self) -> &TasksForgeApiSdk {
        &self.sdk
    }

    /// Registers this runner with the forge and returns its assigned ID.
    pub async fn register(&self, req: RegisterRunnerInput) -> Result<String, Error> {
        let view = self
            .sdk
            .runners
            .register_runner(req, None)
            .await
            .map_err(|err| map_sdk_error("runners.register_runner", err))?;
        Ok(view.id)
    }

    /// Renews the runner's liveness heartbeat.
    pub async fn heartbeat_runner(&self, runner_id: &str) -> Result<(), Error> {
        let _ = self
            .sdk
            .runners
            .heartbeat_runner(runner_id.to_string(), None)
            .await
            .map_err(|err| map_sdk_error("runners.heartbeat_runner", err))?;
        Ok(())
    }

    /// Claims the next eligible check for this runner, or returns `None` if idle.
    pub async fn claim(&self, req: ClaimCheckInput) -> Result<Option<CheckClaim>, Error> {
        self.sdk
            .runners
            .claim_check(req, None)
            .await
            .map_err(|err| map_sdk_error("runners.claim_check", err))
    }

    /// Renews the lease on a currently executing check.
    pub async fn heartbeat_check(&self, check_id: &str, lease_token: &str) -> Result<(), Error> {
        let result = self
            .sdk
            .checks
            .heartbeat_check(
                check_id.to_string(),
                CheckHeartbeatInput {
                    lease_token: lease_token.to_string(),
                },
                None,
            )
            .await
            .map_err(|err| map_sdk_error("checks.heartbeat_check", err))?;
        if result.ok != Some(true) {
            return Err(Error::Forge("check lease renewal was not confirmed".into()));
        }
        Ok(())
    }

    /// Submits the decoded task plan for a `plan` check.
    pub async fn report_plan(
        &self,
        plan_check_id: &str,
        req: ReportPlanInput,
    ) -> Result<ReportPlanResult, Error> {
        self.sdk
            .checks
            .report_plan(plan_check_id.to_string(), req, None)
            .await
            .map_err(|err| map_sdk_error("checks.report_plan", err))
    }

    /// Reports the terminal result and outputs of a task check.
    pub async fn report_check(
        &self,
        check_id: &str,
        req: ReportCheckInput,
    ) -> Result<CheckView, Error> {
        self.sdk
            .checks
            .report_check(check_id.to_string(), req, None)
            .await
            .map_err(|err| map_sdk_error("checks.report_check", err))
    }

    /// Appends a live log chunk for a running check (`POST /api/checks/{id}/log`).
    ///
    /// Returns `Ok(None)` when the forge returns `404`, `405`, or `501` so
    /// older forges without the check-log endpoint degrade gracefully.
    pub async fn append_check_log(
        &self,
        check_id: &str,
        req: AppendCheckLogInput,
    ) -> Result<Option<AppendCheckLogResult>, Error> {
        match self
            .sdk
            .checks
            .append_check_log(check_id.to_string(), req, None)
            .await
        {
            Ok(res) => Ok(Some(res)),
            Err(SDKError::Api {
                status_code: 404 | 405 | 501,
                ..
            }) => Ok(None),
            Err(err) => Err(map_sdk_error("checks.append_check_log", err)),
        }
    }

    /// Reads stored check logs starting at an optional byte offset (`GET /api/checks/{id}/log`).
    pub async fn read_check_log(
        &self,
        check_id: &str,
        offset: Option<i64>,
        limit: Option<i64>,
    ) -> Result<CheckLogView, Error> {
        let query = ReadCheckLogQueryParams { offset, limit };
        self.sdk
            .checks
            .read_check_log(check_id.to_string(), Some(&query), None)
            .await
            .map_err(|err| map_sdk_error("checks.read_check_log", err))
    }
}

fn map_sdk_error(op: &str, err: SDKError) -> Error {
    match err {
        SDKError::Api {
            status_code,
            message,
            code,
            body,
            problem,
        } => Error::Http {
            status: status_code,
            url: op.to_string(),
            message: format_api_error(
                &message,
                code.as_deref(),
                &body,
                problem.details.as_ref(),
                problem.validation_errors.as_ref(),
            ),
        },
        other => Error::Forge(format!("{op}: {other}")),
    }
}
