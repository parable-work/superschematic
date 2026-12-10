use std::time::{Duration, Instant};

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::Value;
use superschematic_tasks_sandbox_api_sdk::namespaces::executions::StreamExecutionEventsQueryParams;
use superschematic_tasks_sandbox_api_sdk::namespaces::files::ReadFileQueryParams;
use superschematic_tasks_sandbox_api_sdk::runtime::RequestOptions;
use superschematic_tasks_sandbox_api_sdk::{ClientConfig, SDKError, TasksSandboxApiSdk};
pub use superschematic_tasks_sandbox_api_types::{
    CapabilitiesView, CreatePodInput, CreateTemplateInput, ExecutionStreamSummary, ExecutionView,
    FileContentView, PodAcceptedView, PodTerminationView, PodView, ProfileCapabilityView,
    StartExecutionInput, TemplateView, WriteFileInput,
};

use crate::error::{format_api_error, Error};

const DEFAULT_PODS_TIMEOUT_MS: u64 = 120_000;

/// HTTP client for the schema-defined `tasks-sandbox-api` (`/api/v1/pods`) backend.
#[derive(Clone)]
pub struct PodsClient {
    sdk: TasksSandboxApiSdk,
    poll_interval: Duration,
}

impl PodsClient {
    /// Creates a new pods client pointed at `base_url` with an optional Bearer token.
    pub fn new(base_url: impl Into<String>, token: Option<String>) -> Result<Self, Error> {
        let base_url = base_url.into().trim_end_matches('/').to_string();
        let token = token.filter(|t| !t.trim().is_empty());
        let config = ClientConfig::with_base_url(base_url, token, Some(DEFAULT_PODS_TIMEOUT_MS));
        let sdk = TasksSandboxApiSdk::new(config).map_err(|err| map_sdk_error("pods.init", err))?;
        Ok(Self {
            sdk,
            poll_interval: Duration::from_millis(150),
        })
    }

    pub fn with_poll_interval(mut self, interval: Duration) -> Self {
        self.poll_interval = interval;
        self
    }

    pub fn poll_interval(&self) -> Duration {
        self.poll_interval
    }

    pub fn sdk(&self) -> &TasksSandboxApiSdk {
        &self.sdk
    }

    /// Reads backend capabilities (`GET /api/v1/capabilities`).
    pub async fn capabilities(&self) -> Result<CapabilitiesView, Error> {
        self.sdk
            .discovery
            .get_capabilities(None)
            .await
            .map_err(|err| map_sdk_error("discovery.get_capabilities", err))
    }

    /// Lists existing pod templates (`GET /api/v1/templates`) across all pages.
    pub async fn list_templates(&self) -> Result<Vec<TemplateView>, Error> {
        let mut pager = self.sdk.templates.list_templates_all(None, None);
        let mut items = Vec::new();
        while let Some(item) = pager.next().await {
            let tpl = item.map_err(|err| map_sdk_error("templates.list_templates", err))?;
            items.push(tpl);
        }
        Ok(items)
    }

    /// Registers a pod template (`POST /api/v1/templates`) and returns its ID.
    pub async fn create_template(&self, req: CreateTemplateInput) -> Result<String, Error> {
        let idempotency_key = format!("template-{}-{}", req.name, req.digest);
        let opts = RequestOptions::with_header("Idempotency-Key", idempotency_key, None, None);
        let view = self
            .sdk
            .templates
            .create_template(req, Some(&opts))
            .await
            .map_err(|err| map_sdk_error("templates.create_template", err))?;
        Ok(view.id)
    }

    /// Creates a pod template or reuses an existing template matching
    /// `(name, digest)` when the backend responds with `409 Conflict`.
    pub async fn ensure_template(&self, req: CreateTemplateInput) -> Result<String, Error> {
        let name = req.name.clone();
        let digest = req.digest.clone();
        match self.create_template(req).await {
            Ok(id) => Ok(id),
            Err(Error::Http { status: 409, .. }) => {
                let existing = self.list_templates().await?;
                if let Some(found) = existing
                    .iter()
                    .find(|t| t.name == name && t.digest == digest)
                {
                    return Ok(found.id.clone());
                }
                if let Some(found) = existing.iter().find(|t| t.name == name) {
                    return Ok(found.id.clone());
                }
                Err(Error::Pods(format!(
                    "template {name:?} ({digest}) returned 409 Conflict but was not returned by list_templates"
                )))
            }
            Err(err) => Err(err),
        }
    }

    /// Provisions a pod (`POST /api/v1/pods`) with an `Idempotency-Key` header.
    pub async fn create_pod(
        &self,
        idempotency_key: &str,
        req: CreatePodInput,
    ) -> Result<String, Error> {
        let opts = RequestOptions::with_header("Idempotency-Key", idempotency_key, None, None);
        let view = self
            .sdk
            .pods
            .create_pod(req, Some(&opts))
            .await
            .map_err(|err| map_sdk_error("pods.create_pod", err))?;
        Ok(view.pod_id)
    }

    /// Fetches a pod's current status (`GET /api/v1/pods/{pod_id}`).
    pub async fn get_pod(&self, pod_id: &str) -> Result<PodView, Error> {
        self.sdk
            .pods
            .get_pod(pod_id.to_string(), None)
            .await
            .map_err(|err| map_sdk_error("pods.get_pod", err))
    }

    /// Polls a pod until `state == "running"` and `readiness.commands_ready == true`.
    pub async fn wait_pod_ready(
        &self,
        pod_id: &str,
        timeout: Duration,
    ) -> Result<Option<i64>, Error> {
        let deadline = Instant::now() + timeout;
        loop {
            let status = self.get_pod(pod_id).await?;
            if status.state == "running" && pod_commands_ready(&status) {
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
        req: StartExecutionInput,
    ) -> Result<String, Error> {
        let view = self
            .sdk
            .executions
            .start_execution(pod_id.to_string(), req, None)
            .await
            .map_err(|err| map_sdk_error("executions.start_execution", err))?;
        Ok(view.id)
    }

    /// Fetches execution status (`GET /api/v1/pods/{pod_id}/executions/{exec_id}`).
    pub async fn get_execution(&self, pod_id: &str, exec_id: &str) -> Result<ExecutionView, Error> {
        self.sdk
            .executions
            .get_execution(pod_id.to_string(), exec_id.to_string(), None)
            .await
            .map_err(|err| map_sdk_error("executions.get_execution", err))
    }

    /// Reads SSE execution log events (`GET /api/v1/pods/{pod_id}/executions/{exec_id}/events?cursor=0`).
    pub async fn read_execution_events(
        &self,
        pod_id: &str,
        exec_id: &str,
    ) -> Result<String, Error> {
        let query = StreamExecutionEventsQueryParams {
            cursor: Some(0),
            follow: None,
        };
        let stream = self
            .sdk
            .executions
            .stream_execution_events(pod_id.to_string(), exec_id.to_string(), Some(&query), None)
            .await
            .map_err(|err| map_sdk_error("executions.stream_execution_events", err))?;
        let body = stream
            .response
            .text()
            .await
            .map_err(|err| Error::Pods(format!("reading execution events stream: {err}")))?;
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
        let input = WriteFileInput {
            path: path.to_string(),
            content_base64: BASE64.encode(bytes),
            mode: mode.map(str::to_string),
            expected_sha256: None,
        };
        let _ = self
            .sdk
            .files
            .write_file(pod_id.to_string(), input, None)
            .await
            .map_err(|err| map_sdk_error("files.write_file", err))?;
        Ok(())
    }

    /// Downloads file bytes from the pod workspace (`GET /api/v1/pods/{pod_id}/files?path=...`).
    pub async fn get_file(&self, pod_id: &str, path: &str) -> Result<Vec<u8>, Error> {
        let query = ReadFileQueryParams {
            path: path.to_string(),
        };
        let view = self
            .sdk
            .files
            .read_file(pod_id.to_string(), Some(&query), None)
            .await
            .map_err(|err| map_sdk_error("files.read_file", err))?;
        let content_base64 = view
            .content_base64
            .ok_or_else(|| Error::Pods(format!("get_file({path:?}) returned no contentBase64")))?;
        let decoded = BASE64.decode(content_base64.trim())?;
        Ok(decoded)
    }

    /// Terminates a pod (`DELETE /api/v1/pods/{pod_id}`).
    pub async fn delete_pod(&self, pod_id: &str) -> Result<(), Error> {
        match self.sdk.pods.delete_pod(pod_id.to_string(), None).await {
            Ok(_) => Ok(()),
            Err(SDKError::Api {
                status_code: 404, ..
            }) => Ok(()),
            Err(err) => Err(map_sdk_error("pods.delete_pod", err)),
        }
    }
}

/// Reports whether an execution view has reached a terminal state.
pub fn execution_is_terminal(exec: &ExecutionView) -> bool {
    matches!(
        exec.state.as_str(),
        "exited" | "cancelled" | "timed_out" | "lost" | "failed"
    )
}

/// Reports whether a pod's readiness JSON signals `commands_ready: true`.
pub fn pod_commands_ready(pod: &PodView) -> bool {
    let Some(obj) = pod.readiness.as_ref().and_then(Value::as_object) else {
        return false;
    };
    obj.get("commands_ready")
        .or_else(|| obj.get("commandsReady"))
        .and_then(Value::as_bool)
        .unwrap_or(false)
}

/// Reports whether an execution view carries a signed JWT or PQC JWT attestation.
pub fn execution_has_attestation(exec: &ExecutionView) -> bool {
    let Some(obj) = exec.attestation.as_ref().and_then(Value::as_object) else {
        return false;
    };
    let has_str = |key: &str| {
        obj.get(key)
            .and_then(Value::as_str)
            .is_some_and(|s| !s.is_empty())
    };
    has_str("jwt") || has_str("pqc_jwt") || has_str("pqcJwt")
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
        other => Error::Pods(format!("{op}: {other}")),
    }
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
