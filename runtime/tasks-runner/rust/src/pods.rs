use std::collections::BTreeMap;
use std::time::{Duration, Instant};

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use reqwest::header::{AUTHORIZATION, CONTENT_TYPE};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::error::Error;

/// HTTP client for the generic `/api/v1/pods` compute backend.
#[derive(Debug, Clone)]
pub struct PodsClient {
    http: reqwest::Client,
    base_url: String,
    token: Option<String>,
    poll_interval: Duration,
}

#[derive(Debug, Deserialize)]
struct Envelope<T> {
    data: Option<T>,
    error: Option<Value>,
}

#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CapabilityProfile {
    #[serde(default, alias = "profile_id")]
    pub profile_id: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Capabilities {
    #[serde(default)]
    pub profiles: Vec<CapabilityProfile>,
}

#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TemplateSummary {
    pub id: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub digest: String,
    #[serde(default, alias = "image_ref")]
    pub image_ref: String,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CreateTemplateRequest {
    pub name: String,
    pub digest: String,
    pub image_ref: String,
    pub default_workdir: String,
}

#[derive(Debug, Deserialize)]
struct CreateTemplateResponse {
    id: String,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CreatePodRequest {
    pub template_id: String,
    pub trust_class: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub context: BTreeMap<String, String>,
    pub labels: BTreeMap<String, String>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct CreatePodResponse {
    #[serde(alias = "pod_id", alias = "id")]
    pod_id: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct PodReadiness {
    #[serde(default, alias = "commandsReady")]
    pub commands_ready: bool,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PodStatus {
    pub state: String,
    #[serde(default, alias = "runtime_epoch")]
    pub runtime_epoch: Option<u64>,
    #[serde(default)]
    pub readiness: PodReadiness,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CreateExecutionRequest {
    pub shell: String,
    pub cwd: String,
    pub timeout_seconds: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub expected_runtime_epoch: Option<u64>,
}

#[derive(Debug, Deserialize)]
struct CreateExecutionResponse {
    id: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ExecutionAttestation {
    #[serde(default)]
    pub jwt: Option<String>,
    #[serde(default, alias = "pqcJwt")]
    pub pqc_jwt: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ExecutionStatus {
    pub state: String,
    #[serde(default, alias = "exit_code")]
    pub exit_code: Option<i32>,
    #[serde(default)]
    pub attestation: Option<ExecutionAttestation>,
}

impl ExecutionStatus {
    /// Reports whether the execution has reached a terminal state.
    pub fn is_terminal(&self) -> bool {
        matches!(
            self.state.as_str(),
            "exited" | "cancelled" | "timed_out" | "lost" | "failed"
        )
    }
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct PutFileRequest<'a> {
    path: &'a str,
    content_base64: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    mode: Option<&'a str>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GetFileResponse {
    content_base64: String,
}

impl PodsClient {
    /// Creates a new pods client pointed at `base_url` with an optional Bearer token.
    pub fn new(base_url: impl Into<String>, token: Option<String>) -> Self {
        Self {
            http: reqwest::Client::new(),
            base_url: base_url.into().trim_end_matches('/').to_string(),
            token,
            poll_interval: Duration::from_millis(150),
        }
    }

    pub fn with_poll_interval(mut self, interval: Duration) -> Self {
        self.poll_interval = interval;
        self
    }

    pub fn poll_interval(&self) -> Duration {
        self.poll_interval
    }

    fn apply_auth(&self, req: reqwest::RequestBuilder) -> reqwest::RequestBuilder {
        match &self.token {
            Some(tok) if !tok.is_empty() => req.header(AUTHORIZATION, format!("Bearer {tok}")),
            _ => req,
        }
    }

    /// Reads backend capabilities (`GET /api/v1/capabilities`).
    pub async fn capabilities(&self) -> Result<Capabilities, Error> {
        let url = format!("{}/api/v1/capabilities", self.base_url);
        let resp = self.apply_auth(self.http.get(&url)).send().await?;
        let data: Option<Capabilities> = decode_envelope(&url, resp).await?;
        Ok(data.unwrap_or_default())
    }

    /// Lists existing pod templates (`GET /api/v1/templates`), supporting both
    /// `{ data: { items: [...] } }` and `{ data: [...] }` envelopes.
    pub async fn list_templates(&self) -> Result<Vec<TemplateSummary>, Error> {
        let url = format!("{}/api/v1/templates", self.base_url);
        let resp = self.apply_auth(self.http.get(&url)).send().await?;
        let data: Option<Value> = decode_envelope(&url, resp).await?;
        let Some(val) = data else {
            return Ok(Vec::new());
        };
        let items_val = if let Some(items) = val.get("items") {
            items.clone()
        } else {
            val
        };
        let list: Vec<TemplateSummary> = serde_json::from_value(items_val)?;
        Ok(list)
    }

    /// Registers a pod template (`POST /api/v1/templates`) and returns its ID.
    pub async fn create_template(&self, req: &CreateTemplateRequest) -> Result<String, Error> {
        let url = format!("{}/api/v1/templates", self.base_url);
        let idempotency_key = format!("template-{}-{}", req.name, req.digest);
        let resp = self
            .apply_auth(
                self.http
                    .post(&url)
                    .header(CONTENT_TYPE, "application/json")
                    .header("Idempotency-Key", idempotency_key),
            )
            .json(req)
            .send()
            .await?;
        let data: CreateTemplateResponse = decode_envelope(&url, resp)
            .await?
            .ok_or_else(|| Error::Pods("create_template returned empty data".into()))?;
        Ok(data.id)
    }

    /// Creates a pod template or reuses an existing template matching
    /// `(name, digest)` when the backend responds with `409 Conflict`.
    pub async fn ensure_template(&self, req: &CreateTemplateRequest) -> Result<String, Error> {
        match self.create_template(req).await {
            Ok(id) => Ok(id),
            Err(Error::Http { status: 409, .. }) => {
                let existing = self.list_templates().await?;
                if let Some(found) = existing
                    .iter()
                    .find(|t| t.name == req.name && t.digest == req.digest)
                {
                    return Ok(found.id.clone());
                }
                if let Some(found) = existing.iter().find(|t| t.name == req.name) {
                    return Ok(found.id.clone());
                }
                Err(Error::Pods(format!(
                    "template {:?} ({}) returned 409 Conflict but was not returned by list_templates",
                    req.name, req.digest
                )))
            }
            Err(err) => Err(err),
        }
    }

    /// Provisions a pod (`POST /api/v1/pods`) with an `Idempotency-Key` header.
    pub async fn create_pod(
        &self,
        idempotency_key: &str,
        req: &CreatePodRequest,
    ) -> Result<String, Error> {
        let url = format!("{}/api/v1/pods", self.base_url);
        let resp = self
            .apply_auth(
                self.http
                    .post(&url)
                    .header(CONTENT_TYPE, "application/json")
                    .header("Idempotency-Key", idempotency_key),
            )
            .json(req)
            .send()
            .await?;
        let data: CreatePodResponse = decode_envelope(&url, resp)
            .await?
            .ok_or_else(|| Error::Pods("create_pod returned empty data".into()))?;
        Ok(data.pod_id)
    }

    /// Fetches a pod's current status (`GET /api/v1/pods/{pod_id}`).
    pub async fn get_pod(&self, pod_id: &str) -> Result<PodStatus, Error> {
        let url = format!("{}/api/v1/pods/{pod_id}", self.base_url);
        let resp = self.apply_auth(self.http.get(&url)).send().await?;
        decode_envelope(&url, resp)
            .await?
            .ok_or_else(|| Error::Pods(format!("get_pod({pod_id}) returned empty data")))
    }

    /// Polls a pod until `state == "running"` and `readiness.commands_ready == true`.
    pub async fn wait_pod_ready(
        &self,
        pod_id: &str,
        timeout: Duration,
    ) -> Result<Option<u64>, Error> {
        let deadline = Instant::now() + timeout;
        loop {
            let status = self.get_pod(pod_id).await?;
            if status.state == "running" && status.readiness.commands_ready {
                return Ok(status.runtime_epoch);
            }
            if matches!(
                status.state.as_str(),
                "failed" | "terminated" | "errored" | "lost"
            ) {
                return Err(Error::Pods(format!(
                    "pod {pod_id} entered terminal state {} before becoming ready",
                    status.state
                )));
            }
            if Instant::now() >= deadline {
                return Err(Error::Pods(format!(
                    "timed out waiting for pod {pod_id} to become ready (last state: {})",
                    status.state
                )));
            }
            tokio::time::sleep(self.poll_interval).await;
        }
    }

    /// Starts a shell execution inside a running pod (`POST /api/v1/pods/{pod_id}/executions`).
    pub async fn start_execution(
        &self,
        pod_id: &str,
        req: &CreateExecutionRequest,
    ) -> Result<String, Error> {
        let url = format!("{}/api/v1/pods/{pod_id}/executions", self.base_url);
        let resp = self
            .apply_auth(
                self.http
                    .post(&url)
                    .header(CONTENT_TYPE, "application/json"),
            )
            .json(req)
            .send()
            .await?;
        let data: CreateExecutionResponse = decode_envelope(&url, resp)
            .await?
            .ok_or_else(|| Error::Pods("start_execution returned empty data".into()))?;
        Ok(data.id)
    }

    /// Fetches execution status (`GET /api/v1/pods/{pod_id}/executions/{exec_id}`).
    pub async fn get_execution(
        &self,
        pod_id: &str,
        exec_id: &str,
    ) -> Result<ExecutionStatus, Error> {
        let url = format!(
            "{}/api/v1/pods/{pod_id}/executions/{exec_id}",
            self.base_url
        );
        let resp = self.apply_auth(self.http.get(&url)).send().await?;
        decode_envelope(&url, resp)
            .await?
            .ok_or_else(|| Error::Pods(format!("get_execution({exec_id}) returned empty data")))
    }

    /// Reads SSE execution log events (`GET /api/v1/pods/{pod_id}/executions/{exec_id}/events?cursor=0`).
    pub async fn read_execution_events(
        &self,
        pod_id: &str,
        exec_id: &str,
    ) -> Result<String, Error> {
        let url = format!(
            "{}/api/v1/pods/{pod_id}/executions/{exec_id}/events?cursor=0",
            self.base_url
        );
        let resp = self.apply_auth(self.http.get(&url)).send().await?;
        let status = resp.status();
        let body = resp.text().await?;
        if !status.is_success() {
            return Err(Error::Http {
                status: status.as_u16(),
                url,
                message: body.trim().to_string(),
            });
        }
        Ok(parse_sse_output(&body))
    }

    /// Uploads file bytes into the pod workspace (`PUT /api/v1/pods/{pod_id}/files`).
    pub async fn put_file(
        &self,
        pod_id: &str,
        path: &str,
        bytes: &[u8],
        mode: Option<&str>,
    ) -> Result<(), Error> {
        let url = format!("{}/api/v1/pods/{pod_id}/files", self.base_url);
        let req = PutFileRequest {
            path,
            content_base64: BASE64.encode(bytes),
            mode,
        };
        let resp = self
            .apply_auth(self.http.put(&url).header(CONTENT_TYPE, "application/json"))
            .json(&req)
            .send()
            .await?;
        let _: Option<Value> = decode_envelope(&url, resp).await?;
        Ok(())
    }

    /// Downloads file bytes from the pod workspace (`GET /api/v1/pods/{pod_id}/files?path=...`).
    pub async fn get_file(&self, pod_id: &str, path: &str) -> Result<Vec<u8>, Error> {
        let encoded = encode_query_component(path);
        let url = format!(
            "{}/api/v1/pods/{pod_id}/files?path={encoded}",
            self.base_url
        );
        let resp = self.apply_auth(self.http.get(&url)).send().await?;
        let data: GetFileResponse = decode_envelope(&url, resp)
            .await?
            .ok_or_else(|| Error::Pods(format!("get_file({path:?}) returned empty data")))?;
        let decoded = BASE64.decode(data.content_base64.trim())?;
        Ok(decoded)
    }

    /// Terminates a pod (`DELETE /api/v1/pods/{pod_id}`).
    pub async fn delete_pod(&self, pod_id: &str) -> Result<(), Error> {
        let url = format!("{}/api/v1/pods/{pod_id}", self.base_url);
        let resp = self.apply_auth(self.http.delete(&url)).send().await?;
        let status = resp.status();
        if status.is_success() || status.as_u16() == 404 {
            return Ok(());
        }
        let body = resp.text().await?;
        Err(Error::Http {
            status: status.as_u16(),
            url,
            message: body.trim().to_string(),
        })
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
        .map_err(|err| Error::Pods(format!("invalid JSON from {url}: {err}; body={body:?}")))?;
    if let Some(err_val) = env.error {
        return Err(Error::Pods(format_error_value(err_val)));
    }
    Ok(env.data)
}

fn format_error_value(v: Value) -> String {
    match v {
        Value::String(s) => s,
        other => other.to_string(),
    }
}

fn encode_query_component(input: &str) -> String {
    const HEX: &[u8; 16] = b"0123456789ABCDEF";
    let mut out = String::with_capacity(input.len());
    for &b in input.as_bytes() {
        if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~') {
            out.push(b as char);
        } else {
            out.push('%');
            out.push(HEX[(b >> 4) as usize] as char);
            out.push(HEX[(b & 0x0f) as usize] as char);
        }
    }
    out
}

/// Extracts log text from an SSE stream (`data:` frames) or plain-text payload.
pub(crate) fn parse_sse_output(raw: &str) -> String {
    let mut out = String::new();
    let mut saw_sse_data = false;
    for line in raw.lines() {
        let Some(payload) = line.strip_prefix("data:") else {
            continue;
        };
        saw_sse_data = true;
        let trimmed = payload.trim();
        if trimmed.is_empty() {
            continue;
        }
        if let Ok(val) = serde_json::from_str::<Value>(trimmed) {
            if let Some(text) = extract_event_text(&val) {
                out.push_str(&text);
                if !text.ends_with('\n') {
                    out.push('\n');
                }
            }
        } else {
            out.push_str(trimmed);
            out.push('\n');
        }
    }
    if saw_sse_data {
        out
    } else {
        raw.to_string()
    }
}

fn extract_event_text(val: &Value) -> Option<String> {
    let obj = val.as_object()?;
    if let Some(payload) = obj.get("payload").and_then(Value::as_str) {
        if obj.get("encoding").and_then(Value::as_str) == Some("base64") {
            if let Ok(bytes) = BASE64.decode(payload.trim()) {
                return Some(String::from_utf8_lossy(&bytes).into_owned());
            }
        } else {
            return Some(payload.to_string());
        }
    }
    for key in ["chunk", "data", "text", "line", "message", "output"] {
        if let Some(s) = obj.get(key).and_then(Value::as_str) {
            return Some(s.to_string());
        }
    }
    if let Some(b64) = obj
        .get("chunkBase64")
        .or_else(|| obj.get("dataBase64"))
        .and_then(Value::as_str)
    {
        if let Ok(bytes) = BASE64.decode(b64.trim()) {
            return Some(String::from_utf8_lossy(&bytes).into_owned());
        }
    }
    None
}
