//! Multi-tenancy primitives, opaque [`TenantContext`], and Axum tenant
//! resolution middleware (#923).
//!
//! Security invariant: [`TenantContext`] deliberately implements neither
//! `serde::Deserialize` nor `serde::Serialize`, nor `From<String>`,
//! `From<uuid::Uuid>`, or `FromStr`, and exposes no public `new(...)`
//! constructor. Client JSON payloads and unvalidated inputs cannot forge a
//! [`TenantContext`]; it is constructed only by the tenant resolution
//! middleware, trusted worker restoration ([`TenantContext::restore_for_worker`]),
//! or test fixtures ([`TenantContext::for_test`]).

use std::collections::{BTreeMap, HashMap};
use std::fmt;
use std::sync::Arc;

use async_trait::async_trait;
use http::{Extensions, HeaderMap};

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod database;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use database::DatabaseLookup;

/// Maximum UTF-8 byte length of a valid tenant identifier.
pub const MAX_TENANT_ID_BYTES: usize = 128;

/// Default JWT/token claim name for [`TenancyMode::IssuerClaim`].
pub const DEFAULT_ISSUER_CLAIM: &str = "tenant_id";

/// How a [`TenantContext`] was resolved.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ResolvedFrom {
    /// Resolved from the normalized HTTP `Host` header.
    Host,
    /// Resolved from a URL path prefix segment.
    PathPrefix,
    /// Resolved from a verified identity token claim.
    IssuerClaim,
    /// Restored by a background worker from a claimed queue message.
    Worker,
    /// Constructed by a test fixture.
    Test,
}

/// Opaque, validated tenant scope attached to a request, ORM session, memory
/// store, or bucket.
///
/// Deliberately does NOT implement `serde::Deserialize`, `serde::Serialize`,
/// `From<String>`, `From<uuid::Uuid>`, or `FromStr`, and has no public `new`
/// constructor so client inputs cannot deserialize into or forge a tenant
/// scope.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TenantContext {
    tenant_id: String,
    resolved_from: ResolvedFrom,
    host: Option<String>,
}

impl TenantContext {
    /// The validated tenant identifier.
    pub fn tenant_id(&self) -> &str {
        &self.tenant_id
    }

    /// How this tenant context was established.
    pub fn resolved_from(&self) -> ResolvedFrom {
        self.resolved_from
    }

    /// The normalized request host, when resolved from `Host` (or set by a test).
    pub fn host(&self) -> Option<&str> {
        self.host.as_deref()
    }

    /// Trusted runtime constructor for background workers restoring a tenant
    /// context from a claimed queue row's `tenant_id` column.
    pub fn restore_for_worker(tenant_id: impl Into<String>) -> Result<Self, TenantError> {
        let tenant_id = tenant_id.into();
        check_tenant_id(&tenant_id)?;
        Ok(Self {
            tenant_id,
            resolved_from: ResolvedFrom::Worker,
            host: None,
        })
    }

    /// Test-only constructor. Panics if `tenant_id` fails [`check_tenant_id`].
    #[doc(hidden)]
    pub fn for_test(tenant_id: impl Into<String>, host: Option<String>) -> Self {
        let tenant_id = tenant_id.into();
        check_tenant_id(&tenant_id).expect("invalid test tenant_id");
        Self {
            tenant_id,
            resolved_from: ResolvedFrom::Test,
            host,
        }
    }

    #[cfg(feature = "server")]
    fn from_middleware(
        tenant_id: String,
        resolved_from: ResolvedFrom,
        host: Option<String>,
    ) -> Result<Self, TenantError> {
        check_tenant_id(&tenant_id)?;
        Ok(Self {
            tenant_id,
            resolved_from,
            host,
        })
    }
}

/// Error returned when validating a tenant identifier, normalizing a host, or
/// querying a tenant lookup backend.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TenantError {
    /// Tenant identifier is empty.
    Empty,
    /// Tenant identifier exceeds [`MAX_TENANT_ID_BYTES`].
    TooLong { len: usize, max: usize },
    /// Tenant identifier contains a forbidden byte, character, or sequence.
    InvalidChar { reason: &'static str },
    /// Host header value is missing or malformed.
    InvalidHost { reason: &'static str },
    /// Underlying lookup store failed.
    LookupFailed(String),
}

impl fmt::Display for TenantError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Empty => f.write_str("tenant_id must not be empty"),
            Self::TooLong { len, max } => {
                write!(f, "tenant_id is {len} bytes, exceeding maximum {max}")
            }
            Self::InvalidChar { reason } => write!(f, "invalid tenant_id: {reason}"),
            Self::InvalidHost { reason } => write!(f, "invalid host: {reason}"),
            Self::LookupFailed(msg) => write!(f, "tenant lookup failed: {msg}"),
        }
    }
}

impl std::error::Error for TenantError {}

/// Validates a tenant identifier: 1..=128 UTF-8 bytes, no control bytes
/// (`< 0x20`, `0x7f`, or Unicode control chars), no whitespace, no path
/// separators or traversal (`/`, `\`, `..`), and no memorystore delimiters
/// (`:`, `*`, `?`, `[`, `]`, `@`).
pub fn check_tenant_id(id: &str) -> Result<(), TenantError> {
    if id.is_empty() {
        return Err(TenantError::Empty);
    }
    if id.len() > MAX_TENANT_ID_BYTES {
        return Err(TenantError::TooLong {
            len: id.len(),
            max: MAX_TENANT_ID_BYTES,
        });
    }
    if id.contains("..") {
        return Err(TenantError::InvalidChar {
            reason: "must not contain path traversal '..'",
        });
    }
    for &b in id.as_bytes() {
        if b < 0x20 || b == 0x7f {
            return Err(TenantError::InvalidChar {
                reason: "must not contain control bytes",
            });
        }
    }
    for ch in id.chars() {
        if ch.is_control() {
            return Err(TenantError::InvalidChar {
                reason: "must not contain control characters",
            });
        }
        if ch.is_whitespace() {
            return Err(TenantError::InvalidChar {
                reason: "must not contain whitespace",
            });
        }
        if matches!(ch, '/' | '\\') {
            return Err(TenantError::InvalidChar {
                reason: "must not contain path separators",
            });
        }
        if matches!(ch, ':' | '*' | '?' | '[' | ']' | '@') {
            return Err(TenantError::InvalidChar {
                reason: "must not contain memorystore delimiters",
            });
        }
    }
    Ok(())
}

/// Normalizes an HTTP `Host` header value: rejects malformed hosts, strips an
/// optional `:port` suffix and DNS root dot, and lowercases ASCII characters.
pub fn normalize_host(raw: &str) -> Result<String, TenantError> {
    if raw.is_empty() {
        return Err(TenantError::InvalidHost {
            reason: "host is empty",
        });
    }
    for &b in raw.as_bytes() {
        if b <= 0x20 || b >= 0x7f {
            return Err(TenantError::InvalidHost {
                reason: "host contains whitespace, control, or non-ASCII bytes",
            });
        }
    }
    if raw.contains('/')
        || raw.contains('\\')
        || raw.contains('?')
        || raw.contains('#')
        || raw.contains('@')
    {
        return Err(TenantError::InvalidHost {
            reason: "host contains forbidden URI delimiter",
        });
    }

    let host_part = if raw.starts_with('[') {
        let Some(end) = raw.find(']') else {
            return Err(TenantError::InvalidHost {
                reason: "unclosed IPv6 literal bracket",
            });
        };
        let rest = &raw[end + 1..];
        if !rest.is_empty() {
            let Some(port) = rest.strip_prefix(':') else {
                return Err(TenantError::InvalidHost {
                    reason: "unexpected trailing characters after IPv6 literal",
                });
            };
            validate_port(port)?;
        }
        let inner = &raw[1..end];
        if inner.is_empty()
            || !inner
                .bytes()
                .all(|b| b.is_ascii_hexdigit() || b == b':' || b == b'.')
        {
            return Err(TenantError::InvalidHost {
                reason: "malformed IPv6 host literal",
            });
        }
        &raw[..=end]
    } else if let Some((h, port)) = raw.split_once(':') {
        validate_port(port)?;
        h
    } else {
        raw
    };

    if host_part.is_empty() {
        return Err(TenantError::InvalidHost {
            reason: "host name before port is empty",
        });
    }
    if host_part.contains("..") || host_part.starts_with('.') {
        return Err(TenantError::InvalidHost {
            reason: "host contains empty DNS label",
        });
    }
    if !host_part.starts_with('[')
        && !host_part
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'.' || b == b'-')
    {
        return Err(TenantError::InvalidHost {
            reason: "host contains invalid hostname character",
        });
    }

    Ok(host_part
        .strip_suffix('.')
        .unwrap_or(host_part)
        .to_ascii_lowercase())
}

fn validate_port(port: &str) -> Result<(), TenantError> {
    if port.is_empty() || !port.bytes().all(|b| b.is_ascii_digit()) {
        return Err(TenantError::InvalidHost {
            reason: "port must be numeric",
        });
    }
    let parsed: u16 = port.parse().map_err(|_| TenantError::InvalidHost {
        reason: "port out of range",
    })?;
    if parsed == 0 {
        return Err(TenantError::InvalidHost {
            reason: "port must be non-zero",
        });
    }
    Ok(())
}

/// Extracts the first non-empty path segment from a URL path for
/// [`TenancyMode::PathPrefix`].
pub fn extract_path_prefix(path: &str) -> Option<&str> {
    let trimmed = path.strip_prefix('/')?;
    let segment = trimmed.split('/').next()?;
    if segment.is_empty() {
        None
    } else {
        Some(segment)
    }
}

/// Extracts the [`TenantContext`] from HTTP request [`Extensions`], if present.
pub fn tenant_from_extensions(extensions: &Extensions) -> Option<&TenantContext> {
    extensions.get::<TenantContext>()
}

/// Extracts the [`TenantContext`] from [`http::request::Parts`], if present.
pub fn tenant_from_parts(parts: &http::request::Parts) -> Option<&TenantContext> {
    parts.extensions.get::<TenantContext>()
}

/// The tenant a request runs in: the one the tenancy step put on it, or the
/// task's, for a request made in process that carries none.
pub(crate) fn tenant_of(extensions: &Extensions) -> Option<TenantContext> {
    let resolved = tenant_from_extensions(extensions).cloned();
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
    let resolved = resolved.or_else(current_tenant);
    resolved
}

/// Strategy for resolving the active tenant on an incoming HTTP request.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TenancyMode {
    /// Resolve from the normalized HTTP `Host` header.
    Host,
    /// Resolve from the first URL path prefix segment.
    PathPrefix,
    /// Resolve from an identity token claim.
    IssuerClaim,
}

impl TenancyMode {
    /// Parses the schema config string (`"host"`, `"path-prefix"`, `"issuer-claim"`).
    pub fn from_config_str(value: &str) -> Option<Self> {
        match value {
            "host" => Some(Self::Host),
            "path-prefix" => Some(Self::PathPrefix),
            "issuer-claim" => Some(Self::IssuerClaim),
            _ => None,
        }
    }
}

/// Async resolver mapping a normalized hostname (lowercase, no port) to a
/// tenant identifier.
#[async_trait]
pub trait TenantHostLookup: Send + Sync {
    async fn resolve_host(&self, host: &str) -> Result<Option<String>, TenantError>;
}

/// Async resolver mapping a URL path prefix key/slug to a tenant identifier.
#[async_trait]
pub trait TenantKeyLookup: Send + Sync {
    async fn resolve_key(&self, key: &str) -> Result<Option<String>, TenantError>;
}

/// Async extractor returning a tenant identifier from a verified token claim in
/// the request headers.
#[async_trait]
pub trait TenantClaimExtractor: Send + Sync {
    async fn extract_claim(
        &self,
        headers: &HeaderMap,
        claim_name: &str,
    ) -> Result<Option<String>, TenantError>;
}

#[async_trait]
impl TenantHostLookup for HashMap<String, String> {
    async fn resolve_host(&self, host: &str) -> Result<Option<String>, TenantError> {
        if let Some(id) = self.get(host) {
            return Ok(Some(id.clone()));
        }
        let lower = host.to_ascii_lowercase();
        Ok(self.get(&lower).cloned())
    }
}

#[async_trait]
impl TenantHostLookup for BTreeMap<String, String> {
    async fn resolve_host(&self, host: &str) -> Result<Option<String>, TenantError> {
        if let Some(id) = self.get(host) {
            return Ok(Some(id.clone()));
        }
        let lower = host.to_ascii_lowercase();
        Ok(self.get(&lower).cloned())
    }
}

#[async_trait]
impl TenantKeyLookup for HashMap<String, String> {
    async fn resolve_key(&self, key: &str) -> Result<Option<String>, TenantError> {
        Ok(self.get(key).cloned())
    }
}

#[async_trait]
impl TenantKeyLookup for BTreeMap<String, String> {
    async fn resolve_key(&self, key: &str) -> Result<Option<String>, TenantError> {
        Ok(self.get(key).cloned())
    }
}

/// Configuration for [`TenantLayer`] / [`TenantMiddleware`].
#[derive(Clone)]
pub struct TenantResolutionConfig {
    /// How requests resolve their active tenant.
    pub mode: TenancyMode,
    /// When `true` (the default), requests whose host/key/claim does not
    /// resolve to a known tenant fail closed with a uniform RFC 9457 404.
    pub fail_closed_on_unknown_host: bool,
    /// Token claim name inspected when `mode == TenancyMode::IssuerClaim`.
    /// Defaults to `"tenant_id"`.
    pub issuer_claim: String,
    /// Request paths that bypass tenant resolution (e.g. health probes).
    /// Defaults to `["/healthz", "/readyz"]`.
    pub skip_paths: Vec<String>,
    /// Lookup backend for [`TenancyMode::Host`].
    pub host_lookup: Option<Arc<dyn TenantHostLookup>>,
    /// Lookup backend for [`TenancyMode::PathPrefix`].
    pub key_lookup: Option<Arc<dyn TenantKeyLookup>>,
    /// Claim extractor for [`TenancyMode::IssuerClaim`].
    pub claim_extractor: Option<Arc<dyn TenantClaimExtractor>>,
}

impl fmt::Debug for TenantResolutionConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("TenantResolutionConfig")
            .field("mode", &self.mode)
            .field(
                "fail_closed_on_unknown_host",
                &self.fail_closed_on_unknown_host,
            )
            .field("issuer_claim", &self.issuer_claim)
            .field("skip_paths", &self.skip_paths)
            .field("has_host_lookup", &self.host_lookup.is_some())
            .field("has_key_lookup", &self.key_lookup.is_some())
            .field("has_claim_extractor", &self.claim_extractor.is_some())
            .finish()
    }
}

impl Default for TenantResolutionConfig {
    fn default() -> Self {
        Self::new(TenancyMode::Host)
    }
}

impl TenantResolutionConfig {
    /// Creates a config for `mode` with fail-closed defaults (`true`),
    /// `issuer_claim = "tenant_id"`, and `skip_paths = ["/healthz", "/readyz"]`.
    pub fn new(mode: TenancyMode) -> Self {
        Self {
            mode,
            fail_closed_on_unknown_host: true,
            issuer_claim: DEFAULT_ISSUER_CLAIM.to_owned(),
            skip_paths: vec!["/healthz".to_owned(), "/readyz".to_owned()],
            host_lookup: None,
            key_lookup: None,
            claim_extractor: None,
        }
    }

    /// Convenience constructor for host-based resolution.
    pub fn host(lookup: Arc<dyn TenantHostLookup>) -> Self {
        Self::new(TenancyMode::Host).with_host_lookup(lookup)
    }

    /// Convenience constructor for path-prefix resolution.
    pub fn path_prefix(lookup: Arc<dyn TenantKeyLookup>) -> Self {
        Self::new(TenancyMode::PathPrefix).with_key_lookup(lookup)
    }

    /// Convenience constructor for issuer-claim resolution.
    pub fn issuer_claim(extractor: Arc<dyn TenantClaimExtractor>) -> Self {
        Self::new(TenancyMode::IssuerClaim).with_claim_extractor(extractor)
    }

    pub fn with_fail_closed_on_unknown_host(mut self, fail_closed: bool) -> Self {
        self.fail_closed_on_unknown_host = fail_closed;
        self
    }

    pub fn with_issuer_claim(mut self, claim: impl Into<String>) -> Self {
        self.issuer_claim = claim.into();
        self
    }

    pub fn with_skip_paths(mut self, skip_paths: Vec<String>) -> Self {
        self.skip_paths = skip_paths;
        self
    }

    pub fn with_host_lookup(mut self, lookup: Arc<dyn TenantHostLookup>) -> Self {
        self.host_lookup = Some(lookup);
        self
    }

    pub fn with_key_lookup(mut self, lookup: Arc<dyn TenantKeyLookup>) -> Self {
        self.key_lookup = Some(lookup);
        self
    }

    pub fn with_claim_extractor(mut self, extractor: Arc<dyn TenantClaimExtractor>) -> Self {
        self.claim_extractor = Some(extractor);
        self
    }

    /// Returns `true` if `path` matches one of [`Self::skip_paths`].
    pub fn should_skip(&self, path: &str) -> bool {
        let normalized = if path.len() > 1 {
            path.trim_end_matches('/')
        } else {
            path
        };
        self.skip_paths.iter().any(|skip| {
            let s = if skip.len() > 1 {
                skip.trim_end_matches('/')
            } else {
                skip.as_str()
            };
            s == normalized
        })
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

    use super::TenantContext;

    tokio::task_local! {
        static CURRENT_TENANT: TenantContext;
    }

    /// Runs `fut` with `tenant` bound to the current Tokio task-local slot.
    pub async fn scope_tenant<F>(tenant: TenantContext, fut: F) -> F::Output
    where
        F: Future,
    {
        CURRENT_TENANT.scope(tenant, fut).await
    }

    /// Returns a clone of the active task-local [`TenantContext`], if any.
    pub fn current_tenant() -> Option<TenantContext> {
        CURRENT_TENANT.try_with(Clone::clone).ok()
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
pub use task_scope::{current_tenant, scope_tenant};

#[cfg(feature = "server")]
mod middleware {
    use std::future::Future;
    use std::pin::Pin;
    use std::sync::Arc;
    use std::task::{Context, Poll};

    use axum::extract::Request;
    use axum::response::Response;
    use http::header::HOST;
    use tower_layer::Layer;
    use tower_service::Service;

    use super::{
        extract_path_prefix, normalize_host, scope_tenant, TenancyMode, TenantContext, TenantError,
        TenantResolutionConfig,
    };
    use crate::response::error_response;
    use crate::ApiError;

    /// Tower [`Layer`] installing [`TenantMiddleware`] ahead of auth, route
    /// dispatch, rate limiting, and MCP handling.
    #[derive(Clone, Debug)]
    pub struct TenantLayer {
        config: Arc<TenantResolutionConfig>,
    }

    impl TenantLayer {
        /// Creates a new tenant-resolution layer from `config`.
        pub fn new(config: TenantResolutionConfig) -> Self {
            Self {
                config: Arc::new(config),
            }
        }
    }

    impl<S> Layer<S> for TenantLayer {
        type Service = TenantMiddleware<S>;

        fn layer(&self, inner: S) -> Self::Service {
            TenantMiddleware {
                inner,
                config: Arc::clone(&self.config),
            }
        }
    }

    /// Axum/Tower middleware resolving the incoming request's [`TenantContext`]
    /// and inserting it into request extensions (and the task-local slot).
    #[derive(Clone, Debug)]
    pub struct TenantMiddleware<S> {
        inner: S,
        config: Arc<TenantResolutionConfig>,
    }

    impl TenantMiddleware<()> {
        /// Builds a [`TenantLayer`] for `Router::layer(...)`.
        pub fn layer(config: TenantResolutionConfig) -> TenantLayer {
            TenantLayer::new(config)
        }
    }

    /// Builds a [`TenantLayer`] for `Router::layer(...)`.
    pub fn tenant_layer(config: TenantResolutionConfig) -> TenantLayer {
        TenantLayer::new(config)
    }

    fn uniform_not_found() -> Response {
        error_response(ApiError::not_found("Not found"))
    }

    fn lookup_internal_error(err: &TenantError) -> Response {
        tracing::error!(error = %err, "tenant resolution failed");
        error_response(ApiError::internal("An unexpected error occurred"))
    }

    enum ResolveOutcome {
        Resolved(TenantContext),
        Unknown,
        Error(TenantError),
    }

    async fn resolve_parts(
        config: &TenantResolutionConfig,
        parts: &http::request::Parts,
    ) -> ResolveOutcome {
        match config.mode {
            TenancyMode::Host => {
                let raw_host = match parts.headers.get(HOST) {
                    Some(v) => match v.to_str() {
                        Ok(s) => s.to_owned(),
                        Err(_) => return ResolveOutcome::Unknown,
                    },
                    None => match parts.uri.authority() {
                        Some(auth) => auth.as_str().to_owned(),
                        None => return ResolveOutcome::Unknown,
                    },
                };
                let normalized = match normalize_host(&raw_host) {
                    Ok(h) => h,
                    Err(_) => return ResolveOutcome::Unknown,
                };
                let Some(lookup) = config.host_lookup.as_ref() else {
                    return ResolveOutcome::Unknown;
                };
                match lookup.resolve_host(&normalized).await {
                    Ok(Some(id)) => {
                        match TenantContext::from_middleware(
                            id,
                            super::ResolvedFrom::Host,
                            Some(normalized),
                        ) {
                            Ok(tc) => ResolveOutcome::Resolved(tc),
                            Err(err) => ResolveOutcome::Error(err),
                        }
                    }
                    Ok(None) => ResolveOutcome::Unknown,
                    Err(err) => ResolveOutcome::Error(err),
                }
            }
            TenancyMode::PathPrefix => {
                let Some(segment) = extract_path_prefix(parts.uri.path()) else {
                    return ResolveOutcome::Unknown;
                };
                if super::check_tenant_id(segment).is_err() {
                    return ResolveOutcome::Unknown;
                }
                let Some(lookup) = config.key_lookup.as_ref() else {
                    return ResolveOutcome::Unknown;
                };
                match lookup.resolve_key(segment).await {
                    Ok(Some(id)) => {
                        match TenantContext::from_middleware(
                            id,
                            super::ResolvedFrom::PathPrefix,
                            None,
                        ) {
                            Ok(tc) => ResolveOutcome::Resolved(tc),
                            Err(err) => ResolveOutcome::Error(err),
                        }
                    }
                    Ok(None) => ResolveOutcome::Unknown,
                    Err(err) => ResolveOutcome::Error(err),
                }
            }
            TenancyMode::IssuerClaim => {
                let Some(extractor) = config.claim_extractor.as_ref() else {
                    return ResolveOutcome::Unknown;
                };
                match extractor
                    .extract_claim(&parts.headers, &config.issuer_claim)
                    .await
                {
                    Ok(Some(id)) => {
                        match TenantContext::from_middleware(
                            id,
                            super::ResolvedFrom::IssuerClaim,
                            None,
                        ) {
                            Ok(tc) => ResolveOutcome::Resolved(tc),
                            Err(err) => ResolveOutcome::Error(err),
                        }
                    }
                    Ok(None) => ResolveOutcome::Unknown,
                    Err(err) => ResolveOutcome::Error(err),
                }
            }
        }
    }

    impl<S> Service<Request> for TenantMiddleware<S>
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
            let config = Arc::clone(&self.config);
            let mut inner = self.inner.clone();
            Box::pin(async move {
                if config.should_skip(req.uri().path()) {
                    return inner.call(req).await;
                }

                let (mut parts, body) = req.into_parts();
                let mut seam = crate::conformance::arm_seam("tenant_resolve");
                let raw_host = parts
                    .headers
                    .get(HOST)
                    .and_then(|v| v.to_str().ok())
                    .and_then(|h| normalize_host(h).ok())
                    .unwrap_or_default();
                let host_label = crate::conformance::hash_label(&raw_host);
                let outcome = resolve_parts(&config, &parts).await;
                match outcome {
                    ResolveOutcome::Resolved(tc) => {
                        crate::conformance::set_resolved_tenant(tc.tenant_id());
                        seam.record(crate::conformance::TraceAction::TenantResolve {
                            bound_host_label: host_label,
                            claimed_tenant: None,
                            resolved_tenant: tc.tenant_id().to_owned(),
                            verdict: crate::conformance::VERDICT_ALLOW.to_owned(),
                        });
                        drop(seam);
                        parts.extensions.insert(tc.clone());
                        let req = Request::from_parts(parts, body);
                        scope_tenant(tc, inner.call(req)).await
                    }
                    ResolveOutcome::Unknown => {
                        seam.record(crate::conformance::TraceAction::TenantResolve {
                            bound_host_label: host_label,
                            claimed_tenant: None,
                            resolved_tenant: String::new(),
                            verdict: crate::conformance::VERDICT_DENY.to_owned(),
                        });
                        drop(seam);
                        if config.fail_closed_on_unknown_host {
                            Ok(uniform_not_found())
                        } else {
                            let req = Request::from_parts(parts, body);
                            inner.call(req).await
                        }
                    }
                    ResolveOutcome::Error(err) => {
                        seam.record(crate::conformance::TraceAction::TenantResolve {
                            bound_host_label: host_label,
                            claimed_tenant: None,
                            resolved_tenant: String::new(),
                            verdict: crate::conformance::VERDICT_DENY.to_owned(),
                        });
                        drop(seam);
                        Ok(lookup_internal_error(&err))
                    }
                }
            })
        }
    }
}

#[cfg(feature = "server")]
pub use middleware::{tenant_layer, TenantLayer, TenantMiddleware};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn check_tenant_id_accepts_valid_ids_and_rejects_bad_ones() {
        assert!(check_tenant_id("tenant-1").is_ok());
        assert!(check_tenant_id("123e4567-e89b-12d3-a456-426614174000").is_ok());
        assert!(check_tenant_id("a".repeat(MAX_TENANT_ID_BYTES).as_str()).is_ok());

        assert!(matches!(check_tenant_id(""), Err(TenantError::Empty)));
        assert!(matches!(
            check_tenant_id(&"a".repeat(MAX_TENANT_ID_BYTES + 1)),
            Err(TenantError::TooLong { .. })
        ));
        for bad in [
            "a/b", "a\\b", "..", "a..b", "a:b", "a*b", "a?b", "a[0]", "a]b", "a@b", "a b", "a\tb",
            "a\nb", "a\0b", "a\x1fb", "a\x7fb",
        ] {
            assert!(check_tenant_id(bad).is_err(), "should reject {bad:?}");
        }
    }

    #[test]
    fn normalize_host_lowercases_strips_port_and_rejects_malformed() {
        assert_eq!(
            normalize_host("Acme.Example.COM:8443").unwrap(),
            "acme.example.com"
        );
        assert_eq!(
            normalize_host("Acme.Example.COM.:8443").unwrap(),
            "acme.example.com"
        );
        assert_eq!(normalize_host("localhost:3000").unwrap(), "localhost");
        assert_eq!(normalize_host("[::1]:8080").unwrap(), "[::1]");
        assert_eq!(normalize_host("[::1]").unwrap(), "[::1]");
        for bad in [
            "",
            "acme.example.com:0",
            "acme.example.com:99999",
            "acme.example.com:abc",
            "acme.example.com:",
            ":8080",
            "acme.example.com/path",
            "user@acme.example.com",
            "acme..example.com",
            ".acme.example.com",
            "acme example.com",
            "acme.example.com\r\n",
            "[::1",
        ] {
            assert!(normalize_host(bad).is_err(), "should reject {bad:?}");
        }
    }

    #[test]
    fn restore_for_worker_and_for_test_set_resolved_from() {
        let worker = TenantContext::restore_for_worker("ws-1").unwrap();
        assert_eq!(worker.tenant_id(), "ws-1");
        assert_eq!(worker.resolved_from(), ResolvedFrom::Worker);
        assert_eq!(worker.host(), None);

        let fixture = TenantContext::for_test("ws-2", Some("ws2.example.com".to_owned()));
        assert_eq!(fixture.tenant_id(), "ws-2");
        assert_eq!(fixture.resolved_from(), ResolvedFrom::Test);
        assert_eq!(fixture.host(), Some("ws2.example.com"));
    }
}
