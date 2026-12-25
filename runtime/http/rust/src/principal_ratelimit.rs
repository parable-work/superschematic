//! A `@rateLimit({ key: 'principal' })` route's limit (D131): at most a
//! number of requests per minute for each principal the route's permission
//! check admitted, counted in a store every replica shares. It runs after
//! the permission check, so the principal is the caller's. A request with no
//! principal is refused 400 rather than counted under an empty key, and a
//! store failure refuses the request 503: the limit exists to cap spend, so
//! it fails closed. Past the limit the route answers 429 with `Retry-After`
//! in whole seconds, at least 1.

use crate::response::error_bytes_response;
use crate::{ApiError, CredentialKind, Principal};
use async_trait::async_trait;
#[cfg(feature = "server")]
use axum::extract::Request;
#[cfg(feature = "server")]
use axum::middleware::Next;
#[cfg(feature = "server")]
use axum::response::Response;
use bytes::Bytes;
use http::header::RETRY_AFTER;
use http::StatusCode;
#[cfg(feature = "server")]
use std::sync::Arc;
use std::time::Duration;

/// A [`PrincipalRateLimitStore`]'s answer for one request.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct RateLimitDecision {
    /// Whether the request fits in the current window.
    pub allowed: bool,
    /// How long until the window that refused the request ends; meaningful
    /// only when `allowed` is false.
    pub retry_after: Duration,
}

/// Holds the counters behind the routes whose `@rateLimit` counts per
/// principal. The service supplies one, so the counter lives wherever it
/// keeps shared state. `take` counts the request and decides in one atomic
/// step, so replicas sharing the store share one count.
#[async_trait]
pub trait PrincipalRateLimitStore: Send + Sync {
    /// Counts one request for `bucket` and `principal` in the window that
    /// contains now, and reports whether that count is within `limit`. An
    /// error is a store failure, which the route answers 503.
    async fn take(
        &self,
        bucket: &str,
        principal: &str,
        limit: u32,
        window: Duration,
    ) -> Result<RateLimitDecision, Box<dyn std::error::Error + Send + Sync>>;
}

/// Evaluates a per-principal rate limit for a direct request without axum.
/// Returns `Some(response)` when refused (400 missing principal, 429 limit
/// exceeded with `Retry-After`, or 503 store failure), or `None` when allowed.
///
/// It does not know the request's address, so everyone who holds one share
/// link has one count: [`check_principal_rate_limit_of`] takes the request.
pub async fn check_principal_rate_limit(
    store: &dyn PrincipalRateLimitStore,
    bucket: &str,
    requests_per_minute: u32,
    principal: Option<&Principal>,
) -> Option<http::Response<Bytes>> {
    limit_principal(store, bucket, requests_per_minute, principal, None).await
}

/// [`check_principal_rate_limit`] of a request whose extensions tell the
/// client's address, which the count of a share link with nobody signed in
/// is kept by too (#1360): everyone who holds the link is one caller, and one
/// of them would otherwise use up the others' requests.
pub async fn check_principal_rate_limit_of(
    store: &dyn PrincipalRateLimitStore,
    bucket: &str,
    requests_per_minute: u32,
    principal: Option<&Principal>,
    extensions: &http::Extensions,
) -> Option<http::Response<Bytes>> {
    limit_principal(
        store,
        bucket,
        requests_per_minute,
        principal,
        Some(extensions),
    )
    .await
}

async fn limit_principal(
    store: &dyn PrincipalRateLimitStore,
    bucket: &str,
    requests_per_minute: u32,
    principal: Option<&Principal>,
    extensions: Option<&http::Extensions>,
) -> Option<http::Response<Bytes>> {
    let key = principal.and_then(|principal| {
        if let Some(credential) = &principal.credential {
            if credential.kind == CredentialKind::ApiKey && !credential.id.is_empty() {
                return Some(format!("key:{}", credential.id));
            }
        }
        if principal.subject.is_empty() {
            None
        } else if let (true, Some(extensions)) = (principal.is_link(), extensions) {
            Some(format!(
                "link:{}:{}",
                principal.subject,
                crate::client_key(extensions)
            ))
        } else {
            Some(principal.subject.clone())
        }
    });
    let Some(key) = key else {
        return Some(error_bytes_response(ApiError::new(
            StatusCode::BAD_REQUEST,
            "rate_limit_principal_missing",
            "This operation is limited per principal and the request names none",
        )));
    };
    let window = Duration::from_secs(60);
    match store.take(bucket, &key, requests_per_minute, window).await {
        Err(err) => {
            tracing::error!(bucket = %bucket, error = %err, "principal rate limit store failed");
            Some(error_bytes_response(ApiError::new(
                StatusCode::SERVICE_UNAVAILABLE,
                "rate_limit_unavailable",
                "Rate limit check is unavailable; try again shortly",
            )))
        }
        Ok(decision) if !decision.allowed => {
            let mut response = error_bytes_response(ApiError::too_many_requests(format!(
                "This principal exceeded {requests_per_minute} requests per minute"
            )));
            response.headers_mut().insert(
                RETRY_AFTER,
                retry_after_seconds(decision.retry_after).into(),
            );
            Some(response)
        }
        Ok(_) => None,
    }
}

/// One route's principal limit: its store, its bucket (the route's method
/// and path) and its requests per minute.
#[cfg(feature = "server")]
#[derive(Clone)]
pub(crate) struct PrincipalLimit {
    pub(crate) store: Arc<dyn PrincipalRateLimitStore>,
    pub(crate) bucket: Arc<str>,
    pub(crate) requests_per_minute: u32,
}

#[cfg(feature = "server")]
impl PrincipalLimit {
    pub(crate) async fn run(self, request: Request, next: Next) -> Response {
        let principal = request.extensions().get::<Principal>();
        if let Some(response) = check_principal_rate_limit_of(
            self.store.as_ref(),
            &self.bucket,
            self.requests_per_minute,
            principal,
            request.extensions(),
        )
        .await
        {
            return response.map(axum::body::Body::from);
        }
        next.run(request).await
    }
}

/// Whole seconds, rounded up, and never 0, which a client would read as
/// "retry now".
fn retry_after_seconds(retry_after: Duration) -> u64 {
    let seconds = retry_after.as_secs() + u64::from(retry_after.subsec_nanos() > 0);
    seconds.max(1)
}
