//! A route's traffic controls and permission check, as the Go router's
//! route middlewares and the TypeScript runtime's `mountOperation` apply
//! them. A request meets them in this order, the cheap refusals first:
//!
//! 1. `@rateLimit`: 429 `too_many_requests` with `Retry-After`. A
//!    generated router takes the route's limiter from its options'
//!    [`crate::RateLimits`], so every router and surface that shares the
//!    registry counts a client against the operation's one budget (D44,
//!    amended).
//! 2. `@bodyLimit`: 413 `payload_too_large`, before the body is read when
//!    `Content-Length` declares it too large, and once it passes the limit
//!    otherwise.
//! 3. The service step (D37), on every route of a server with a
//!    [`ServiceAuthenticator`]: a service credential that does not verify is
//!    401 `service_unauthorized`, an identity that is no caller 403
//!    `service_forbidden`. Then the route's rule: `@requireService` refuses
//!    a request without a caller (401 `service_unauthorized`) or with one
//!    its `from` does not list (403 `service_forbidden`); `@allowService`
//!    admits a listed caller and skips step 4. The caller reaches the
//!    handler as a [`ServiceCaller`] request extension. An in-process call
//!    meets the same rule through `OperationInfo::admit_service` (D37,
//!    amended).
//! 4. The permission check of a route that needs an end user (`@auth`,
//!    `@requirePermission`, `@requireOwnership`, an `Authenticated` set):
//!    401 `unauthorized` without a caller, 403 `forbidden` when the
//!    caller's permissions cover none of the route's. The caller reaches
//!    the handler as a [`Principal`] request extension.
//! 5. A `@rateLimit` that counts per principal (D131), after the
//!    permission check whose caller it counts: 400
//!    `rate_limit_principal_missing` without one, 503
//!    `rate_limit_unavailable` when its store fails, 429
//!    `too_many_requests` with `Retry-After` past the limit.
//! 6. `@idempotent` (D140), after the permission check whose caller its
//!    key belongs to and around the timeout, whose 504 stores nothing: a
//!    repeat under a key is answered what the first request was
//!    ([`crate::idempotency`]).
//! 7. `@timeout`, around the handler and its extractors: 504
//!    `gateway_timeout`, and the handler's future is dropped.
//!
//! A webhook verifier (`@hmacVerified`) runs before all of them; the
//! generated `webhook_verified` wraps a route [`RouteControls::apply`]
//! returned. Each refusal is the problem of [`error_response`].

use crate::idempotency::{self, Idempotent};
use crate::principal_ratelimit::PrincipalLimit;
use crate::service_auth::service_step;
use crate::{
    error_response, ApiError, Authenticator, Principal, PrincipalRateLimitStore, RateLimiter,
    ServiceAuthenticator, ServiceCaller, ServiceMode,
};
use axum::body::Body;
use axum::extract::{DefaultBodyLimit, Request};
use axum::middleware::{from_fn, Next};
use axum::response::{IntoResponse, Response};
use axum::routing::MethodRouter;
use http::header::{CONTENT_LENGTH, RETRY_AFTER};
use http::request::Parts;
use std::sync::Arc;
use std::time::Duration;

const MEBIBYTE: usize = 1024 * 1024;

/// The most of a body axum's extractors read when the route sets no
/// `@bodyLimit`: what the idempotency step reads of one, too.
const DEFAULT_BODY_LIMIT: usize = 2 * MEBIBYTE;

/// The controls of one route, applied with [`RouteControls::apply`]. The
/// generated `build_router` builds one for each route that declares any; a
/// service adds the controls of a `@manualRouteRegistration` route it
/// mounts itself the same way, as `build_router`'s doc lists them.
#[derive(Clone, Default)]
pub struct RouteControls {
    rate_limit: Option<Arc<RateLimiter>>,
    body_limit: Option<usize>,
    service: Option<ServiceStep>,
    authorization: Option<Authorization>,
    /// The authenticator that resolves a share link on a public route
    /// (#1360).
    link: Option<Arc<dyn Authenticator>>,
    principal_limit: Option<PrincipalLimit>,
    idempotent: Option<Idempotent>,
    timeout: Option<Duration>,
    /// The operation the route serves, which its authenticator is told of
    /// each call of (D156, `Authenticator::called`).
    operation: Option<Arc<str>>,
    /// The route is served with no transport under it (D116): its rate
    /// limit, body limit and timeout are its host's.
    hostless: bool,
}

#[derive(Clone)]
struct Authorization {
    authenticator: Arc<dyn Authenticator>,
    permissions: Arc<[String]>,
    /// Whether a share link with nobody signed in passes (#1360).
    links: bool,
}

#[derive(Clone)]
struct ServiceStep {
    authenticator: Arc<dyn ServiceAuthenticator>,
    rule: Option<ServiceRule>,
}

#[derive(Clone)]
struct ServiceRule {
    mode: ServiceMode,
    from: Arc<[String]>,
}

impl RouteControls {
    pub fn new() -> Self {
        Self::default()
    }

    /// The controls of a route of a router that serves with a transport
    /// under it, or with none ([`crate::RouterOptions::transport`]). With
    /// none, a request arrives whole from a host that counts, limits and
    /// times it itself, so the route's rate limit, body limit and timeout
    /// are left to it (D116), and its service step and its permission
    /// check hold as they do under a transport.
    pub fn under(transport: bool) -> Self {
        Self {
            hostless: !transport,
            ..Self::default()
        }
    }

    /// `@rateLimit({ requestsPerMinute })`: a limiter of this route's own,
    /// for a manual route the service mounts itself. A generated router
    /// takes the operation's limiter from a registry instead
    /// ([`RouteControls::rate_limiter`]).
    #[must_use]
    pub fn rate_limit(mut self, requests_per_minute: u32) -> Self {
        self.rate_limit = Some(Arc::new(RateLimiter::per_minute(requests_per_minute)));
        self
    }

    /// The route's `@rateLimit` as its operation's limiter in a shared
    /// registry ([`crate::RateLimits::of`]), so every route and surface
    /// holding the same limiter counts a client against one budget (D44,
    /// amended). `None` leaves the route without a rate limit, or with the
    /// one it has.
    #[must_use]
    pub fn rate_limiter(mut self, limiter: Option<Arc<RateLimiter>>) -> Self {
        if limiter.is_some() {
            self.rate_limit = limiter;
        }
        self
    }

    /// `@bodyLimit({ megabytes })`, in mebibytes as the Go and TypeScript
    /// servers count them. It replaces axum's default 2 MB limit on the
    /// route's body extractor.
    #[must_use]
    pub fn body_limit_megabytes(self, megabytes: usize) -> Self {
        self.body_limit_bytes(megabytes.saturating_mul(MEBIBYTE))
    }

    #[must_use]
    pub fn body_limit_bytes(mut self, bytes: usize) -> Self {
        self.body_limit = Some(bytes);
        self
    }

    /// The route needs a caller that `authenticator` establishes, holding
    /// one of `permissions` when there are any.
    #[must_use]
    pub fn authorize(
        mut self,
        authenticator: Arc<dyn Authenticator>,
        permissions: &[&str],
    ) -> Self {
        self.authorization = Some(Authorization {
            authenticator,
            permissions: permissions.iter().map(ToString::to_string).collect(),
            links: false,
        });
        self
    }

    /// The route is open to share links (#1360): beside
    /// [`RouteControls::authorize`], a link with nobody signed in passes,
    /// which any other route answers 401 as a caller of no credential.
    #[must_use]
    pub fn open_to_links(mut self) -> Self {
        if let Some(authorization) = &mut self.authorization {
            authorization.links = true;
        }
        self
    }

    /// The route is public, and `authenticator` resolves the share link a
    /// request carries (#1360): the handler then has a caller, and a link
    /// that has ended refuses the request. A request without one has no
    /// caller, as ever.
    #[must_use]
    pub fn resolve_link(mut self, authenticator: Arc<dyn Authenticator>) -> Self {
        self.link = Some(authenticator);
        self
    }

    /// The operation the route serves, by its name: the route's
    /// authenticator is told of each call once its caller is established,
    /// before its permissions are checked (D156,
    /// [`Authenticator::called`]), which records it in the access log.
    #[must_use]
    pub fn operation(mut self, name: &str) -> Self {
        self.operation = Some(Arc::from(name));
        self
    }

    /// `@requireService({ from })`: only a service caller that
    /// `authenticator` verifies, and that serves one of the APIs in `from`
    /// when it lists any. With [`RouteControls::authorize`], the caller must
    /// also forward an end user who meets the route's user clause.
    #[must_use]
    pub fn require_service(
        self,
        authenticator: Arc<dyn ServiceAuthenticator>,
        from: &[&str],
    ) -> Self {
        self.service_rule(authenticator, ServiceMode::Require, from)
    }

    /// `@allowService({ from })`, beside [`RouteControls::authorize`]: a
    /// service caller that `authenticator` verifies and `from` lists (any,
    /// when it is empty) is admitted with no end user, and the permission
    /// check is skipped; any other request goes on to the permission check.
    /// Without `authorize`, the route reads as `require_service`, as the
    /// schema reads `@allowService` without a user clause.
    #[must_use]
    pub fn allow_service(
        self,
        authenticator: Arc<dyn ServiceAuthenticator>,
        from: &[&str],
    ) -> Self {
        self.service_rule(authenticator, ServiceMode::Allow, from)
    }

    /// A route with no service rule, on a server with a service
    /// authenticator: a service credential, when the request carries one,
    /// is verified and its caller put on the request, so the handler can
    /// tell a delegated call from a direct one. A request without one goes
    /// on as before.
    #[must_use]
    pub fn identify_service(mut self, authenticator: Arc<dyn ServiceAuthenticator>) -> Self {
        self.service = Some(ServiceStep {
            authenticator,
            rule: None,
        });
        self
    }

    fn service_rule(
        mut self,
        authenticator: Arc<dyn ServiceAuthenticator>,
        mode: ServiceMode,
        from: &[&str],
    ) -> Self {
        self.service = Some(ServiceStep {
            authenticator,
            rule: Some(ServiceRule {
                mode,
                from: from.iter().map(ToString::to_string).collect(),
            }),
        });
        self
    }

    /// `@rateLimit({ requestsPerMinute, key: 'principal' })` (D131): at
    /// most `requests_per_minute` requests a minute for each principal the
    /// permission check admits, counted in `store` under `bucket`, the
    /// route's method and path. It runs after the permission check, and
    /// under a host too: the host counts clients, not principals.
    #[must_use]
    pub fn principal_rate_limit(
        mut self,
        store: Arc<dyn PrincipalRateLimitStore>,
        bucket: &str,
        requests_per_minute: u32,
    ) -> Self {
        self.principal_limit = Some(PrincipalLimit {
            store,
            bucket: bucket.into(),
            requests_per_minute,
        });
        self
    }

    /// `@idempotent({ ttl, required })` (D140): the route keeps the key a
    /// request sends in `store`, for the operation `operation`
    /// (`<namespace>.<name>`), for `ttl_seconds` and at least the route's
    /// time limit, its `@timeout` or 60 seconds; with `required`, a request
    /// without one is refused 400. It runs after the permission check and
    /// around the timeout, under a host too: the host keeps no keys.
    #[must_use]
    pub fn idempotent(
        mut self,
        store: Arc<dyn idempotency::Store>,
        operation: &str,
        ttl_seconds: u64,
        required: bool,
    ) -> Self {
        let ttl = if ttl_seconds == 0 {
            idempotency::DEFAULT_TTL
        } else {
            Duration::from_secs(ttl_seconds)
        };
        self.idempotent = Some(Idempotent {
            store,
            operation: operation.into(),
            ttl,
            required,
            read_only: false,
        });
        self
    }

    /// Read-only `@idempotent` check for route checks (D98, #594): validates
    /// the key and peeks `store` without inserting or taking over a row,
    /// returning cached replays with `Idempotent-Replay: true` or refusing
    /// mismatched/in-flight/missing keys before confirmation.
    #[must_use]
    pub fn idempotent_check(
        mut self,
        store: Arc<dyn idempotency::Store>,
        operation: &str,
        ttl_seconds: u64,
        required: bool,
    ) -> Self {
        let ttl = if ttl_seconds == 0 {
            idempotency::DEFAULT_TTL
        } else {
            Duration::from_secs(ttl_seconds)
        };
        self.idempotent = Some(Idempotent {
            store,
            operation: operation.into(),
            ttl,
            required,
            read_only: true,
        });
        self
    }

    /// The same route's read-only confirmation check (D98). Check the
    /// caller, body and idempotency key as usual, without consuming either
    /// rate budget or reserving the key before the person confirms.
    #[must_use]
    pub fn for_check(mut self) -> Self {
        self.rate_limit = None;
        self.principal_limit = None;
        if let Some(idempotent) = &mut self.idempotent {
            idempotent.read_only = true;
        }
        self
    }

    /// `@timeout({ seconds })`.
    #[must_use]
    pub fn timeout_seconds(mut self, seconds: u64) -> Self {
        self.timeout = Some(Duration::from_secs(seconds));
        self
    }

    /// Adds the controls to `route` with `route_layer`, so they run only
    /// for a request the route matches, before its handler's extractors.
    pub fn apply<S>(self, route: MethodRouter<S>) -> MethodRouter<S>
    where
        S: Clone + Send + Sync + 'static,
    {
        // route_layer runs the layer added last first, so the controls are
        // added innermost first.
        let mut route = route;
        if let Some(timeout) = self.timeout.filter(|_| !self.hostless) {
            route = route.route_layer(from_fn(move |request: Request, next: Next| {
                time_out(timeout, request, next)
            }));
        }
        if let Some(idempotent) = self.idempotent {
            // A running row holds its key for the route's time limit, which
            // a host keeps under no transport, as long as the route's
            // timeout says.
            let in_flight = self.timeout.unwrap_or(idempotency::DEFAULT_IN_FLIGHT);
            let body_limit = match (self.hostless, self.body_limit) {
                (true, _) => usize::MAX,
                (false, limit) => limit.unwrap_or(DEFAULT_BODY_LIMIT),
            };
            route = route.route_layer(from_fn(move |request: Request, next: Next| {
                idempotent.clone().run(in_flight, body_limit, request, next)
            }));
        }
        if let Some(limit) = self.principal_limit {
            route = route.route_layer(from_fn(move |request: Request, next: Next| {
                limit.clone().run(request, next)
            }));
        }
        if self.service.is_some() || self.authorization.is_some() || self.link.is_some() {
            let gate = Gate {
                service: self.service,
                authorization: self.authorization,
                link: self.link,
                operation: self.operation,
            };
            route = route.route_layer(from_fn(move |request: Request, next: Next| {
                gate.clone().run(request, next)
            }));
        }
        if let Some(limit) = self.body_limit.filter(|_| !self.hostless) {
            route = route
                .route_layer(DefaultBodyLimit::max(limit))
                .route_layer(from_fn(move |request: Request, next: Next| {
                    limit_body(limit, request, next)
                }));
        }
        if let Some(limiter) = self.rate_limit.filter(|_| !self.hostless) {
            route = route.route_layer(from_fn(move |request: Request, next: Next| {
                admit(Arc::clone(&limiter), request, next)
            }));
        }
        route
    }
}

async fn admit(limiter: Arc<RateLimiter>, request: Request, next: Next) -> Response {
    match limiter
        .admit(&crate::client_key(request.extensions()))
        .await
    {
        Ok(()) => next.run(request).await,
        Err(retry_after) => {
            let mut response =
                error_response(ApiError::too_many_requests("Too Many Requests")).into_response();
            response
                .headers_mut()
                .insert(RETRY_AFTER, retry_after.into());
            response
        }
    }
}

async fn limit_body(limit: usize, request: Request, next: Next) -> Response {
    let declared = request
        .headers()
        .get(CONTENT_LENGTH)
        .and_then(|value| value.to_str().ok())
        .and_then(|value| value.parse::<u64>().ok());
    if declared.is_some_and(|length| length > limit as u64) {
        return too_large();
    }
    let (parts, body) = request.into_parts();
    match axum::body::to_bytes(body, limit).await {
        Ok(bytes) => {
            next.run(Request::from_parts(parts, Body::from(bytes)))
                .await
        }
        Err(err) if is_length_limit(&err) => too_large(),
        Err(_) => error_response(ApiError::bad_request("The request body could not be read"))
            .into_response(),
    }
}

pub(crate) fn is_length_limit(err: &axum::Error) -> bool {
    let mut source: Option<&(dyn std::error::Error + 'static)> = Some(err);
    while let Some(current) = source {
        if current.is::<http_body_util::LengthLimitError>() {
            return true;
        }
        source = current.source();
    }
    false
}

pub(crate) fn too_large() -> Response {
    error_response(ApiError::payload_too_large(
        "Request body exceeds the accepted size",
    ))
    .into_response()
}

/// The service step, then the end-user step, as one layer: a listed caller
/// on an `@allowService` route skips the end-user step.
#[derive(Clone)]
struct Gate {
    service: Option<ServiceStep>,
    authorization: Option<Authorization>,
    link: Option<Arc<dyn Authenticator>>,
    operation: Option<Arc<str>>,
}

impl Gate {
    async fn run(self, request: Request, next: Next) -> Response {
        let (mut parts, body) = request.into_parts();
        let route = format!("{} {}", parts.method, parts.uri.path());
        crate::conformance::set_route(&route, self.operation.as_deref());
        let mut admitted = false;
        if let Some(step) = &self.service {
            let caller = match step.authenticator.authenticate(&parts).await {
                Ok(caller) => caller,
                Err(err) => return error_response(err).into_response(),
            };
            if let Some(rule) = &step.rule {
                match rule.admit(caller.as_ref(), self.authorization.is_some()) {
                    Ok(listed) => {
                        admitted = listed;
                        if listed {
                            let mut seam = crate::conformance::arm_seam("auth_gate");
                            if let Some(ref c) = caller {
                                crate::conformance::set_actor(Some(&c.subject), "service", None);
                            }
                            crate::conformance::set_auth_verdict(
                                crate::conformance::AUTH_VERDICT_ALLOW,
                            );
                            seam.record(crate::conformance::TraceAction::AuthCheck {
                                route: route.clone(),
                                operation: self.operation.as_deref().map(str::to_owned),
                                required_permissions: Vec::new(),
                                granted_permissions: None,
                                verdict: crate::conformance::VERDICT_ALLOW.to_owned(),
                            });
                        }
                    }
                    Err(err) => {
                        let mut seam = crate::conformance::arm_seam("auth_gate");
                        crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                        seam.record(crate::conformance::TraceAction::AuthCheck {
                            route: route.clone(),
                            operation: self.operation.as_deref().map(str::to_owned),
                            required_permissions: Vec::new(),
                            granted_permissions: None,
                            verdict: crate::conformance::VERDICT_DENY.to_owned(),
                        });
                        return error_response(err).into_response();
                    }
                }
            }
            if let Some(caller) = caller {
                parts.extensions.insert(caller);
            }
        }
        if let (Some(authorization), false) = (&self.authorization, admitted) {
            let mut seam = crate::conformance::arm_seam("auth_gate");
            match authorization
                .principal(&parts, self.operation.as_deref(), &route, &mut seam)
                .await
            {
                Ok(principal) => {
                    parts.extensions.insert(principal);
                }
                Err(err) => return error_response(err).into_response(),
            }
        } else if let (Some(authenticator), None) = (&self.link, &self.authorization) {
            match crate::auth::caller_of_public_request(authenticator.as_ref(), &parts).await {
                Ok(Some(principal)) => {
                    parts.extensions.insert(principal);
                }
                Ok(None) => {}
                Err(err) => return error_response(err).into_response(),
            }
        }
        next.run(Request::from_parts(parts, body)).await
    }
}

impl ServiceRule {
    /// Whether the rule admits the request on the caller alone (`Ok(true)`:
    /// skip the end-user step), sends it on to the end-user step
    /// (`Ok(false)`), or refuses it: the runtime's one service rule, which
    /// an in-process call's `OperationInfo::admit_service` applies too.
    fn admit(
        &self,
        caller: Option<&ServiceCaller>,
        has_user_clause: bool,
    ) -> Result<bool, ApiError> {
        service_step(self.mode, &self.from, caller, has_user_clause)
    }
}

impl Authorization {
    /// The end user, holding one of the route's permissions.
    /// The authenticator is told of the call of `operation` once the
    /// caller is established, before the permission check (D156).
    async fn principal(
        &self,
        parts: &Parts,
        operation: Option<&str>,
        route: &str,
        seam: &mut crate::conformance::SeamGuard,
    ) -> Result<Principal, ApiError> {
        let required = self.permissions.to_vec();
        let principal = match crate::auth::caller_of_request(self.authenticator.as_ref(), parts)
            .await
        {
            Ok(principal) => principal,
            Err(err) => {
                crate::conformance::set_actor(None, crate::conformance::ACTOR_KIND_ANONYMOUS, None);
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route: route.to_owned(),
                    operation: operation.map(str::to_owned),
                    required_permissions: required,
                    granted_permissions: None,
                    verdict: crate::conformance::VERDICT_DENY.to_owned(),
                });
                return Err(err);
            }
        };
        if let Some(ref p) = principal {
            crate::conformance::set_actor(
                Some(&p.subject),
                p.kind.as_str(),
                p.acting_for.as_ref().map(|a| a.subject.as_str()),
            );
        } else {
            crate::conformance::set_actor(None, crate::conformance::ACTOR_KIND_ANONYMOUS, None);
        }
        let granted = principal.as_ref().map(|p| p.permissions.clone());
        if let Some(operation) = operation {
            if let Err(err) = self
                .authenticator
                .called(principal.as_ref(), operation, &parts.method)
                .await
            {
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route: route.to_owned(),
                    operation: Some(operation.to_owned()),
                    required_permissions: required,
                    granted_permissions: granted,
                    verdict: crate::conformance::VERDICT_DENY.to_owned(),
                });
                return Err(err);
            }
        }
        let admit = if self.links {
            crate::auth::admit_open_to_links
        } else {
            crate::auth::admit
        };
        match admit(self.authenticator.as_ref(), principal, &required) {
            Ok(p) => {
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_ALLOW);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route: route.to_owned(),
                    operation: operation.map(str::to_owned),
                    required_permissions: required,
                    granted_permissions: granted,
                    verdict: crate::conformance::VERDICT_ALLOW.to_owned(),
                });
                Ok(p)
            }
            Err(err) => {
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route: route.to_owned(),
                    operation: operation.map(str::to_owned),
                    required_permissions: required,
                    granted_permissions: granted,
                    verdict: crate::conformance::VERDICT_DENY.to_owned(),
                });
                Err(err)
            }
        }
    }
}

async fn time_out(timeout: Duration, request: Request, next: Next) -> Response {
    match tokio::time::timeout(timeout, next.run(request)).await {
        Ok(response) => response,
        Err(_) => error_response(ApiError::gateway_timeout("Gateway Timeout")).into_response(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use async_trait::async_trait;
    use axum::extract::Extension;
    use axum::routing::post;
    use axum::Router;
    use http::StatusCode;
    use serde_json::Value;
    use std::sync::Mutex;
    use tower::ServiceExt;

    type Log = Arc<Mutex<Vec<&'static str>>>;

    /// Accepts `Bearer <subject>:<permission>,<permission>`, and refuses
    /// `Bearer down` with a 503, recording that it ran.
    struct Tokens {
        log: Log,
    }

    #[async_trait]
    impl Authenticator for Tokens {
        async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
            self.log.lock().unwrap().push("authenticate");
            let Some(token) = crate::bearer_token(&request.headers) else {
                return Ok(None);
            };
            if token == "down" {
                return Err(ApiError::new(
                    StatusCode::SERVICE_UNAVAILABLE,
                    "service_unavailable",
                    "The identity service is down",
                ));
            }
            let (subject, permissions) = token.split_once(':').unwrap_or((token, ""));
            Ok(Some(Principal::new(
                subject,
                permissions.split(',').filter(|p| !p.is_empty()),
            )))
        }
    }

    fn app(controls: RouteControls, log: &Log) -> Router {
        let handled = log.clone();
        let route = post(
            move |principal: Option<Extension<Principal>>, body: String| async move {
                handled.lock().unwrap().push("handler");
                if body == "slow" {
                    tokio::time::sleep(Duration::from_secs(5)).await;
                }
                principal.map(|Extension(p)| p.subject).unwrap_or_default()
            },
        );
        Router::new().route("/op", controls.apply(route))
    }

    fn tokens(log: &Log) -> Arc<dyn Authenticator> {
        Arc::new(Tokens { log: log.clone() })
    }

    async fn send(
        app: &Router,
        token: Option<&str>,
        body: &str,
    ) -> (StatusCode, Option<String>, Value) {
        let mut request = http::Request::post("/op");
        if let Some(token) = token {
            request = request.header("authorization", format!("Bearer {token}"));
        }
        let response = app
            .clone()
            .oneshot(request.body(Body::from(body.to_string())).unwrap())
            .await
            .unwrap();
        let status = response.status();
        let retry_after = response
            .headers()
            .get(RETRY_AFTER)
            .map(|v| v.to_str().unwrap().to_string());
        let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap();
        let body = serde_json::from_slice(&bytes)
            .unwrap_or_else(|_| Value::String(String::from_utf8_lossy(&bytes).into_owned()));
        (status, retry_after, body)
    }

    fn code(body: &Value) -> &str {
        body["code"].as_str().unwrap_or_default()
    }

    #[tokio::test]
    async fn the_caller_needs_a_principal_and_one_of_the_permissions() {
        let log = Log::default();
        let app = app(
            RouteControls::new().authorize(tokens(&log), &["orders.read", "orders.audit"]),
            &log,
        );

        let (status, _, body) = send(&app, None, "").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::UNAUTHORIZED, "unauthorized")
        );
        assert_eq!(body["detail"], "Authentication required");

        let (status, _, body) = send(&app, Some("ana:orders.write"), "").await;
        assert_eq!((status, code(&body)), (StatusCode::FORBIDDEN, "forbidden"));
        assert_eq!(body["detail"], "Insufficient permissions");

        let (status, _, body) = send(&app, Some("down"), "").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::SERVICE_UNAVAILABLE, "service_unavailable")
        );

        let (status, _, body) = send(&app, Some("ana:orders"), "").await;
        assert_eq!(
            (status, body),
            (StatusCode::OK, Value::String("ana".to_string()))
        );
        assert_eq!(
            log.lock()
                .unwrap()
                .iter()
                .filter(|e| **e == "handler")
                .count(),
            1
        );
    }

    #[tokio::test]
    async fn a_route_without_permissions_needs_only_a_caller() {
        let log = Log::default();
        let app = app(RouteControls::new().authorize(tokens(&log), &[]), &log);
        assert_eq!(send(&app, None, "").await.0, StatusCode::UNAUTHORIZED);
        let (status, _, body) = send(&app, Some("ben"), "").await;
        assert_eq!(
            (status, body),
            (StatusCode::OK, Value::String("ben".to_string()))
        );
    }

    /// Counts per (bucket, principal), refusing past the limit with a
    /// 30.5 s retry, or fails every take.
    #[derive(Default)]
    struct Counts {
        counts: Mutex<std::collections::HashMap<(String, String), u32>>,
        fail: std::sync::atomic::AtomicBool,
    }

    #[async_trait]
    impl crate::PrincipalRateLimitStore for Counts {
        async fn take(
            &self,
            bucket: &str,
            principal: &str,
            limit: u32,
            window: Duration,
        ) -> Result<crate::RateLimitDecision, Box<dyn std::error::Error + Send + Sync>> {
            if self.fail.load(std::sync::atomic::Ordering::SeqCst) {
                return Err("store down".into());
            }
            assert_eq!(window, Duration::from_secs(60));
            let mut counts = self.counts.lock().unwrap();
            let count = counts
                .entry((bucket.to_string(), principal.to_string()))
                .or_default();
            *count += 1;
            Ok(crate::RateLimitDecision {
                allowed: *count <= limit,
                retry_after: Duration::from_millis(30_500),
            })
        }
    }

    #[tokio::test]
    async fn preflight_preserves_admission_but_does_not_spend_limits_or_claim_keys() {
        let log = Log::default();
        let store = Arc::new(Counts::default());
        let controls = RouteControls::new()
            .rate_limit(1)
            .principal_rate_limit(store.clone(), "POST /op", 1)
            .authorize(tokens(&log), &["write"])
            .body_limit_bytes(4)
            .timeout_seconds(1)
            .idempotent(
                Arc::new(idempotency::MemoryStore::new()),
                "test.op",
                20,
                false,
            );
        let check = controls.clone().for_check();
        assert_eq!(check.timeout, controls.timeout);
        assert!(check.idempotent.as_ref().unwrap().read_only);
        assert!(!controls.idempotent.as_ref().unwrap().read_only);

        let checks = app(check, &log);
        assert_eq!(send(&checks, None, "").await.0, StatusCode::UNAUTHORIZED);
        assert_eq!(
            send(&checks, Some("ana"), "").await.0,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            send(&checks, Some("ana:write"), "longer").await.0,
            StatusCode::PAYLOAD_TOO_LARGE
        );
        for _ in 0..2 {
            assert_eq!(send(&checks, Some("ana:write"), "").await.0, StatusCode::OK);
        }
        assert!(store.counts.lock().unwrap().is_empty());
        let run = app(controls, &log);
        assert_eq!(send(&run, Some("ana:write"), "").await.0, StatusCode::OK);
        assert_eq!(
            send(&run, Some("ana:write"), "").await.0,
            StatusCode::TOO_MANY_REQUESTS
        );
    }

    /// D131: each principal the permission check admits spends its own
    /// budget; past it the route answers 429 with Retry-After rounded up;
    /// the permission check refuses a request with no caller before the
    /// limit counts; a store failure answers 503; and a route whose
    /// authenticator admits a principal with no subject refuses 400.
    #[tokio::test]
    async fn a_principal_limit_counts_each_admitted_caller_after_the_permission_check() {
        let log = Log::default();
        let store = Arc::new(Counts::default());
        let app = app(
            RouteControls::new()
                .authorize(tokens(&log), &[])
                .principal_rate_limit(store.clone(), "POST /op", 2),
            &log,
        );
        for _ in 0..2 {
            assert_eq!(send(&app, Some("ana"), "").await.0, StatusCode::OK);
        }
        let (status, retry_after, body) = send(&app, Some("ana"), "").await;
        assert_eq!(
            (status, retry_after.as_deref(), code(&body)),
            (
                StatusCode::TOO_MANY_REQUESTS,
                Some("31"),
                "too_many_requests"
            )
        );
        assert_eq!(
            body["detail"],
            "This principal exceeded 2 requests per minute"
        );
        assert_eq!(send(&app, Some("ben"), "").await.0, StatusCode::OK);

        assert_eq!(send(&app, None, "").await.0, StatusCode::UNAUTHORIZED);
        assert_eq!(store.counts.lock().unwrap().len(), 2);

        let (status, _, body) = send(&app, Some(":"), "").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::BAD_REQUEST, "rate_limit_principal_missing")
        );

        store.fail.store(true, std::sync::atomic::Ordering::SeqCst);
        let (status, _, body) = send(&app, Some("ben"), "").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::SERVICE_UNAVAILABLE, "rate_limit_unavailable")
        );
    }

    #[tokio::test]
    async fn a_principal_limit_partitions_api_key_callers_by_key_id() {
        struct CredentialTokens;

        #[async_trait]
        impl Authenticator for CredentialTokens {
            async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
                let Some(token) = crate::bearer_token(&request.headers) else {
                    return Ok(None);
                };
                match token {
                    "session" => Ok(Some(Principal::new("alice", Vec::<String>::new()))),
                    "key-a" => Ok(Some(
                        Principal::new("alice", Vec::<String>::new()).with_credential(
                            crate::Credential {
                                kind: crate::CredentialKind::ApiKey,
                                id: "key-a".to_owned(),
                            },
                        ),
                    )),
                    "key-b" => Ok(Some(
                        Principal::new("alice", Vec::<String>::new()).with_credential(
                            crate::Credential {
                                kind: crate::CredentialKind::ApiKey,
                                id: "key-b".to_owned(),
                            },
                        ),
                    )),
                    "oauth" => Ok(Some(
                        Principal::new("alice", Vec::<String>::new()).with_credential(
                            crate::Credential {
                                kind: crate::CredentialKind::OAuth,
                                id: "grant-1".to_owned(),
                            },
                        ),
                    )),
                    _ => Ok(None),
                }
            }
        }

        let log = Log::default();
        let store = Arc::new(Counts::default());
        let auth: Arc<dyn Authenticator> = Arc::new(CredentialTokens);
        let app = app(
            RouteControls::new()
                .authorize(auth, &[])
                .principal_rate_limit(store.clone(), "POST /op", 2),
            &log,
        );

        // Two API keys of the same user get independent budgets (`key:<id>`).
        assert_eq!(send(&app, Some("key-a"), "").await.0, StatusCode::OK);
        assert_eq!(send(&app, Some("key-a"), "").await.0, StatusCode::OK);
        assert_eq!(
            send(&app, Some("key-a"), "").await.0,
            StatusCode::TOO_MANY_REQUESTS
        );
        assert_eq!(send(&app, Some("key-b"), "").await.0, StatusCode::OK);

        // Session and OAuth callers continue sharing the user's subject budget.
        assert_eq!(send(&app, Some("session"), "").await.0, StatusCode::OK);
        assert_eq!(send(&app, Some("oauth"), "").await.0, StatusCode::OK);
        assert_eq!(
            send(&app, Some("session"), "").await.0,
            StatusCode::TOO_MANY_REQUESTS
        );

        let keys: std::collections::BTreeSet<String> = store
            .counts
            .lock()
            .unwrap()
            .keys()
            .map(|(_, principal)| principal.clone())
            .collect();
        assert_eq!(
            keys,
            std::collections::BTreeSet::from([
                "alice".to_owned(),
                "key:key-a".to_owned(),
                "key:key-b".to_owned(),
            ])
        );
    }

    #[tokio::test]
    async fn past_the_rate_limit_the_route_answers_429_with_retry_after() {
        let log = Log::default();
        let app = app(RouteControls::new().rate_limit(2), &log);
        assert_eq!(send(&app, None, "").await.0, StatusCode::OK);
        assert_eq!(send(&app, None, "").await.0, StatusCode::OK);
        let (status, retry_after, body) = send(&app, None, "").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::TOO_MANY_REQUESTS, "too_many_requests")
        );
        assert_eq!(retry_after.as_deref(), Some("30"));
        assert_eq!(log.lock().unwrap().len(), 2);
    }

    // Two routes that take one operation's limiter from one registry count a
    // client against one budget (D44, amended); a route from another
    // registry has its own, and an operation without a rate limit none.
    #[tokio::test]
    async fn routes_built_from_one_registry_share_a_budget() {
        const LIST: crate::OperationInfo = crate::OperationInfo {
            namespace: "orders",
            name: "listOrders",
            method: "POST",
            path: "/op",
            requires_auth: false,
            permissions: &[],
            require_ownership: false,
            manual: false,
            rate_limit: Some(2),
            body_limit: None,
            service: None,
        };
        let log = Log::default();
        let limits = crate::RateLimits::new();
        let routed = |limits: &crate::RateLimits, operation| {
            app(
                RouteControls::new().rate_limiter(limits.of(operation)),
                &log,
            )
        };
        let first = routed(&limits, &LIST);
        let second = routed(&limits.clone(), &LIST);
        assert_eq!(send(&first, None, "").await.0, StatusCode::OK);
        assert_eq!(send(&second, None, "").await.0, StatusCode::OK);
        let (status, retry_after, _) = send(&first, None, "").await;
        assert_eq!(
            (status, retry_after.as_deref()),
            (StatusCode::TOO_MANY_REQUESTS, Some("30"))
        );
        assert_eq!(
            send(&second, None, "").await.0,
            StatusCode::TOO_MANY_REQUESTS
        );

        let apart = routed(&crate::RateLimits::new(), &LIST);
        assert_eq!(send(&apart, None, "").await.0, StatusCode::OK);
        let open = crate::OperationInfo {
            rate_limit: None,
            ..LIST
        };
        let unlimited = routed(&limits, &open);
        for _ in 0..5 {
            assert_eq!(send(&unlimited, None, "").await.0, StatusCode::OK);
        }
        // None leaves a route's own limiter in place.
        let own = app(RouteControls::new().rate_limit(1).rate_limiter(None), &log);
        assert_eq!(send(&own, None, "").await.0, StatusCode::OK);
        assert_eq!(send(&own, None, "").await.0, StatusCode::TOO_MANY_REQUESTS);
    }

    #[tokio::test]
    async fn a_body_over_the_limit_answers_413_declared_or_read() {
        let log = Log::default();
        let app = app(RouteControls::new().body_limit_bytes(8), &log);
        // send sets no Content-Length: the body is cut once it passes the limit.
        assert_eq!(send(&app, None, "12345678").await.0, StatusCode::OK);
        let (status, _, body) = send(&app, None, "123456789").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::PAYLOAD_TOO_LARGE, "payload_too_large")
        );

        // A declared length over the limit is refused before the body is read.
        let declared = http::Request::post("/op")
            .header(CONTENT_LENGTH, "1000")
            .body(Body::from("1"))
            .unwrap();
        let response = app.clone().oneshot(declared).await.unwrap();
        assert_eq!(response.status(), StatusCode::PAYLOAD_TOO_LARGE);
        assert_eq!(log.lock().unwrap().len(), 1);
    }

    #[tokio::test]
    async fn a_body_limit_over_axums_default_lifts_it() {
        let log = Log::default();
        let app = app(RouteControls::new().body_limit_megabytes(3), &log);
        let body = "x".repeat(2 * MEBIBYTE + 1);
        assert_eq!(send(&app, None, &body).await.0, StatusCode::OK);
        let body = "x".repeat(3 * MEBIBYTE + 1);
        assert_eq!(
            send(&app, None, &body).await.0,
            StatusCode::PAYLOAD_TOO_LARGE
        );
    }

    #[tokio::test(start_paused = true)]
    async fn a_handler_past_the_timeout_answers_504() {
        let log = Log::default();
        let app = app(RouteControls::new().timeout_seconds(1), &log);
        assert_eq!(send(&app, None, "fast").await.0, StatusCode::OK);
        let (status, _, body) = send(&app, None, "slow").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::GATEWAY_TIMEOUT, "gateway_timeout")
        );
    }

    // With no transport under it (D116), a route's rate limit, body limit
    // and timeout are its host's, and its permission check still holds.
    #[tokio::test(start_paused = true)]
    async fn a_route_with_no_transport_leaves_its_limits_to_the_host() {
        let log = Log::default();
        let controls = RouteControls::under(false)
            .rate_limit(1)
            .body_limit_bytes(4)
            .authorize(tokens(&log), &["orders.read"])
            .timeout_seconds(1);
        let app = app(controls, &log);
        for body in ["too long", "slow", "fast"] {
            let (status, _, _) = send(&app, Some("ana:orders.read"), body).await;
            assert_eq!(status, StatusCode::OK, "{body}");
        }
        let (status, _, body) = send(&app, None, "fast").await;
        assert_eq!(
            (status, code(&body)),
            (StatusCode::UNAUTHORIZED, "unauthorized")
        );
        let (status, _, body) = send(&app, Some("ana:orders.write"), "fast").await;
        assert_eq!((status, code(&body)), (StatusCode::FORBIDDEN, "forbidden"));
    }

    // The cheap refusals come first: the rate limit before the body limit
    // and the permission check, the body limit before the permission check,
    // so neither costs an authentication.
    #[tokio::test]
    async fn the_rate_limit_and_the_body_limit_run_before_the_permission_check() {
        let log = Log::default();
        let controls = RouteControls::new()
            .rate_limit(1)
            .body_limit_bytes(4)
            .authorize(tokens(&log), &["orders.read"])
            .timeout_seconds(5);
        let app = app(controls, &log);

        let (status, _, _) = send(&app, Some("ana:orders.read"), "too long").await;
        assert_eq!(status, StatusCode::PAYLOAD_TOO_LARGE);
        let (status, _, _) = send(&app, None, "").await;
        assert_eq!(status, StatusCode::TOO_MANY_REQUESTS);
        assert!(log.lock().unwrap().is_empty(), "{:?}", log.lock().unwrap());

        let log = Log::default();
        let app = self::app(
            RouteControls::new()
                .rate_limit(1)
                .body_limit_bytes(4)
                .authorize(tokens(&log), &["orders.read"]),
            &log,
        );
        assert_eq!(send(&app, None, "").await.0, StatusCode::UNAUTHORIZED);
        assert_eq!(*log.lock().unwrap(), vec!["authenticate"]);
    }

    /// Accepts `Bearer <deployable>:<api>,<api>` as a caller serving those
    /// APIs; refuses `Bearer bad` (401), `Bearer stranger` (403) and
    /// `Bearer down` (503), recording that it ran.
    struct Services {
        log: Log,
    }

    #[async_trait]
    impl ServiceAuthenticator for Services {
        async fn authenticate(&self, request: &Parts) -> Result<Option<ServiceCaller>, ApiError> {
            self.log.lock().unwrap().push("service");
            let Some(value) = request.headers.get("service-authorization") else {
                return Ok(None);
            };
            let token = crate::auth::parse_bearer(value.to_str().unwrap()).unwrap_or_default();
            match token {
                "bad" => Err(ApiError::service_unauthorized("Invalid service credential")),
                "stranger" => Err(ApiError::service_forbidden("Service not permitted")),
                "down" => Err(ApiError::service_unavailable(
                    "Service credential could not be checked",
                )),
                _ => {
                    let (deployable, serves) = token.split_once(':').unwrap_or((token, ""));
                    Ok(Some(ServiceCaller::new(
                        deployable,
                        serves.split(',').filter(|api| !api.is_empty()),
                        format!("sa-{deployable}"),
                    )))
                }
            }
        }
    }

    fn services(log: &Log) -> Arc<dyn ServiceAuthenticator> {
        Arc::new(Services { log: log.clone() })
    }

    /// The handler answers `<caller deployable>/<user subject>`, `-` for
    /// none.
    fn service_app(controls: RouteControls, log: &Log) -> Router {
        let handled = log.clone();
        let route = post(
            move |caller: Option<Extension<ServiceCaller>>,
                  principal: Option<Extension<Principal>>| async move {
                handled.lock().unwrap().push("handler");
                let caller = caller.map_or("-".to_string(), |Extension(c)| c.deployable);
                let user = principal.map_or("-".to_string(), |Extension(p)| p.subject);
                format!("{caller}/{user}")
            },
        );
        Router::new().route("/op", controls.apply(route))
    }

    async fn call(app: &Router, service: Option<&str>, user: Option<&str>) -> (StatusCode, String) {
        let mut request = http::Request::post("/op");
        if let Some(token) = service {
            request = request.header("service-authorization", format!("Bearer {token}"));
        }
        if let Some(token) = user {
            request = request.header("authorization", format!("Bearer {token}"));
        }
        let response = app
            .clone()
            .oneshot(request.body(Body::empty()).unwrap())
            .await
            .unwrap();
        let status = response.status();
        let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap();
        let answer = match serde_json::from_slice::<Value>(&bytes) {
            Ok(body) => code(&body).to_string(),
            Err(_) => String::from_utf8_lossy(&bytes).into_owned(),
        };
        (status, answer)
    }

    fn answer(status: StatusCode, answer: &str) -> (StatusCode, String) {
        (status, answer.to_string())
    }

    #[tokio::test]
    async fn require_service_admits_only_a_listed_caller() {
        let log = Log::default();
        let app = service_app(
            RouteControls::new().require_service(services(&log), &["shop-orders"]),
            &log,
        );
        let (status, _, body) = send(&app, None, "").await;
        assert_eq!(
            (status, code(&body), body["detail"].as_str()),
            (
                StatusCode::UNAUTHORIZED,
                "service_unauthorized",
                Some("Service credential required")
            )
        );
        assert_eq!(
            call(&app, Some("billing:shop-billing"), None).await,
            answer(StatusCode::FORBIDDEN, "service_forbidden")
        );
        assert_eq!(
            call(&app, Some("bad"), None).await,
            answer(StatusCode::UNAUTHORIZED, "service_unauthorized")
        );
        assert_eq!(
            call(&app, Some("stranger"), None).await,
            answer(StatusCode::FORBIDDEN, "service_forbidden")
        );
        assert_eq!(
            call(&app, Some("down"), None).await,
            answer(StatusCode::SERVICE_UNAVAILABLE, "service_unavailable")
        );
        assert_eq!(
            call(&app, Some("orders:shop-orders"), None).await,
            answer(StatusCode::OK, "orders/-")
        );

        // An empty from lists every caller.
        let app = service_app(
            RouteControls::new().require_service(services(&log), &[]),
            &log,
        );
        assert_eq!(
            call(&app, Some("billing"), None).await,
            answer(StatusCode::OK, "billing/-")
        );
    }

    #[tokio::test]
    async fn require_service_with_a_user_clause_needs_both() {
        let log = Log::default();
        let app = service_app(
            RouteControls::new()
                .require_service(services(&log), &["shop-orders"])
                .authorize(tokens(&log), &["orders.create"]),
            &log,
        );
        assert_eq!(
            call(&app, Some("orders:shop-orders"), None).await,
            answer(StatusCode::UNAUTHORIZED, "unauthorized")
        );
        assert_eq!(
            call(&app, Some("orders:shop-orders"), Some("ana:orders.read")).await,
            answer(StatusCode::FORBIDDEN, "forbidden")
        );
        assert_eq!(
            call(&app, None, Some("ana:orders.create")).await,
            answer(StatusCode::UNAUTHORIZED, "service_unauthorized")
        );
        assert_eq!(
            call(&app, Some("orders:shop-orders"), Some("ana:orders.create")).await,
            answer(StatusCode::OK, "orders/ana")
        );

        // Both credentials bad: the service refusal answers, and the end
        // user is never authenticated.
        log.lock().unwrap().clear();
        assert_eq!(
            call(&app, Some("bad"), Some("nobody")).await,
            answer(StatusCode::UNAUTHORIZED, "service_unauthorized")
        );
        assert_eq!(*log.lock().unwrap(), vec!["service"]);
    }

    #[tokio::test]
    async fn allow_service_admits_a_listed_caller_without_an_end_user() {
        let log = Log::default();
        let app = service_app(
            RouteControls::new()
                .allow_service(services(&log), &["shop-orders"])
                .authorize(tokens(&log), &["stock.write"]),
            &log,
        );
        assert_eq!(
            call(&app, Some("orders:shop-orders"), None).await,
            answer(StatusCode::OK, "orders/-")
        );
        assert_eq!(
            *log.lock().unwrap(),
            vec!["service", "handler"],
            "a listed caller skips the end-user step"
        );

        // A caller from does not list goes to the end-user step.
        assert_eq!(
            call(&app, Some("billing:shop-billing"), None).await,
            answer(StatusCode::UNAUTHORIZED, "unauthorized")
        );
        assert_eq!(
            call(&app, Some("billing:shop-billing"), Some("ana:stock")).await,
            answer(StatusCode::OK, "billing/ana")
        );
        // So does a request without one.
        assert_eq!(
            call(&app, None, Some("ana:stock.read")).await,
            answer(StatusCode::FORBIDDEN, "forbidden")
        );
        assert_eq!(
            call(&app, None, Some("ana:stock.write")).await,
            answer(StatusCode::OK, "-/ana")
        );
        // A credential that does not verify is refused, not ignored.
        assert_eq!(
            call(&app, Some("bad"), Some("ana:stock.write")).await,
            answer(StatusCode::UNAUTHORIZED, "service_unauthorized")
        );
    }

    #[tokio::test]
    async fn allow_service_without_a_user_clause_reads_as_require() {
        let log = Log::default();
        let app = service_app(
            RouteControls::new().allow_service(services(&log), &["shop-orders"]),
            &log,
        );
        assert_eq!(
            call(&app, None, None).await,
            answer(StatusCode::UNAUTHORIZED, "service_unauthorized")
        );
        assert_eq!(
            call(&app, Some("billing:shop-billing"), None).await,
            answer(StatusCode::FORBIDDEN, "service_forbidden")
        );
        assert_eq!(
            call(&app, Some("orders:shop-orders"), None).await,
            answer(StatusCode::OK, "orders/-")
        );
    }

    #[tokio::test]
    async fn a_route_without_a_rule_identifies_a_caller_when_there_is_one() {
        let log = Log::default();
        let app = service_app(RouteControls::new().identify_service(services(&log)), &log);
        assert_eq!(call(&app, None, None).await, answer(StatusCode::OK, "-/-"));
        assert_eq!(
            call(&app, Some("billing"), None).await,
            answer(StatusCode::OK, "billing/-")
        );
        assert_eq!(
            call(&app, Some("bad"), None).await,
            answer(StatusCode::UNAUTHORIZED, "service_unauthorized")
        );

        // With a user clause, the end-user step runs as before.
        let app = service_app(
            RouteControls::new()
                .identify_service(services(&log))
                .authorize(tokens(&log), &[]),
            &log,
        );
        assert_eq!(
            call(&app, Some("billing"), None).await,
            answer(StatusCode::UNAUTHORIZED, "unauthorized")
        );
        assert_eq!(
            call(&app, Some("billing"), Some("ana")).await,
            answer(StatusCode::OK, "billing/ana")
        );
    }

    // A service refusal is the same problem as an end-user one: status,
    // code and detail, and the request's id once request_ids names it.
    #[tokio::test]
    async fn a_service_refusal_is_a_problem_that_names_the_request() {
        let log = Log::default();
        let app = service_app(
            RouteControls::new()
                .require_service(services(&log), &["shop-orders"])
                .authorize(tokens(&log), &[]),
            &log,
        )
        .layer(from_fn(crate::request_ids));
        let cases = [
            (
                None,
                401,
                "Unauthorized",
                "service_unauthorized",
                "Service credential required",
            ),
            (
                Some("bad"),
                401,
                "Unauthorized",
                "service_unauthorized",
                "Invalid service credential",
            ),
            (
                Some("billing"),
                403,
                "Forbidden",
                "service_forbidden",
                "Service not permitted",
            ),
            (
                Some("stranger"),
                403,
                "Forbidden",
                "service_forbidden",
                "Service not permitted",
            ),
            (
                Some("down"),
                503,
                "Service Unavailable",
                "service_unavailable",
                "Service credential could not be checked",
            ),
            (
                Some("orders:shop-orders"),
                401,
                "Unauthorized",
                "unauthorized",
                "Authentication required",
            ),
        ];
        for (service, status, title, code, detail) in cases {
            let mut request = http::Request::post("/op").header("x-request-id", "req-7");
            if let Some(token) = service {
                request = request.header("service-authorization", format!("Bearer {token}"));
            }
            let response = app
                .clone()
                .oneshot(request.body(Body::empty()).unwrap())
                .await
                .unwrap();
            assert_eq!(response.status().as_u16(), status, "{service:?}");
            let headers = response.headers();
            assert_eq!(headers["content-type"], crate::PROBLEM_CONTENT_TYPE);
            assert_eq!(headers["x-request-id"], "req-7");
            let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
                .await
                .unwrap();
            let body: Value = serde_json::from_slice(&bytes).unwrap();
            assert_eq!(
                body,
                serde_json::json!({
                    "type": "about:blank",
                    "title": title,
                    "status": status,
                    "detail": detail,
                    "code": code,
                    "requestId": "req-7",
                }),
                "{service:?}"
            );
        }
    }

    // The service step runs after the rate limit and the body limit, and
    // before the end-user step and the timeout.
    #[tokio::test]
    async fn the_service_step_runs_between_the_body_limit_and_the_end_user_step() {
        let log = Log::default();
        let controls = RouteControls::new()
            .rate_limit(1)
            .body_limit_bytes(4)
            .require_service(services(&log), &[])
            .authorize(tokens(&log), &[])
            .timeout_seconds(5);
        let app = app(controls, &log);
        assert_eq!(
            send(&app, None, "too long").await.0,
            StatusCode::PAYLOAD_TOO_LARGE
        );
        assert_eq!(send(&app, None, "").await.0, StatusCode::TOO_MANY_REQUESTS);
        assert!(log.lock().unwrap().is_empty(), "{:?}", log.lock().unwrap());

        let log = Log::default();
        let app = service_app(
            RouteControls::new()
                .body_limit_bytes(4)
                .require_service(services(&log), &[])
                .authorize(tokens(&log), &[])
                .timeout_seconds(5),
            &log,
        );
        assert_eq!(
            call(&app, Some("orders"), Some("ana")).await,
            answer(StatusCode::OK, "orders/ana")
        );
        assert_eq!(
            *log.lock().unwrap(),
            vec!["service", "authenticate", "handler"]
        );
    }
}
