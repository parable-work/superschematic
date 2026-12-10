use reqwest::header::{AUTHORIZATION, CONTENT_TYPE};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::error::Error;

/// HTTP client for the generic forge runner protocol (`/v2/runners/*`, `/v2/checks/*`).
#[derive(Debug, Clone)]
pub struct ForgeClient {
    http: reqwest::Client,
    base_url: String,
    token: Option<String>,
}

#[derive(Debug, Deserialize)]
struct Envelope<T> {
    data: Option<T>,
    error: Option<Value>,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct RegisterRunnerRequest {
    pub name: String,
    pub trust_class: String,
    pub labels: Vec<String>,
    pub platforms: Vec<String>,
    pub cores: u32,
    pub memory_gb: u32,
}

#[derive(Debug, Deserialize)]
struct RegisterRunnerResponse {
    id: String,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ClaimRequest {
    pub runner_id: String,
    pub labels: Vec<String>,
    pub free_cores: u32,
    pub free_memory_gb: u32,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ClaimCheckInfo {
    pub id: String,
    pub name: String,
    #[serde(default)]
    pub pipeline_run_id: String,
    #[serde(default)]
    pub change_id: Option<String>,
    #[serde(default)]
    pub sha: String,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ClaimUse {
    pub task: String,
    pub output: String,
    #[serde(default)]
    pub input_key: Option<String>,
    #[serde(default)]
    pub value: Option<String>,
    #[serde(default)]
    pub content_digest: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ClaimedCheck {
    pub check: ClaimCheckInfo,
    pub repository: String,
    pub git_clone_url: String,
    pub sha: String,
    #[serde(default)]
    pub tier: String,
    #[serde(default)]
    pub image_digest: Option<String>,
    #[serde(default)]
    pub platform: Option<String>,
    #[serde(default)]
    pub uses: Vec<ClaimUse>,
    #[serde(default = "default_one_u32")]
    pub cores: u32,
    #[serde(default = "default_one_u32")]
    pub memory_gb: u32,
    #[serde(default = "default_timeout_seconds")]
    pub timeout_seconds: u64,
    pub lease_token: String,
}

fn default_one_u32() -> u32 {
    1
}

fn default_timeout_seconds() -> u64 {
    1800
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct CheckHeartbeatRequest<'a> {
    lease_token: &'a str,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CheckEvidence {
    pub fetched_sha: String,
    pub snapshot: String,
    pub sandbox: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ForgePlanInputDigest {
    pub kind: String,
    pub digest: String,
    pub files: u64,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ForgePlanUse {
    pub task: String,
    pub output: String,
    pub key_by: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ForgePlanTask {
    pub name: String,
    pub runs_on: Vec<String>,
    pub labels: Vec<String>,
    pub cores: u32,
    pub memory_gb: u32,
    pub timeout_seconds: u64,
    pub tier: String,
    pub work_hash: String,
    pub base_work_hash: Option<String>,
    pub hermetic: bool,
    pub input_key: Option<String>,
    pub pre_key: Option<String>,
    pub input_digests: Vec<ForgePlanInputDigest>,
    pub image_digest: Option<String>,
    pub platform: Option<String>,
    pub uses: Vec<ForgePlanUse>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ForgePlan {
    pub version: u32,
    pub commit: String,
    pub base: Option<String>,
    pub key_version: String,
    pub tasks: Vec<ForgePlanTask>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ReportPlanRequest {
    pub lease_token: String,
    pub image_digest: Option<String>,
    pub platform: Option<String>,
    pub runner_seconds: u64,
    pub evidence: CheckEvidence,
    pub plan: ForgePlan,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ReportedOutput {
    pub name: String,
    pub kind: String,
    pub value: String,
    pub content_digest: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ReportCheckRequest {
    pub lease_token: String,
    pub result: String,
    pub summary: String,
    pub runner_seconds: u64,
    pub image_digest: Option<String>,
    pub platform: Option<String>,
    pub evidence: CheckEvidence,
    pub outputs: Vec<ReportedOutput>,
}

impl ForgeClient {
    /// Creates a new forge client pointed at `base_url` with an optional Bearer token.
    pub fn new(base_url: impl Into<String>, token: Option<String>) -> Self {
        Self {
            http: reqwest::Client::new(),
            base_url: base_url.into().trim_end_matches('/').to_string(),
            token,
        }
    }

    pub fn base_url(&self) -> &str {
        &self.base_url
    }

    fn apply_auth(&self, req: reqwest::RequestBuilder) -> reqwest::RequestBuilder {
        match &self.token {
            Some(tok) if !tok.is_empty() => req.header(AUTHORIZATION, format!("Bearer {tok}")),
            _ => req,
        }
    }

    async fn post_json<B: Serialize, R: DeserializeOwned>(
        &self,
        path: &str,
        body: &B,
    ) -> Result<Option<R>, Error> {
        let url = format!("{}{path}", self.base_url);
        let resp = self
            .apply_auth(
                self.http
                    .post(&url)
                    .header(CONTENT_TYPE, "application/json"),
            )
            .json(body)
            .send()
            .await?;
        decode_envelope(&url, resp).await
    }

    async fn post_empty(&self, path: &str) -> Result<(), Error> {
        let url = format!("{}{path}", self.base_url);
        let resp = self.apply_auth(self.http.post(&url)).send().await?;
        let _: Option<Value> = decode_envelope(&url, resp).await?;
        Ok(())
    }

    /// Registers this runner with the forge and returns its assigned UUID.
    pub async fn register(&self, req: &RegisterRunnerRequest) -> Result<String, Error> {
        let data: RegisterRunnerResponse = self
            .post_json("/v2/runners/register", req)
            .await?
            .ok_or_else(|| Error::Forge("register returned empty data".into()))?;
        Ok(data.id)
    }

    /// Renews the runner's liveness heartbeat.
    pub async fn heartbeat_runner(&self, runner_id: &str) -> Result<(), Error> {
        self.post_empty(&format!("/v2/runners/{runner_id}/heartbeat"))
            .await
    }

    /// Claims the next eligible check for this runner, or returns `None` if idle.
    pub async fn claim(&self, req: &ClaimRequest) -> Result<Option<ClaimedCheck>, Error> {
        self.post_json("/v2/runners/claim", req).await
    }

    /// Renews the lease on a currently executing check.
    pub async fn heartbeat_check(&self, check_id: &str, lease_token: &str) -> Result<(), Error> {
        let _: Option<Value> = self
            .post_json(
                &format!("/v2/checks/{check_id}/heartbeat"),
                &CheckHeartbeatRequest { lease_token },
            )
            .await?;
        Ok(())
    }

    /// Submits the decoded task plan for a `plan` check.
    pub async fn report_plan(
        &self,
        plan_check_id: &str,
        req: &ReportPlanRequest,
    ) -> Result<(), Error> {
        let _: Option<Value> = self
            .post_json(&format!("/v2/checks/{plan_check_id}/plan"), req)
            .await?;
        Ok(())
    }

    /// Reports the terminal result and outputs of a task check.
    pub async fn report_check(
        &self,
        check_id: &str,
        req: &ReportCheckRequest,
    ) -> Result<(), Error> {
        let _: Option<Value> = self
            .post_json(&format!("/v2/checks/{check_id}/report"), req)
            .await?;
        Ok(())
    }
}

async fn decode_envelope<T: DeserializeOwned>(
    url: &str,
    resp: reqwest::Response,
) -> Result<Option<T>, Error> {
    let status = resp.status();
    let body = resp.text().await?;
    if !status.is_success() {
        let message = serde_json::from_str::<Envelope<Value>>(&body)
            .ok()
            .and_then(|e| e.error)
            .map(format_error_value)
            .unwrap_or_else(|| body.trim().to_string());
        return Err(Error::Http {
            status: status.as_u16(),
            url: url.to_string(),
            message,
        });
    }
    if body.trim().is_empty() {
        return Ok(None);
    }
    let env: Envelope<T> = serde_json::from_str(&body)
        .map_err(|err| Error::Forge(format!("invalid JSON from {url}: {err}; body={body:?}")))?;
    if let Some(err_val) = env.error {
        return Err(Error::Forge(format_error_value(err_val)));
    }
    Ok(env.data)
}

fn format_error_value(v: Value) -> String {
    match v {
        Value::String(s) => s,
        other => other.to_string(),
    }
}
