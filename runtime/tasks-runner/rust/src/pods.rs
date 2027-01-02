use std::future::Future;
use std::path::Path;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::Value;
use sha2::{Digest, Sha256};
use superschematic_tasks_sandbox_api_sdk::client::MAX_RATE_LIMIT_WAIT;
use superschematic_tasks_sandbox_api_sdk::namespaces::executions::StreamExecutionEventsQueryParams;
use superschematic_tasks_sandbox_api_sdk::namespaces::files::ReadFileQueryParams;
use superschematic_tasks_sandbox_api_sdk::runtime::RequestOptions;
use superschematic_tasks_sandbox_api_sdk::{ClientConfig, SDKError, TasksSandboxApiSdk};
pub use superschematic_tasks_sandbox_api_types::{
    CacheMountSpec, CapabilitiesView, CompleteTransferInput, CreatePodInput, CreateTemplateInput,
    CreateTransferInput, CredentialBindingSpec, CredentialDeliveryMode, CredentialSourceKind,
    EphemeralMountSpec, ExecutionStreamSummary, ExecutionView, FileContentView, PodAcceptedView,
    PodResourcesInput, PodTerminationView, PodView, ProfileCapabilityView, ServiceContainerSpec,
    ServiceResourcesSpec, StartExecutionInput, TemplateView, TransferContentSummary,
    TransferDirection, TransferView, WriteFileInput,
};
use tokio::io::AsyncWriteExt;

use crate::error::{format_api_error, format_reqwest_error, Error};
use crate::store::{hex_encode, sha256_file};

mod bundles;

const DEFAULT_PODS_TIMEOUT_MS: u64 = 120_000;
const STREAM_TRANSFER_CONNECT_TIMEOUT: Duration = Duration::from_secs(30);
const STREAM_TRANSFER_TCP_KEEPALIVE: Duration = Duration::from_secs(60);
const STREAM_TRANSFER_READ_TIMEOUT: Duration = Duration::from_secs(120);
const STREAM_TRANSFER_TIMEOUT: Duration = Duration::from_secs(1800);
// Allow a brief service restart without synchronizing all the runners on recovery.
// Keep the shorter retry budget for large, potentially long-running streams.
const CONTROL_RETRY_MS: [u64; 5] = [500, 1_500, 3_000, 5_000, 6_000];
const STREAM_RETRY_MS: [u64; 3] = [500, 1_500, 3_000];

fn jitter(delay: Duration) -> Duration {
    use std::hash::{BuildHasher, RandomState};
    // Spread each retry over an additional 0–20% of the delay.
    let extra = RandomState::new().hash_one(()) % 201;
    delay.saturating_add((delay / 1000) * extra as u32)
}

// Log only retries and stalls, even when OTLP is disabled. Never log URLs,
// request bodies, credentials or task identifiers as part of these dimensions.
struct RpcTiming {
    operation: &'static str,
    started: Instant,
    retries: usize,
    backoff: Duration,
    cooldown: Duration,
}

impl RpcTiming {
    fn new(operation: &'static str) -> Self {
        Self {
            operation,
            started: Instant::now(),
            retries: 0,
            backoff: Duration::ZERO,
            cooldown: Duration::ZERO,
        }
    }

    async fn wait(&mut self, delay: Duration) {
        let start = Instant::now();
        tokio::time::sleep(delay).await;
        self.backoff += start.elapsed();
        self.retries += 1;
    }

    fn finish<T, E>(&self, result: Result<T, E>) -> Result<T, E> {
        self.record(result.is_ok());
        result
    }

    fn finish_send(
        &self,
        result: reqwest::Result<reqwest::Response>,
    ) -> reqwest::Result<reqwest::Response> {
        self.record(result.as_ref().is_ok_and(|res| res.status().is_success()));
        result
    }

    fn record(&self, ok: bool) {
        let elapsed = self.started.elapsed();
        if self.retries > 0
            || elapsed >= Duration::from_secs(5)
            || self.cooldown >= Duration::from_millis(100)
        {
            eprintln!(
                "pods_rpc op={} ok={} retries={} backoff_ms={} cooldown_ms={} elapsed_ms={}",
                self.operation,
                ok,
                self.retries,
                self.backoff.as_millis(),
                self.cooldown.as_millis(),
                elapsed.as_millis()
            );
        }
    }
}

/// HTTP client for the schema-defined `tasks-sandbox-api` (`/api/v1/pods`) backend.
#[derive(Clone)]
pub struct PodsClient {
    base_url: String,
    token: Option<String>,
    sdk: TasksSandboxApiSdk,
    pod_create: TasksSandboxApiSdk,
    execution_start: TasksSandboxApiSdk,
    file_read: Arc<FileEndpoint>,
    file_write: Arc<FileEndpoint>,
    transfer_create: Arc<FileEndpoint>,
    transfer_complete: Arc<FileEndpoint>,
    bundle_sources: Arc<bundles::BundleSources>,
    /// Streaming upload client: no `read_timeout` because HTTP/1.1 streaming
    /// `PUT` requests send zero response bytes until the full body finishes.
    http_upload: reqwest::Client,
    /// Streaming download client: includes an idle `read_timeout` to detect
    /// stalled download streams promptly.
    http_download: reqwest::Client,
    poll_interval: Duration,
    retry_delays: Vec<Duration>,
    stream_retry_delays: Vec<Duration>,
}

// One endpoint per rate-limit bucket. Healthy requests run concurrently.
// After a 429, one caller probes the endpoint while its peers wait. Keep
// the pause on the shared client even if the caller is cancelled.
struct FileEndpoint {
    operation: &'static str,
    sdk: TasksSandboxApiSdk,
    resume: Arc<Mutex<Option<tokio::time::Instant>>>,
    probe: tokio::sync::Mutex<()>,
}

impl FileEndpoint {
    fn new(sdk: &TasksSandboxApiSdk, operation: &'static str) -> Arc<Self> {
        let resume = Arc::new(Mutex::new(None));
        let deadline = Arc::clone(&resume);
        // Own retries here. Otherwise each attempt can send four requests
        // and other checks cannot see the rate limit until the last one.
        let sdk = sdk
            .with_max_rate_limit_retries(0)
            .with_response_observer(Arc::new(move |status, headers| {
                let wait = match status {
                    429 => Some(retry_after(headers).unwrap_or(Duration::from_secs(1))),
                    503 => retry_after(headers),
                    _ => None,
                };
                if let Some(wait) = wait {
                    let until = tokio::time::Instant::now() + wait;
                    let mut current = deadline.lock().unwrap();
                    *current = (*current).max(Some(until));
                }
            }));
        Arc::new(Self {
            operation,
            sdk,
            resume,
            probe: tokio::sync::Mutex::new(()),
        })
    }

    async fn after_cooldown(&self) -> Option<tokio::sync::MutexGuard<'_, ()>> {
        self.resume.lock().unwrap().as_ref()?;
        let probe = self.probe.lock().await;
        loop {
            let until = (*self.resume.lock().unwrap())?;
            if until <= tokio::time::Instant::now() {
                return Some(probe);
            }
            tokio::time::sleep_until(until).await;
        }
    }

    async fn send<T, F, Fut>(&self, transient_delays: &[Duration], mut op: F) -> Result<T, SDKError>
    where
        F: FnMut() -> Fut,
        Fut: Future<Output = Result<T, SDKError>>,
    {
        const MAX_RETRIES: usize = 6;
        let mut transient = transient_delays.iter();
        let mut timing = RpcTiming::new(self.operation);
        loop {
            let queued = Instant::now();
            let probe = self.after_cooldown().await;
            timing.cooldown += queued.elapsed();
            let result = op().await;
            if probe.is_some() && result.is_ok() {
                let mut resume = self.resume.lock().unwrap();
                // A later 429 from an in-flight call can extend the pause.
                if resume.is_some_and(|t| t <= tokio::time::Instant::now()) {
                    *resume = None;
                }
            }
            drop(probe);
            let err = match result {
                Err(err) if timing.retries < MAX_RETRIES => err,
                result => return timing.finish(result),
            };
            if err.status_code() == Some(429) {
                timing.retries += 1;
                continue;
            }
            let Some(delay) = transient.next().filter(|_| is_transient_sdk_error(&err)) else {
                return timing.finish(Err(err));
            };
            timing.wait(jitter(*delay)).await;
        }
    }
}

// Match the SDK's wait limit for both forms of Retry-After.
fn retry_after(headers: &reqwest::header::HeaderMap) -> Option<Duration> {
    let value = headers
        .get(reqwest::header::RETRY_AFTER)?
        .to_str()
        .ok()?
        .trim();
    let wait = match value.parse::<u64>() {
        Ok(seconds) => Duration::from_secs(seconds),
        Err(_) => httpdate::parse_http_date(value)
            .ok()?
            .duration_since(std::time::SystemTime::now())
            .ok()?,
    };
    (!wait.is_zero()).then_some(wait.min(MAX_RATE_LIMIT_WAIT))
}

// Only retry failed connections before sending the request. A server may
// have created a pod, written a file or started a command even when the
// client sees a dropped reply, a body timeout or a server error.
fn transient_connect_failure(err: &reqwest::Error) -> bool {
    use std::error::Error as _;
    use std::io::ErrorKind;

    if !err.is_connect() {
        return false;
    }
    if err.is_timeout() {
        return true;
    }
    let mut cause = err.source();
    while let Some(error) = cause {
        if let Some(io) = error.downcast_ref::<std::io::Error>() {
            return matches!(
                io.kind(),
                ErrorKind::ConnectionRefused
                    | ErrorKind::ConnectionAborted
                    | ErrorKind::ConnectionReset
                    | ErrorKind::HostUnreachable
                    | ErrorKind::NetworkUnreachable
                    | ErrorKind::TimedOut
            );
        }
        cause = error.source();
    }
    false
}

#[derive(Clone, Copy)]
enum Submission {
    CreatePod,
    StartExecution,
    WriteFile,
}

impl Submission {
    fn sdk(self, config: &ClientConfig) -> Result<TasksSandboxApiSdk, Error> {
        // With redirects a failed connection could follow a successful send.
        TasksSandboxApiSdk::new_without_redirects(ClientConfig {
            transport: Some(Arc::new(move |client, request| {
                Box::pin(self.send(client, request))
            })),
            ..config.clone()
        })
        .map_err(|err| map_sdk_error("pods.init", err))
    }

    // Retry inside one SDK send. The SDK or FileEndpoint still owns 429 and
    // Retry-After. Cloning the built request preserves body, key and trace.
    async fn send(
        self,
        client: reqwest::Client,
        mut request: reqwest::Request,
    ) -> reqwest::Result<reqwest::Response> {
        let mut timing = RpcTiming::new(match self {
            Self::CreatePod => {
                let key = request
                    .headers()
                    .get("Idempotency-Key")
                    .and_then(|k| k.to_str().ok());
                if key.is_none_or(|key| key.trim().is_empty()) {
                    return client.execute(request).await;
                }
                "create_pod_send"
            }
            Self::StartExecution => "start_execution_send",
            Self::WriteFile => "write_file_send",
        });
        let timeout = request
            .timeout()
            .copied()
            .unwrap_or(Duration::from_millis(DEFAULT_PODS_TIMEOUT_MS));
        let started = tokio::time::Instant::now();
        for delay in CONTROL_RETRY_MS.map(Duration::from_millis) {
            let Some(mut retry) = request.try_clone() else {
                break;
            };
            let err = match client.execute(request).await {
                Err(err) if transient_connect_failure(&err) => err,
                result => return timing.finish_send(result),
            };
            let delay = jitter(delay);
            if timeout.saturating_sub(started.elapsed()) <= delay {
                return timing.finish_send(Err(err));
            }
            timing.wait(delay).await;
            let remaining = timeout.saturating_sub(started.elapsed());
            if remaining.is_zero() {
                return timing.finish_send(Err(err));
            }
            *retry.timeout_mut() = Some(remaining);
            request = retry;
        }
        timing.finish_send(client.execute(request).await)
    }
}

fn build_upload_http_client() -> Result<reqwest::Client, Error> {
    reqwest::Client::builder()
        .connect_timeout(STREAM_TRANSFER_CONNECT_TIMEOUT)
        .tcp_keepalive(Some(STREAM_TRANSFER_TCP_KEEPALIVE))
        .timeout(STREAM_TRANSFER_TIMEOUT)
        .build()
        .map_err(|err| Error::Pods(format!("building streaming upload HTTP client: {err}")))
}

fn build_download_http_client(read_timeout: Duration) -> Result<reqwest::Client, Error> {
    reqwest::Client::builder()
        .connect_timeout(STREAM_TRANSFER_CONNECT_TIMEOUT)
        .tcp_keepalive(Some(STREAM_TRANSFER_TCP_KEEPALIVE))
        .read_timeout(read_timeout)
        .timeout(STREAM_TRANSFER_TIMEOUT)
        .build()
        .map_err(|err| Error::Pods(format!("building streaming download HTTP client: {err}")))
}

impl PodsClient {
    /// Creates a new pods client pointed at `base_url` with an optional Bearer token.
    pub fn new(base_url: impl Into<String>, token: Option<String>) -> Result<Self, Error> {
        let base_url = base_url.into().trim_end_matches('/').to_string();
        let token = token.filter(|t| !t.trim().is_empty());
        let config = ClientConfig::with_base_url(
            base_url.clone(),
            token.clone(),
            Some(DEFAULT_PODS_TIMEOUT_MS),
        );
        let pod_create = Submission::CreatePod.sdk(&config)?;
        let execution_start = Submission::StartExecution.sdk(&config)?;
        let file_write = Submission::WriteFile.sdk(&config)?;
        let sdk = TasksSandboxApiSdk::new(config).map_err(|err| map_sdk_error("pods.init", err))?;
        let http_upload = build_upload_http_client()?;
        let http_download = build_download_http_client(STREAM_TRANSFER_READ_TIMEOUT)?;
        Ok(Self {
            base_url,
            token,
            pod_create,
            execution_start,
            file_read: FileEndpoint::new(&sdk, "read_file"),
            file_write: FileEndpoint::new(&file_write, "write_file"),
            transfer_create: FileEndpoint::new(&sdk, "create_transfer"),
            transfer_complete: FileEndpoint::new(&sdk, "complete_transfer"),
            bundle_sources: Arc::default(),
            sdk,
            http_upload,
            http_download,
            poll_interval: Duration::from_millis(150),
            retry_delays: CONTROL_RETRY_MS.map(Duration::from_millis).into(),
            stream_retry_delays: STREAM_RETRY_MS.map(Duration::from_millis).into(),
        })
    }

    pub fn with_poll_interval(mut self, interval: Duration) -> Self {
        self.poll_interval = interval;
        self
    }

    /// Overrides transient retry backoff delays for polling/cleanup/transfer calls (useful in tests).
    pub fn with_retry_delays(mut self, delays: Vec<Duration>) -> Self {
        self.stream_retry_delays = delays.clone();
        self.retry_delays = delays;
        self
    }

    /// Overrides the idle read timeout on streaming download requests without
    /// arming a read timeout on streaming uploads (useful in tests).
    pub fn with_download_read_timeout(mut self, read_timeout: Duration) -> Result<Self, Error> {
        self.http_download = build_download_http_client(read_timeout)?;
        Ok(self)
    }

    async fn retry_transient<T, F, Fut>(
        &self,
        operation: &'static str,
        mut op: F,
    ) -> Result<T, SDKError>
    where
        F: FnMut() -> Fut,
        Fut: Future<Output = Result<T, SDKError>>,
    {
        let mut timing = RpcTiming::new(operation);
        for delay in &self.retry_delays {
            match op().await {
                Err(err) if is_transient_sdk_error(&err) => timing.wait(jitter(*delay)).await,
                result => return timing.finish(result),
            }
        }
        timing.finish(op().await)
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
        self.create_pod_with_trace(idempotency_key, req, None).await
    }

    /// Provisions a pod (`POST /api/v1/pods`) with an `Idempotency-Key` header
    /// and an optional W3C `traceparent` header for distributed tracing.
    pub async fn create_pod_with_trace(
        &self,
        idempotency_key: &str,
        req: CreatePodInput,
        traceparent: Option<&str>,
    ) -> Result<String, Error> {
        let opts = match traceparent.filter(|t| !t.trim().is_empty()) {
            Some(tp) => {
                let idem = idempotency_key.to_string();
                let tp = tp.to_string();
                RequestOptions {
                    request_hook: Some(Arc::new(move |builder| {
                        builder
                            .header("Idempotency-Key", &idem)
                            .header("traceparent", &tp)
                    })),
                    ..Default::default()
                }
            }
            None => RequestOptions::with_header("Idempotency-Key", idempotency_key, None, None),
        };
        let view = self
            .pod_create
            .pods
            .create_pod(req, Some(&opts))
            .await
            .map_err(|err| map_sdk_error("pods.create_pod", err))?;
        Ok(view.pod_id)
    }

    /// Fetches a pod's current status (`GET /api/v1/pods/{pod_id}`), retrying
    /// transient 5xx and transport failures with exponential backoff.
    pub async fn get_pod(&self, pod_id: &str) -> Result<PodView, Error> {
        let pod_id = pod_id.to_string();
        self.retry_transient("get_pod", || {
            let pod_id = pod_id.clone();
            async move { self.sdk.pods.get_pod(pod_id, None).await }
        })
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
        self.start_execution_with_trace(pod_id, req, None).await
    }

    /// Starts a shell execution inside a running pod (`POST /api/v1/pods/{pod_id}/executions`),
    /// attaching an optional W3C `traceparent` header for distributed tracing.
    pub async fn start_execution_with_trace(
        &self,
        pod_id: &str,
        req: StartExecutionInput,
        traceparent: Option<&str>,
    ) -> Result<String, Error> {
        let opts = traceparent
            .filter(|t| !t.trim().is_empty())
            .map(|tp| RequestOptions::with_header("traceparent", tp, None, None));
        let view = self
            .execution_start
            .executions
            .start_execution(pod_id.to_string(), req, opts.as_ref())
            .await
            .map_err(|err| map_sdk_error("executions.start_execution", err))?;
        Ok(view.id)
    }

    /// Fetches execution status (`GET /api/v1/pods/{pod_id}/executions/{exec_id}`),
    /// retrying transient 5xx and transport failures with exponential backoff.
    pub async fn get_execution(&self, pod_id: &str, exec_id: &str) -> Result<ExecutionView, Error> {
        let pod_id = pod_id.to_string();
        let exec_id = exec_id.to_string();
        self.retry_transient("get_execution", || {
            let pod_id = pod_id.clone();
            let exec_id = exec_id.clone();
            async move {
                self.sdk
                    .executions
                    .get_execution(pod_id, exec_id, None)
                    .await
            }
        })
        .await
        .map_err(|err| map_sdk_error("executions.get_execution", err))
    }

    /// Reads SSE execution log events from `cursor` (`GET /api/v1/pods/{pod_id}/executions/{exec_id}/events?cursor=<cursor>`),
    /// returning `(new_log_text, next_cursor)` where `next_cursor` advances to the
    /// highest SSE `id:` or `X-Last-Event-Seq` header observed.
    pub async fn read_execution_events_since(
        &self,
        pod_id: &str,
        exec_id: &str,
        cursor: i64,
    ) -> Result<(String, i64), Error> {
        let query = StreamExecutionEventsQueryParams {
            cursor: Some(cursor),
            follow: None,
        };
        // Only retry this read. Until the entire response arrives the
        // cursor still points at the previous complete poll.
        let (body, header_cursor) = self
            .retry_transient("execution_events", || async {
                let stream = self
                    .sdk
                    .executions
                    .stream_execution_events(
                        pod_id.to_string(),
                        exec_id.to_string(),
                        Some(&query),
                        None,
                    )
                    .await?;
                let header_cursor = stream
                    .response
                    .headers()
                    .get("x-last-event-seq")
                    .and_then(|v| v.to_str().ok())
                    .and_then(|s| s.trim().parse::<i64>().ok());
                Ok((stream.response.text().await?, header_cursor))
            })
            .await
            .map_err(|err| map_sdk_error("executions.stream_execution_events", err))?;
        let (text, parsed_cursor) = parse_sse_output_with_cursor(&body, cursor);
        let next_cursor = header_cursor.map_or(parsed_cursor, |h| parsed_cursor.max(h));
        Ok((text, next_cursor))
    }

    /// Reads SSE execution log events (`GET /api/v1/pods/{pod_id}/executions/{exec_id}/events?cursor=0`).
    pub async fn read_execution_events(
        &self,
        pod_id: &str,
        exec_id: &str,
    ) -> Result<String, Error> {
        let (text, _) = self.read_execution_events_since(pod_id, exec_id, 0).await?;
        Ok(text)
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
        // A 429 rejects the request before the handler runs. There is
        // no idempotency key for this write, so never repeat it after an
        // ambiguous network failure or 5xx.
        self.file_write
            .send(&[], || {
                self.file_write
                    .sdk
                    .files
                    .write_file(pod_id.to_string(), input.clone(), None)
            })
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
            .file_read
            .send(&self.retry_delays, || {
                self.file_read
                    .sdk
                    .files
                    .read_file(pod_id.to_string(), Some(&query), None)
            })
            .await
            .map_err(|err| map_sdk_error("files.read_file", err))?;
        let content_base64 = view
            .content_base64
            .ok_or_else(|| Error::Pods(format!("get_file({path:?}) returned no contentBase64")))?;
        let decoded = BASE64.decode(content_base64.trim())?;
        Ok(decoded)
    }

    /// Initiates a streaming file transfer (`POST /api/v1/pods/{pod_id}/transfers`),
    /// retrying transient 5xx/408/429 and transport failures using the same
    /// idempotency key.
    pub async fn create_transfer(
        &self,
        pod_id: &str,
        idempotency_key: &str,
        req: CreateTransferInput,
    ) -> Result<TransferView, Error> {
        let opts = RequestOptions::with_header("Idempotency-Key", idempotency_key, None, None);
        let delays = if idempotency_key.trim().is_empty() {
            &[][..]
        } else {
            &self.retry_delays
        };
        self.transfer_create
            .send(delays, || {
                self.transfer_create.sdk.transfers.create_transfer(
                    pod_id.to_string(),
                    req.clone(),
                    Some(&opts),
                )
            })
            .await
            .map_err(|err| map_sdk_error("transfers.create_transfer", err))
    }

    /// Commits a streaming file transfer (`POST /api/v1/pods/{pod_id}/transfers/{transfer_id}/complete`),
    /// retrying transient 5xx/408/429 and transport failures using the same
    /// idempotency key.
    pub async fn complete_transfer(
        &self,
        pod_id: &str,
        transfer_id: &str,
        actual_sha256: &str,
    ) -> Result<TransferView, Error> {
        self.complete_with_source(pod_id, transfer_id, actual_sha256, None)
            .await
    }

    async fn complete_with_source(
        &self,
        pod_id: &str,
        transfer_id: &str,
        actual_sha256: &str,
        source: Option<&str>,
    ) -> Result<TransferView, Error> {
        let opts = if let Some(source) = source {
            let source = source.to_owned();
            let key = format!("reuse-{transfer_id}");
            RequestOptions {
                request_hook: Some(Arc::new(move |request| {
                    request
                        .header("Idempotency-Key", &key)
                        .header("X-Reuse-Transfer", &source)
                })),
                ..Default::default()
            }
        } else {
            RequestOptions::with_header(
                "Idempotency-Key",
                format!("complete-{transfer_id}"),
                None,
                None,
            )
        };
        self.transfer_complete
            .send(&self.retry_delays, || {
                self.transfer_complete.sdk.transfers.complete_transfer(
                    pod_id.to_string(),
                    transfer_id.to_string(),
                    CompleteTransferInput {
                        actual_sha256: actual_sha256.to_string(),
                    },
                    Some(&opts),
                )
            })
            .await
            .map_err(|err| map_sdk_error("transfers.complete_transfer", err))
    }

    /// Uploads a local file into the pod workspace. Files up to `inline_limit_bytes`
    /// use inline `/files`; larger files stream via `/transfers` with idempotent
    /// transient retries and automatic fallback to `/files` on servers that
    /// return 404/405/501 for `/transfers`.
    pub async fn upload_file_from_path(
        &self,
        pod_id: &str,
        workspace_path: &str,
        local_path: &Path,
        mode: Option<&str>,
        inline_limit_bytes: u64,
    ) -> Result<String, Error> {
        self.upload_file_from_path_with_digest(
            pod_id,
            workspace_path,
            local_path,
            mode,
            inline_limit_bytes,
            None,
        )
        .await
    }

    /// Uploads a local file into the pod workspace, optionally reusing a
    /// precomputed `(sha256_hex, size_bytes)` to avoid re-hashing large cached
    /// files on disk. When `create_transfer` returns an already-`completed` or
    /// already-`uploaded` transfer view (for example via idempotent or
    /// content-addressed server deduplication), skips redundant byte upload.
    /// Fresh transfers in `staged` or `pending` state always upload content
    /// before completing.
    pub async fn upload_file_from_path_with_digest(
        &self,
        pod_id: &str,
        workspace_path: &str,
        local_path: &Path,
        mode: Option<&str>,
        inline_limit_bytes: u64,
        precomputed: Option<(&str, u64)>,
    ) -> Result<String, Error> {
        let (sha256, size_bytes) = match precomputed {
            Some((digest, size)) => (digest.to_string(), size),
            None => sha256_file(local_path).await?,
        };
        if let Some(transfer) = self
            .start_upload(
                pod_id,
                workspace_path,
                local_path,
                mode,
                inline_limit_bytes,
                (&sha256, size_bytes),
            )
            .await?
        {
            self.send_upload(pod_id, &transfer, local_path, &sha256, size_bytes)
                .await?;
        }
        Ok(sha256)
    }

    // An inline write or a legacy /files fallback needs no streaming transfer.
    async fn start_upload(
        &self,
        pod_id: &str,
        workspace_path: &str,
        local_path: &Path,
        mode: Option<&str>,
        inline_limit_bytes: u64,
        (sha256, size_bytes): (&str, u64),
    ) -> Result<Option<TransferView>, Error> {
        if size_bytes <= inline_limit_bytes {
            let bytes = tokio::fs::read(local_path).await?;
            self.put_file(pod_id, workspace_path, &bytes, mode).await?;
            return Ok(None);
        }

        let mut idem_hasher = Sha256::new();
        idem_hasher.update(workspace_path.as_bytes());
        idem_hasher.update(b"\0");
        idem_hasher.update(sha256.as_bytes());
        let idem_hash = hex_encode(&idem_hasher.finalize());
        let idem = format!("upload-{pod_id}-{}", &idem_hash[..16]);
        let transfer = match self
            .create_transfer(
                pod_id,
                &idem,
                CreateTransferInput {
                    direction: TransferDirection::Upload,
                    workspace_path: workspace_path.to_string(),
                    file_mode: mode.map(str::to_string),
                    expected_sha256: Some(sha256.to_string()),
                    size_bytes: i64::try_from(size_bytes).ok(),
                },
            )
            .await
        {
            Ok(view) => view,
            Err(Error::Http {
                status: 404 | 405 | 501,
                ..
            }) => {
                let bytes = tokio::fs::read(local_path).await?;
                self.put_file(pod_id, workspace_path, &bytes, mode).await?;
                return Ok(None);
            }
            Err(err) => return Err(err),
        };

        Ok(Some(transfer))
    }

    // Return the original completion response and the successful PUT payload size.
    async fn send_upload(
        &self,
        pod_id: &str,
        transfer: &TransferView,
        local_path: &Path,
        sha256: &str,
        size_bytes: u64,
    ) -> Result<(Option<TransferView>, u64), Error> {
        let transfer_state = transfer
            .state
            .as_deref()
            .map(|s| s.trim().to_ascii_lowercase());
        if matches!(transfer_state.as_deref(), Some("completed")) {
            return Ok((None, 0));
        }

        let mut sent = 0;
        if !matches!(transfer_state.as_deref(), Some("uploaded")) {
            let target_url = self.resolve_transfer_content_url(
                pod_id,
                &transfer.id,
                transfer.content_path.as_deref(),
                transfer.staging_uri.as_deref(),
            );
            self.upload_transfer_content_with_retry(&target_url, local_path, size_bytes)
                .await?;
            sent = size_bytes;
        }
        let result = self.complete_transfer(pod_id, &transfer.id, sha256).await?;
        Ok((Some(result), sent))
    }

    async fn upload_transfer_content_with_retry(
        &self,
        target_url: &str,
        local_path: &Path,
        size_bytes: u64,
    ) -> Result<(), Error> {
        let mut attempt = 0usize;
        loop {
            match self
                .upload_transfer_content_once(target_url, local_path, size_bytes)
                .await
            {
                Ok(()) => return Ok(()),
                Err((err, Some(wait))) if attempt < self.stream_retry_delays.len() => {
                    eprintln!(
                        "warning: transient transfer upload failure (attempt {}/{}): {err}; retrying",
                        attempt + 1,
                        self.stream_retry_delays.len() + 1
                    );
                    tokio::time::sleep(self.stream_retry_delays[attempt].max(wait)).await;
                    attempt += 1;
                }
                Err((err, _)) => return Err(err),
            }
        }
    }

    async fn upload_transfer_content_once(
        &self,
        target_url: &str,
        local_path: &Path,
        size_bytes: u64,
    ) -> Result<(), (Error, Option<Duration>)> {
        let file = tokio::fs::File::open(local_path)
            .await
            .map_err(|err| (Error::Io(err), None))?;
        let mut req = self
            .http_upload
            .put(target_url)
            .header(reqwest::header::CONTENT_TYPE, "application/octet-stream")
            .header(reqwest::header::CONTENT_LENGTH, size_bytes)
            .body(reqwest::Body::from(file));
        if same_origin(&self.base_url, target_url) {
            if let Some(ref tok) = self.token {
                req = req.bearer_auth(tok);
            }
        }
        let resp = req.send().await.map_err(|err| {
            (
                Error::Pods(format!(
                    "uploading transfer content to {target_url}: {}",
                    format_reqwest_error(&err)
                )),
                Some(Duration::ZERO),
            )
        })?;
        if !resp.status().is_success() {
            let status = resp.status().as_u16();
            let wait = retry_after(resp.headers()).unwrap_or_default();
            let body = resp.text().await.unwrap_or_default();
            return Err((
                Error::Http {
                    status,
                    url: target_url.to_string(),
                    message: body,
                },
                is_transient_http_status(status).then_some(wait),
            ));
        }
        Ok(())
    }

    /// Downloads a workspace file to `dest_path`, returning `(sha256_hex, size_bytes)`.
    /// Uses inline `/files` when `known_size_bytes <= Some(inline_limit_bytes)`, and
    /// streams via `/transfers` with idempotent transient retries otherwise
    /// (falling back to `/files` on 404/405/501).
    pub async fn download_file_to_path(
        &self,
        pod_id: &str,
        workspace_path: &str,
        dest_path: &Path,
        known_size_bytes: Option<u64>,
        inline_limit_bytes: u64,
    ) -> Result<(String, u64), Error> {
        if known_size_bytes.is_some_and(|sz| sz <= inline_limit_bytes) {
            return self
                .download_inline_to_path(pod_id, workspace_path, dest_path)
                .await;
        }

        let idem = format!(
            "download-{pod_id}-{}",
            &superschematic_tasks::digest_value(workspace_path)[..16]
        );
        let transfer = match self
            .create_transfer(
                pod_id,
                &idem,
                CreateTransferInput {
                    direction: TransferDirection::Download,
                    workspace_path: workspace_path.to_string(),
                    file_mode: None,
                    expected_sha256: None,
                    size_bytes: known_size_bytes.and_then(|s| i64::try_from(s).ok()),
                },
            )
            .await
        {
            Ok(view) => view,
            Err(Error::Http {
                status: 404 | 405 | 501,
                ..
            }) => {
                return self
                    .download_inline_to_path(pod_id, workspace_path, dest_path)
                    .await;
            }
            Err(err) => return Err(err),
        };

        let download_url = self.resolve_transfer_content_url(
            pod_id,
            &transfer.id,
            transfer.content_path.as_deref(),
            transfer.staging_uri.as_deref(),
        );
        let (actual_sha256, total) = self
            .download_transfer_content_with_retry(&download_url, dest_path)
            .await?;

        if let Some(ref expected) = transfer.expected_sha256 {
            let expected_hex = expected.strip_prefix("sha256:").unwrap_or(expected);
            if !expected_hex.is_empty() && expected_hex != actual_sha256 {
                let _ = tokio::fs::remove_file(dest_path).await;
                return Err(Error::Pods(format!(
                    "transfer {} digest mismatch: expected {expected_hex}, got {actual_sha256}",
                    transfer.id
                )));
            }
        }
        match self
            .complete_transfer(pod_id, &transfer.id, &actual_sha256)
            .await
        {
            Ok(_)
            | Err(Error::Http {
                status: 404 | 409, ..
            }) => {}
            Err(err) => return Err(err),
        }
        Ok((actual_sha256, total))
    }

    async fn download_transfer_content_with_retry(
        &self,
        download_url: &str,
        dest_path: &Path,
    ) -> Result<(String, u64), Error> {
        let mut attempt = 0usize;
        loop {
            match self
                .download_transfer_content_once(download_url, dest_path)
                .await
            {
                Ok(pair) => return Ok(pair),
                Err((err, Some(wait))) if attempt < self.stream_retry_delays.len() => {
                    eprintln!(
                        "warning: transient transfer download failure (attempt {}/{}): {err}; retrying",
                        attempt + 1,
                        self.stream_retry_delays.len() + 1
                    );
                    tokio::time::sleep(self.stream_retry_delays[attempt].max(wait)).await;
                    attempt += 1;
                }
                Err((err, _)) => return Err(err),
            }
        }
    }

    async fn download_transfer_content_once(
        &self,
        download_url: &str,
        dest_path: &Path,
    ) -> Result<(String, u64), (Error, Option<Duration>)> {
        let mut req = self.http_download.get(download_url);
        if same_origin(&self.base_url, download_url) {
            if let Some(ref tok) = self.token {
                req = req.bearer_auth(tok);
            }
        }
        let mut response = req.send().await.map_err(|err| {
            (
                Error::Pods(format!(
                    "downloading transfer content from {download_url}: {}",
                    format_reqwest_error(&err)
                )),
                Some(Duration::ZERO),
            )
        })?;
        if !response.status().is_success() {
            let status = response.status().as_u16();
            let wait = retry_after(response.headers()).unwrap_or_default();
            let body = response.text().await.unwrap_or_default();
            return Err((
                Error::Http {
                    status,
                    url: download_url.to_string(),
                    message: body,
                },
                is_transient_http_status(status).then_some(wait),
            ));
        }

        if let Some(parent) = dest_path.parent() {
            tokio::fs::create_dir_all(parent)
                .await
                .map_err(|err| (Error::Io(err), None))?;
        }
        let mut out = tokio::fs::File::create(dest_path)
            .await
            .map_err(|err| (Error::Io(err), None))?;
        let mut hasher = Sha256::new();
        let mut total: u64 = 0;
        loop {
            match response.chunk().await {
                Ok(Some(chunk)) => {
                    hasher.update(&chunk);
                    out.write_all(&chunk)
                        .await
                        .map_err(|err| (Error::Io(err), None))?;
                    total = total.saturating_add(u64::try_from(chunk.len()).unwrap_or(u64::MAX));
                }
                Ok(None) => break,
                Err(err) => {
                    drop(out);
                    let _ = tokio::fs::remove_file(dest_path).await;
                    return Err((
                        Error::Pods(format!(
                            "reading transfer download stream: {}",
                            format_reqwest_error(&err)
                        )),
                        Some(Duration::ZERO),
                    ));
                }
            }
        }
        out.flush().await.map_err(|err| (Error::Io(err), None))?;
        Ok((hex_encode(&hasher.finalize()), total))
    }

    async fn download_inline_to_path(
        &self,
        pod_id: &str,
        workspace_path: &str,
        dest_path: &Path,
    ) -> Result<(String, u64), Error> {
        let bytes = self.get_file(pod_id, workspace_path).await?;
        if let Some(parent) = dest_path.parent() {
            tokio::fs::create_dir_all(parent).await?;
        }
        tokio::fs::write(dest_path, &bytes).await?;
        let sha256 = superschematic_tasks::sha256_hex(&bytes);
        let size = u64::try_from(bytes.len()).unwrap_or(u64::MAX);
        Ok((sha256, size))
    }

    fn resolve_custom_download_url(
        &self,
        content_path: Option<&str>,
        staging_uri: Option<&str>,
    ) -> Option<String> {
        for candidate in [content_path, staging_uri].into_iter().flatten() {
            let trimmed = candidate.trim();
            if trimmed.starts_with("http://") || trimmed.starts_with("https://") {
                return Some(trimmed.to_string());
            }
            if trimmed.starts_with('/') {
                return Some(format!("{}{trimmed}", self.base_url));
            }
        }
        None
    }

    fn resolve_transfer_content_url(
        &self,
        pod_id: &str,
        transfer_id: &str,
        content_path: Option<&str>,
        staging_uri: Option<&str>,
    ) -> String {
        if let Some(custom) = self.resolve_custom_download_url(content_path, staging_uri) {
            return custom;
        }
        format!(
            "{}/api/v1/pods/{pod_id}/transfers/{transfer_id}/content",
            self.base_url
        )
    }

    // DELETE accepts asynchronous termination. Confirm it before replacement.
    pub(crate) async fn wait_for_termination(&self, pod_id: &str) -> Result<(), Error> {
        loop {
            match self.get_pod(pod_id).await {
                Ok(view) if view.state == "terminated" => return Ok(()),
                Err(Error::Http { status: 404, .. }) => return Ok(()),
                Err(err) => return Err(err),
                Ok(_) => tokio::time::sleep(self.poll_interval).await,
            }
        }
    }

    /// Terminates a pod (`DELETE /api/v1/pods/{pod_id}`), retrying transient
    /// 5xx and transport failures with exponential backoff.
    pub async fn delete_pod(&self, pod_id: &str) -> Result<(), Error> {
        let pod_id = pod_id.to_string();
        match self
            .retry_transient("delete_pod", || {
                let pod_id = pod_id.clone();
                async move { self.sdk.pods.delete_pod(pod_id, None).await }
            })
            .await
        {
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

fn is_transient_http_status(status: u16) -> bool {
    matches!(status, 408 | 429 | 500..=599)
}

fn is_transient_sdk_error(err: &SDKError) -> bool {
    match err {
        SDKError::Network(_) | SDKError::Timeout(_) => true,
        // A 429 has its own retry owner (the SDK or FileEndpoint).
        SDKError::Api { status_code, .. } => matches!(status_code, 408 | 500..=599),
        _ => false,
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
        other => Error::Pods(format!("{op}: {other}")),
    }
}

/// Extracts log text and the highest SSE `id:` sequence number from an SSE
/// payload, skipping frames whose `id:` is `<= initial_cursor` when
/// `initial_cursor > 0` so repeated polls never duplicate lines.
pub(crate) fn parse_sse_output_with_cursor(raw: &str, initial_cursor: i64) -> (String, i64) {
    let mut out = String::new();
    let mut saw_sse_syntax = false;
    let mut max_cursor = initial_cursor;
    let mut current_id: Option<i64> = None;

    for line in raw.lines() {
        let line = line.strip_suffix('\r').unwrap_or(line);
        if line.is_empty() {
            current_id = None;
            continue;
        }
        if line.starts_with(':') || line.starts_with("event:") || line.starts_with("retry:") {
            saw_sse_syntax = true;
            continue;
        }
        if let Some(id_raw) = line.strip_prefix("id:") {
            saw_sse_syntax = true;
            if let Ok(seq) = id_raw.trim().parse::<i64>() {
                current_id = Some(seq);
                if seq > max_cursor {
                    max_cursor = seq;
                }
            }
            continue;
        }
        let Some(payload) = line.strip_prefix("data:") else {
            continue;
        };
        saw_sse_syntax = true;
        if initial_cursor > 0 && current_id.is_some_and(|seq| seq <= initial_cursor) {
            continue;
        }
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

    if saw_sse_syntax {
        (out, max_cursor)
    } else if initial_cursor == 0 {
        (raw.to_string(), max_cursor)
    } else {
        (String::new(), max_cursor)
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

fn extract_origin(url: &str) -> Option<(&str, &str)> {
    let (scheme, rest) = url.split_once("://")?;
    let authority = rest.split('/').next()?;
    Some((scheme, authority))
}

fn same_origin(base: &str, candidate: &str) -> bool {
    match (extract_origin(base), extract_origin(candidate)) {
        (Some(a), Some(b)) => a.0.eq_ignore_ascii_case(b.0) && a.1.eq_ignore_ascii_case(b.1),
        _ => false,
    }
}

#[cfg(test)]
mod provision_tests {
    use super::*;

    /// A wait that the SDK ended passes, as a connection that broke does.
    #[test]
    fn a_timeout_of_the_sdk_is_transient() {
        for (error, transient) in [
            (SDKError::Timeout(Duration::from_secs(30)), true),
            (SDKError::Contract("no answer of the API".to_owned()), false),
        ] {
            assert_eq!(is_transient_sdk_error(&error), transient, "{error:?}");
        }
    }

    #[tokio::test]
    async fn provision_backoff_cannot_extend_the_original_request_deadline() {
        let socket = tokio::net::TcpSocket::new_v4().unwrap();
        socket.bind("127.0.0.1:0".parse().unwrap()).unwrap();
        let client = reqwest::Client::new();
        let request = client
            .post(format!(
                "http://{}/api/v1/pods",
                socket.local_addr().unwrap()
            ))
            .header("Idempotency-Key", "check-short-budget")
            .timeout(Duration::from_secs(1))
            .build()
            .unwrap();
        let mut task = tokio::spawn(Submission::CreatePod.send(client, request));
        assert!(tokio::time::timeout(Duration::from_millis(150), &mut task)
            .await
            .is_err());
        let listener = socket.listen(4).unwrap();
        let (_connection, _) = tokio::time::timeout(Duration::from_secs(2), listener.accept())
            .await
            .unwrap()
            .unwrap();
        // The initial refusal and backoff already spent at least 500 ms.
        // Withhold the reply. The retry must not get a fresh one-second timeout.
        let error = tokio::time::timeout(Duration::from_millis(850), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap_err();
        assert!(error.is_timeout());
    }
}
