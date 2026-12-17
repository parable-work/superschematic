//! Zero-cost-when-disabled runtime conformance trace emitter and `Drop`-based
//! `SeamGuard` coverage-breach detection for Rust servers and repositories
//! (#928).
//!
//! When no sink is installed (`SUPERSCHEMATIC_CONFORMANCE_TRACE` is unset and
//! no in-memory collector is passed), `arm_seam` returns an empty `SeamGuard`
//! with zero heap allocation and zero file I/O. Tracing is never configurable
//! from HTTP input.

use std::fs::OpenOptions;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};

use aws_lc_rs::digest;
use serde::{Deserialize, Serialize};
use uuid::Uuid;

/// Environment variable that enables file-backed NDJSON conformance tracing at
/// server startup. Never read from HTTP inputs.
pub const ENV_VAR: &str = "SUPERSCHEMATIC_CONFORMANCE_TRACE";

/// Current NDJSON trace format schema version.
pub const SCHEMA_VERSION: u32 = 1;

/// Runtime language tag emitted by Rust servers and repositories.
pub const RUNTIME_LANG: &str = "rust";

/// Closed verdict values.
pub const VERDICT_ALLOW: &str = "allow";
pub const VERDICT_DENY: &str = "deny";

/// Closed auth verdict values for `AbstractState`.
pub const AUTH_VERDICT_NONE: &str = "none";
pub const AUTH_VERDICT_ALLOW: &str = "allow";
pub const AUTH_VERDICT_DENY: &str = "deny";

/// Closed actor kind values.
pub const ACTOR_KIND_ANONYMOUS: &str = "anonymous";
pub const ACTOR_KIND_USER: &str = "user";
pub const ACTOR_KIND_PARTY: &str = "party";
pub const ACTOR_KIND_AGENT: &str = "agent";
pub const ACTOR_KIND_EXTENSION: &str = "extension";
pub const ACTOR_KIND_SERVICE: &str = "service";
pub const ACTOR_KIND_SYSTEM: &str = "system";

/// One NDJSON line of a conformance trace.
#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct TraceStep {
    pub schema_version: u32,
    pub seq: u64,
    pub request_id: String,
    pub service: String,
    pub runtime_lang: String,
    pub abstract_state: AbstractState,
    pub action: TraceAction,
}

/// Opaque, secret-free summary of the active request security context.
#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct AbstractState {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolved_tenant: Option<String>,
    pub actor_label: String,
    pub actor_kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acting_for: Option<String>,
    pub auth_verdict: String,
}

/// Opaque per-row observation inside `TraceAction::AudienceRead`.
#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct RowLabel {
    pub row_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tenant_label: Option<String>,
    pub effective_audience_ok: bool,
}

/// Closed tagged union of runtime conformance trace actions.
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(tag = "type")]
pub enum TraceAction {
    AuthCheck {
        route: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        operation: Option<String>,
        required_permissions: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        granted_permissions: Option<Vec<String>>,
        verdict: String,
    },
    TenantResolve {
        bound_host_label: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        claimed_tenant: Option<String>,
        resolved_tenant: String,
        verdict: String,
    },
    AudienceRead {
        table: String,
        row_labels: Vec<RowLabel>,
        count: usize,
    },
    WriteRow {
        table: String,
        row_id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        tenant_label: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        claimed_tenant: Option<String>,
        created_or_updated: String,
    },
    StateMachineTransition {
        table: String,
        row_id: String,
        field: String,
        from_state: String,
        to_state: String,
        accepted: bool,
    },
    FenceAdvance {
        table: String,
        row_id: String,
        field: String,
        prev_value: i64,
        next_value: i64,
        accepted: bool,
    },
    GrantCheck {
        grant_id: String,
        holder_label: String,
        active_at_check: bool,
        target_ok: bool,
        verdict: String,
    },
    ErrorEmit {
        status: u16,
        code: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reason: Option<String>,
        in_sanitized_alphabet: bool,
    },
    ImplBug {
        seam: String,
        detail: String,
    },
}

/// Sink receiving emitted conformance trace steps.
pub trait ConformanceSink: Send + Sync + std::fmt::Debug {
    fn record(&self, step: TraceStep);
}

/// In-memory trace collector for tests.
#[derive(Debug, Default)]
pub struct MemoryConformanceSink {
    seq: AtomicU64,
    steps: Mutex<Vec<TraceStep>>,
}

impl MemoryConformanceSink {
    pub fn new() -> Arc<Self> {
        Arc::new(Self::default())
    }

    pub fn steps(&self) -> Vec<TraceStep> {
        self.steps.lock().map(|g| g.clone()).unwrap_or_default()
    }

    pub fn ndjson(&self) -> String {
        let steps = self.steps();
        let mut out = String::new();
        for s in &steps {
            if let Ok(line) = serde_json::to_string(s) {
                out.push_str(&line);
                out.push('\n');
            }
        }
        out
    }

    pub fn write_file(&self, path: impl AsRef<Path>) -> std::io::Result<()> {
        std::fs::write(path, self.ndjson())
    }

    pub fn reset(&self) {
        if let Ok(mut g) = self.steps.lock() {
            g.clear();
        }
        self.seq.store(0, Ordering::SeqCst);
    }
}

impl ConformanceSink for MemoryConformanceSink {
    fn record(&self, mut step: TraceStep) {
        step.schema_version = SCHEMA_VERSION;
        step.runtime_lang = RUNTIME_LANG.to_owned();
        step.seq = self.seq.fetch_add(1, Ordering::SeqCst) + 1;
        if let Ok(mut g) = self.steps.lock() {
            g.push(step);
        }
    }
}

/// File-backed NDJSON sink activated by `SUPERSCHEMATIC_CONFORMANCE_TRACE`.
#[derive(Debug)]
pub struct FileConformanceSink {
    path: PathBuf,
    seq: AtomicU64,
    file: Mutex<std::fs::File>,
}

impl FileConformanceSink {
    pub fn open(path: impl AsRef<Path>) -> std::io::Result<Arc<Self>> {
        let path = path.as_ref().to_path_buf();
        let file = OpenOptions::new().create(true).append(true).open(&path)?;
        Ok(Arc::new(Self {
            path,
            seq: AtomicU64::new(0),
            file: Mutex::new(file),
        }))
    }

    pub fn path(&self) -> &Path {
        &self.path
    }
}

impl ConformanceSink for FileConformanceSink {
    fn record(&self, mut step: TraceStep) {
        step.schema_version = SCHEMA_VERSION;
        step.runtime_lang = RUNTIME_LANG.to_owned();
        step.seq = self.seq.fetch_add(1, Ordering::SeqCst) + 1;
        if let Ok(mut line) = serde_json::to_string(&step) {
            line.push('\n');
            if let Ok(mut f) = self.file.lock() {
                let _ = f.write_all(line.as_bytes());
                let _ = f.flush();
            }
        }
    }
}

/// Returns a `FileConformanceSink` when `SUPERSCHEMATIC_CONFORMANCE_TRACE` is
/// set to a non-empty path, or `Ok(None)` when unset (zero allocation, zero
/// file I/O). Never reads from HTTP inputs.
pub fn sink_from_env() -> std::io::Result<Option<Arc<dyn ConformanceSink>>> {
    let Ok(raw) = std::env::var(ENV_VAR) else {
        return Ok(None);
    };
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    let sink = FileConformanceSink::open(trimmed)?;
    Ok(Some(sink))
}

/// Deterministic, secret-free opaque SHA-256 label (`"sha256:<32-hex>"`).
/// Returns `""` for an empty string.
pub fn hash_label(raw: &str) -> String {
    if raw.is_empty() {
        return String::new();
    }
    let digest = digest::digest(&digest::SHA256, raw.as_bytes());
    let mut out = String::with_capacity(7 + 32);
    out.push_str("sha256:");
    for b in &digest.as_ref()[..16] {
        use std::fmt::Write as _;
        let _ = write!(out, "{b:02x}");
    }
    out
}

/// Mutable per-request conformance state bound into the active request scope.
#[derive(Debug)]
pub struct RequestState {
    sink: Arc<dyn ConformanceSink>,
    request_id: String,
    service: String,
    inner: RwLock<RequestStateInner>,
}

#[derive(Debug)]
struct RequestStateInner {
    route: Option<String>,
    operation: Option<String>,
    resolved_tenant: Option<String>,
    actor_label: String,
    actor_kind: String,
    acting_for: Option<String>,
    auth_verdict: String,
}

impl RequestState {
    pub fn new(
        sink: Arc<dyn ConformanceSink>,
        service: impl Into<String>,
        request_id: impl Into<String>,
    ) -> Arc<Self> {
        let mut req_id = request_id.into();
        if req_id.is_empty() {
            req_id = format!("req_{}", Uuid::new_v4().simple());
        }
        let mut svc = service.into();
        if svc.is_empty() {
            svc = "service".to_owned();
        }
        Arc::new(Self {
            sink,
            request_id: req_id,
            service: svc,
            inner: RwLock::new(RequestStateInner {
                route: None,
                operation: None,
                resolved_tenant: None,
                actor_label: ACTOR_KIND_ANONYMOUS.to_owned(),
                actor_kind: ACTOR_KIND_ANONYMOUS.to_owned(),
                acting_for: None,
                auth_verdict: AUTH_VERDICT_NONE.to_owned(),
            }),
        })
    }

    pub fn set_route(&self, route: impl Into<String>, operation: Option<String>) {
        if let Ok(mut g) = self.inner.write() {
            g.route = Some(route.into());
            g.operation = operation;
        }
    }

    pub fn route_and_operation(&self) -> (Option<String>, Option<String>) {
        self.inner
            .read()
            .map(|g| (g.route.clone(), g.operation.clone()))
            .unwrap_or((None, None))
    }

    pub fn set_resolved_tenant(&self, tenant_id: impl Into<String>) {
        if let Ok(mut g) = self.inner.write() {
            g.resolved_tenant = Some(tenant_id.into());
        }
    }

    pub fn set_actor(&self, subject: Option<&str>, kind: &str, acting_for: Option<&str>) {
        if let Ok(mut g) = self.inner.write() {
            match subject {
                Some(s) if !s.is_empty() => {
                    g.actor_label = hash_label(s);
                    g.actor_kind = if kind.is_empty() {
                        ACTOR_KIND_USER.to_owned()
                    } else {
                        kind.to_owned()
                    };
                }
                _ => {
                    g.actor_label = ACTOR_KIND_ANONYMOUS.to_owned();
                    g.actor_kind = ACTOR_KIND_ANONYMOUS.to_owned();
                }
            }
            if let Some(af) = acting_for.filter(|v| !v.is_empty()) {
                g.acting_for = Some(hash_label(af));
            }
        }
    }

    pub fn set_auth_verdict(&self, verdict: &str) {
        if let Ok(mut g) = self.inner.write() {
            g.auth_verdict = verdict.to_owned();
        }
    }

    pub fn snapshot(&self) -> AbstractState {
        if let Ok(g) = self.inner.read() {
            AbstractState {
                resolved_tenant: g.resolved_tenant.clone(),
                actor_label: g.actor_label.clone(),
                actor_kind: g.actor_kind.clone(),
                acting_for: g.acting_for.clone(),
                auth_verdict: g.auth_verdict.clone(),
            }
        } else {
            AbstractState {
                resolved_tenant: None,
                actor_label: ACTOR_KIND_ANONYMOUS.to_owned(),
                actor_kind: ACTOR_KIND_ANONYMOUS.to_owned(),
                acting_for: None,
                auth_verdict: AUTH_VERDICT_NONE.to_owned(),
            }
        }
    }

    pub fn record(&self, action: TraceAction) {
        self.sink.record(TraceStep {
            schema_version: SCHEMA_VERSION,
            seq: 0,
            request_id: self.request_id.clone(),
            service: self.service.clone(),
            runtime_lang: RUNTIME_LANG.to_owned(),
            abstract_state: self.snapshot(),
            action,
        });
    }
}

#[cfg(any(
    feature = "server",
    feature = "http-client",
    feature = "identity",
    feature = "postgres",
    feature = "sqlite",
    feature = "gcs",
    feature = "memorystore-redis",
    feature = "otel"
))]
mod task_scope {
    use std::future::Future;
    use std::sync::Arc;

    use super::RequestState;

    tokio::task_local! {
        static CURRENT_CONFORMANCE: Arc<RequestState>;
    }

    /// Runs `fut` with `state` bound in the current async task scope.
    pub async fn scope_conformance<F>(state: Arc<RequestState>, fut: F) -> F::Output
    where
        F: Future,
    {
        CURRENT_CONFORMANCE.scope(state, fut).await
    }

    /// Returns the active task-local conformance `RequestState`, if any.
    pub fn current_state() -> Option<Arc<RequestState>> {
        CURRENT_CONFORMANCE.try_with(Arc::clone).ok()
    }
}

#[cfg(any(
    feature = "server",
    feature = "http-client",
    feature = "identity",
    feature = "postgres",
    feature = "sqlite",
    feature = "gcs",
    feature = "memorystore-redis",
    feature = "otel"
))]
pub use task_scope::scope_conformance;

std::thread_local! {
    static THREAD_CONFORMANCE: std::cell::RefCell<Option<Arc<RequestState>>> = const { std::cell::RefCell::new(None) };
}

/// Runs `f` synchronously with `state` bound on the current thread (used by
/// hostless / SQLite sync call paths and unit tests).
pub fn with_sync_conformance<T>(state: Arc<RequestState>, f: impl FnOnce() -> T) -> T {
    struct Reset(Option<Arc<RequestState>>);
    impl Drop for Reset {
        fn drop(&mut self) {
            THREAD_CONFORMANCE.with(|slot| {
                *slot.borrow_mut() = self.0.take();
            });
        }
    }
    let prev = THREAD_CONFORMANCE.with(|slot| slot.borrow_mut().replace(state));
    let _reset = Reset(prev);
    f()
}

/// Returns the active conformance `RequestState` from task-local or
/// thread-local storage, or `None` when tracing is disabled.
pub fn current_state() -> Option<Arc<RequestState>> {
    #[cfg(any(
        feature = "server",
        feature = "http-client",
        feature = "identity",
        feature = "postgres",
        feature = "sqlite",
        feature = "gcs",
        feature = "memorystore-redis",
        feature = "otel"
    ))]
    if let Some(st) = task_scope::current_state() {
        return Some(st);
    }
    THREAD_CONFORMANCE.with(|slot| slot.borrow().clone())
}

/// Records `action` if conformance tracing is active in the current scope.
pub fn record_action(action: TraceAction) {
    if let Some(st) = current_state() {
        st.record(action);
    }
}

/// Updates the active request's resolved tenant label.
pub fn set_resolved_tenant(tenant_id: &str) {
    if let Some(st) = current_state() {
        st.set_resolved_tenant(tenant_id);
    }
}

/// Updates the active request's hashed actor label and kind.
pub fn set_actor(subject: Option<&str>, kind: &str, acting_for: Option<&str>) {
    if let Some(st) = current_state() {
        st.set_actor(subject, kind, acting_for);
    }
}

/// Updates the active request's auth_verdict.
pub fn set_auth_verdict(verdict: &str) {
    if let Some(st) = current_state() {
        st.set_auth_verdict(verdict);
    }
}

/// Records the active route and operation name.
pub fn set_route(route: &str, operation: Option<&str>) {
    if let Some(st) = current_state() {
        st.set_route(route, operation.map(str::to_owned));
    }
}

/// Coverage-breach guard for a critical security or state-transition seam.
///
/// If dropped without calling [`SeamGuard::record`] (via early return, `?`, or
/// panic unwind), `Drop` automatically emits `TraceAction::ImplBug`. When
/// conformance tracing is disabled, `arm_seam` returns `SeamGuard { inner: None }`
/// with zero heap allocation.
pub struct SeamGuard {
    inner: Option<ArmedSeam>,
}

struct ArmedSeam {
    state: Arc<RequestState>,
    seam: &'static str,
    recorded: bool,
}

/// Arms a coverage-breach guard for `seam`. Zero heap allocation when disabled.
pub fn arm_seam(seam: &'static str) -> SeamGuard {
    let Some(state) = current_state() else {
        return SeamGuard { inner: None };
    };
    SeamGuard {
        inner: Some(ArmedSeam {
            state,
            seam,
            recorded: false,
        }),
    }
}

impl SeamGuard {
    /// Records `action` and disarms the `ImplBug` drop guard.
    pub fn record(&mut self, action: TraceAction) {
        if let Some(armed) = self.inner.as_mut() {
            armed.recorded = true;
            armed.state.record(action);
        }
    }
}

impl Drop for SeamGuard {
    fn drop(&mut self) {
        if let Some(armed) = self.inner.as_mut() {
            if !armed.recorded {
                armed.recorded = true;
                armed.state.record(TraceAction::ImplBug {
                    seam: armed.seam.to_owned(),
                    detail: "seam exited without recording action".to_owned(),
                });
            }
        }
    }
}

/// Reports whether `code` is in the closed RFC 9457 / runtime error alphabet.
pub fn is_sanitized_error_code(code: &str) -> bool {
    matches!(
        code,
        "bad_request"
            | "invalid_input"
            | "unauthorized"
            | "forbidden"
            | "service_unauthorized"
            | "service_forbidden"
            | "not_found"
            | "method_not_allowed"
            | "conflict"
            | "gone"
            | "precondition_failed"
            | "payload_too_large"
            | "unsupported_media_type"
            | "unprocessable_entity"
            | "too_many_requests"
            | "internal"
            | "internal_error"
            | "not_implemented"
            | "service_unavailable"
            | "gateway_timeout"
            | "invalid_signature"
            | "client_too_old"
            | "idempotency_conflict"
            | "idempotency_in_progress"
            | "invalid_state_transition"
            | "fence_conflict"
            | "version_conflict"
            | "permission_denied"
            | "authentication_required"
            | "rate_limited"
            | "validation_failed"
            | "cross_origin"
            | "invalid_credentials"
            | "pending_approval"
            | "invalid_permission"
            | "not_pending"
    )
}

/// Records an `ErrorEmit` step if conformance tracing is active.
pub fn record_error(status: u16, code: &str) {
    if status < 400 {
        return;
    }
    let Some(st) = current_state() else {
        return;
    };
    let resolved = if code.is_empty() {
        default_code_for_status(status)
    } else {
        code
    };
    st.record(TraceAction::ErrorEmit {
        status,
        code: resolved.to_owned(),
        reason: None,
        in_sanitized_alphabet: is_sanitized_error_code(resolved),
    });
}

/// Default RFC 9457 error code for an HTTP error status.
pub fn default_code_for_status(status: u16) -> &'static str {
    match status {
        400 => "bad_request",
        401 => "unauthorized",
        403 => "forbidden",
        404 => "not_found",
        405 => "method_not_allowed",
        409 => "conflict",
        410 => "gone",
        412 => "precondition_failed",
        413 => "payload_too_large",
        415 => "unsupported_media_type",
        422 => "unprocessable_entity",
        429 => "too_many_requests",
        501 => "not_implemented",
        503 => "service_unavailable",
        504 => "gateway_timeout",
        s if s >= 500 => "internal_error",
        _ => "bad_request",
    }
}

#[cfg(feature = "server")]
mod middleware {
    use std::future::Future;
    use std::pin::Pin;
    use std::sync::Arc;
    use std::task::{Context, Poll};

    use axum::extract::Request;
    use axum::response::Response;
    use tower_layer::Layer;
    use tower_service::Service;

    use super::{scope_conformance, ConformanceSink, RequestState};
    use crate::response::REQUEST_ID_HEADER;

    /// Tower [`Layer`] binding per-request conformance tracing when `sink` is
    /// `Some`. When `sink` is `None`, requests pass straight through with zero
    /// allocation or file I/O.
    #[derive(Clone, Debug)]
    pub struct ConformanceLayer {
        service: Arc<str>,
        sink: Option<Arc<dyn ConformanceSink>>,
    }

    impl ConformanceLayer {
        pub fn new(service: impl Into<String>, sink: Option<Arc<dyn ConformanceSink>>) -> Self {
            Self {
                service: Arc::from(service.into()),
                sink,
            }
        }
    }

    impl<S> Layer<S> for ConformanceLayer {
        type Service = ConformanceMiddleware<S>;

        fn layer(&self, inner: S) -> Self::Service {
            ConformanceMiddleware {
                inner,
                service: Arc::clone(&self.service),
                sink: self.sink.clone(),
            }
        }
    }

    /// Axum/Tower middleware binding a conformance [`RequestState`] into the
    /// task-local scope for each request.
    #[derive(Clone, Debug)]
    pub struct ConformanceMiddleware<S> {
        inner: S,
        service: Arc<str>,
        sink: Option<Arc<dyn ConformanceSink>>,
    }

    /// Builds a [`ConformanceLayer`] for `Router::layer(...)`.
    pub fn conformance_layer(
        service: impl Into<String>,
        sink: Option<Arc<dyn ConformanceSink>>,
    ) -> ConformanceLayer {
        ConformanceLayer::new(service, sink)
    }

    impl<S> Service<Request> for ConformanceMiddleware<S>
    where
        S: Service<Request, Response = Response> + Clone + Send + 'static,
        S::Future: Send + 'static,
    {
        type Response = Response;
        type Error = S::Error;
        type Future = Pin<Box<dyn Future<Output = Result<Self::Response, Self::Error>> + Send>>;

        fn poll_ready(&mut self, cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
            self.inner.poll_ready(cx)
        }

        fn call(&mut self, req: Request) -> Self::Future {
            let mut inner = self.inner.clone();
            let Some(sink) = self.sink.clone() else {
                return Box::pin(async move { inner.call(req).await });
            };
            let req_id = req
                .headers()
                .get(REQUEST_ID_HEADER)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("")
                .to_owned();
            let state = RequestState::new(sink, self.service.as_ref(), req_id);
            Box::pin(async move { scope_conformance(state, inner.call(req)).await })
        }
    }
}

#[cfg(feature = "server")]
pub use middleware::{conformance_layer, ConformanceLayer, ConformanceMiddleware};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn seam_guard_emits_impl_bug_on_early_return_and_panic() {
        let sink = MemoryConformanceSink::new();
        let state = RequestState::new(sink.clone(), "orders-api", "req-rust-1");

        with_sync_conformance(state.clone(), || {
            {
                let _guard = arm_seam("auth_gate");
                // Deliberate drop without calling record().
            }
            let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                let _guard = arm_seam("tenant_resolve");
                panic!("simulated panic");
            }));
        });

        let steps = sink.steps();
        assert_eq!(steps.len(), 2);
        match &steps[0].action {
            TraceAction::ImplBug { seam, .. } => assert_eq!(seam, "auth_gate"),
            other => panic!("expected ImplBug, got {other:?}"),
        }
        match &steps[1].action {
            TraceAction::ImplBug { seam, .. } => assert_eq!(seam, "tenant_resolve"),
            other => panic!("expected ImplBug, got {other:?}"),
        }
    }

    #[test]
    fn disabled_mode_is_noop() {
        let mut guard = arm_seam("auth_gate");
        assert!(guard.inner.is_none());
        guard.record(TraceAction::ErrorEmit {
            status: 403,
            code: "forbidden".to_owned(),
            reason: None,
            in_sanitized_alphabet: true,
        });
    }

    #[test]
    fn hash_label_is_deterministic_and_opaque() {
        let h = hash_label("alice@example.com");
        assert!(h.starts_with("sha256:"));
        assert_eq!(h.len(), 7 + 32);
        assert!(!h.contains("alice"));
        assert_eq!(h, hash_label("alice@example.com"));
    }
}
