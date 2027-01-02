//! A request in, a response out, with no transport under it (D116): what
//! a generated API crate's `Api::handle` answers a request through, and
//! the `block_on` a host with no async runtime drives it with.
//!
//! `handle` gives a router a request it holds whole and collects the
//! router's answer: the route is found, the caller authenticated and
//! admitted, each argument decoded and checked, the operation run and the
//! envelope or the problem written by the handlers the router's own
//! listener runs, so a request is decoded by one path however it arrived.
//! What needs a socket, a clock or a store shared between requests stays
//! the host's: the listener, TLS, the body's limit, timeouts, rate limits,
//! CORS and draining ([`crate::RouterOptions::transport`]).

use std::cmp::Ordering;
use std::collections::{BTreeSet, HashMap};
use std::future::Future;
use std::pin::pin;
use std::sync::Arc;
use std::task::{Context, Poll, Wake, Waker};
use std::thread::{self, Thread};

#[cfg(feature = "server")]
use axum::body::Body;
#[cfg(feature = "server")]
use axum::Router;
use bytes::Bytes;
use http::header::ALLOW;
use http::request::Parts;
#[cfg(feature = "server")]
use http::Request;
use http::{HeaderValue, Method, Response, StatusCode};
#[cfg(feature = "server")]
use http_body_util::BodyExt;
#[cfg(feature = "server")]
use tower_service::Service;

use crate::error::ApiError;
#[cfg(feature = "server")]
use crate::response::{problem_body, PROBLEM_CONTENT_TYPE};
use crate::{Authenticator, Principal, ServiceAuthenticator, ServiceCaller, ServiceClause};

/// Answers `request` through `router`, with no transport under either:
/// the request's body is read already, and the response's is whole.
#[cfg(feature = "server")]
pub async fn handle(router: &Router, request: Request<Bytes>) -> Response<Bytes> {
    let mut router = router.clone();
    let request = request.map(Body::from);
    // A router is ready whenever it is called, and its error is one it
    // cannot have.
    let response = match router.call(request).await {
        Ok(response) => response,
        Err(never) => match never {},
    };
    let (parts, body) = response.into_parts();
    match body.collect().await {
        Ok(collected) => Response::from_parts(parts, collected.to_bytes()),
        Err(err) => {
            tracing::error!(error = %err, "Failed to read response body");
            problem(&ApiError::internal("An unexpected error occurred"))
        }
    }
}

/// Runs an axum route middleware (such as a `WebhookVerifier`) around a
/// direct `Request<Bytes> -> Response<Bytes>` handler, returning a whole
/// `Response<Bytes>`.
#[cfg(feature = "server")]
pub async fn run_axum_middleware<M, MFut, H, HFut>(
    middleware: M,
    handler: H,
    request: Request<Bytes>,
) -> Response<Bytes>
where
    M: Fn(axum::extract::Request, axum::middleware::Next) -> MFut + Clone + Send + Sync + 'static,
    MFut: Future<Output = axum::response::Response> + Send + 'static,
    H: Fn(Request<Bytes>) -> HFut + Clone + Send + Sync + 'static,
    HFut: Future<Output = Response<Bytes>> + Send + 'static,
{
    let inner = move |req: axum::extract::Request| {
        let handler = handler.clone();
        async move {
            let (parts, body) = req.into_parts();
            let bytes = match body.collect().await {
                Ok(collected) => collected.to_bytes(),
                Err(err) => {
                    return problem(&ApiError::bad_request(format!(
                        "The request body could not be read: {err}"
                    )))
                    .map(Body::from);
                }
            };
            handler(Request::from_parts(parts, bytes))
                .await
                .map(Body::from)
        }
    };
    let router = Router::new()
        .fallback(inner)
        .layer(axum::middleware::from_fn(middleware));
    handle(&router, request).await
}

/// A problem as a whole response, for an answer the router did not write.
#[cfg(feature = "server")]
fn problem(err: &ApiError) -> Response<Bytes> {
    let body = problem_body(err, None).to_string();
    let mut response = Response::new(Bytes::from(body));
    *response.status_mut() = err.status;
    response.headers_mut().insert(
        http::header::CONTENT_TYPE,
        http::HeaderValue::from_static(PROBLEM_CONTENT_TYPE),
    );
    response
}

/// Result of matching a request's method and path against a table of routes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RouteMatch<T> {
    /// A route matched both path and method.
    Matched {
        handler: T,
        params: HashMap<String, String>,
    },
    /// The path matched one or more routes, but none accept the request method.
    MethodNotAllowed { allow: String },
    /// No route pattern matched the path.
    NotFound,
}

/// Matches a single OpenAPI/axum path pattern (using `{name}` segments) against
/// a raw request path, returning raw captured segment values on a match.
pub fn match_route_path(pattern: &str, path: &str) -> Option<HashMap<String, String>> {
    let mut pattern_segments = pattern.split('/');
    let mut path_segments = path.split('/');
    let mut params = HashMap::new();
    loop {
        match (pattern_segments.next(), path_segments.next()) {
            (None, None) => return Some(params),
            (Some(pat), Some(actual)) => {
                if let Some(name) = pat.strip_prefix('{').and_then(|s| s.strip_suffix('}')) {
                    if name.is_empty() || actual.is_empty() {
                        return None;
                    }
                    params.insert(name.to_owned(), actual.to_owned());
                } else if pat != actual {
                    return None;
                }
            }
            _ => return None,
        }
    }
}

/// Compares two matching path patterns of equal segment count, preferring
/// static segments over `{param}` captures left-to-right (matching axum/matchit).
fn compare_pattern_specificity(a: &str, b: &str) -> Ordering {
    for (seg_a, seg_b) in a.split('/').zip(b.split('/')) {
        let a_static = !(seg_a.starts_with('{') && seg_a.ends_with('}'));
        let b_static = !(seg_b.starts_with('{') && seg_b.ends_with('}'));
        match (a_static, b_static) {
            (true, false) => return Ordering::Greater,
            (false, true) => return Ordering::Less,
            _ => {}
        }
    }
    Ordering::Equal
}

/// Matches `(method, path)` against `(route_method, pattern, handler)` entries,
/// preferring static segments over parameter captures, supporting `HEAD` on
/// `GET` routes, and returning `MethodNotAllowed` with `Allow` when the path
/// matches another method.
pub fn match_route<T: Copy>(
    routes: &[(&str, &str, T)],
    method: &Method,
    path: &str,
) -> RouteMatch<T> {
    let mut best_pattern: Option<&str> = None;
    let mut best_matches: Vec<(&str, T, HashMap<String, String>)> = Vec::new();
    for &(route_method, pattern, handler) in routes {
        let Some(params) = match_route_path(pattern, path) else {
            continue;
        };
        match best_pattern {
            None => {
                best_pattern = Some(pattern);
                best_matches.push((route_method, handler, params));
            }
            Some(current) => match compare_pattern_specificity(pattern, current) {
                Ordering::Greater => {
                    best_pattern = Some(pattern);
                    best_matches.clear();
                    best_matches.push((route_method, handler, params));
                }
                Ordering::Equal => {
                    best_matches.push((route_method, handler, params));
                }
                Ordering::Less => {}
            },
        }
    }
    if best_matches.is_empty() {
        return RouteMatch::NotFound;
    }
    let req_method = method.as_str();
    if let Some((_, handler, params)) = best_matches
        .iter()
        .find(|(m, _, _)| m.eq_ignore_ascii_case(req_method))
    {
        return RouteMatch::Matched {
            handler: *handler,
            params: params.clone(),
        };
    }
    if *method == Method::HEAD {
        if let Some((_, handler, params)) = best_matches
            .iter()
            .find(|(m, _, _)| m.eq_ignore_ascii_case("GET"))
        {
            return RouteMatch::Matched {
                handler: *handler,
                params: params.clone(),
            };
        }
    }
    let mut allowed: BTreeSet<String> = BTreeSet::new();
    for (m, _, _) in &best_matches {
        let upper = m.to_ascii_uppercase();
        if upper == "GET" {
            allowed.insert("HEAD".to_owned());
        }
        allowed.insert(upper);
    }
    RouteMatch::MethodNotAllowed {
        allow: allowed.into_iter().collect::<Vec<_>>().join(", "),
    }
}

/// Validates that `path` is valid percent-encoding and percent-decodes each
/// captured path parameter exactly once, refusing bad escapes or invalid UTF-8
/// with 400.
pub fn decode_path_captures(
    path: &str,
    raw: HashMap<String, String>,
) -> Result<HashMap<String, String>, ApiError> {
    if !crate::path::path_is_percent_encoded(path) {
        return Err(ApiError::bad_request(
            "The request path is not valid percent-encoding",
        ));
    }
    let mut decoded = HashMap::with_capacity(raw.len());
    for (key, value) in raw {
        let Some(value) = crate::encoding::percent::decode_utf8(&value) else {
            return Err(ApiError::bad_request(
                "The request path is not valid percent-encoding",
            ));
        };
        decoded.insert(key, value);
    }
    Ok(decoded)
}

/// Runs a route's service step and end-user authentication/authorization step
/// directly against `parts`, without an axum middleware stack (D37, D116).
pub async fn check_service_and_auth(
    parts: &Parts,
    service_auth: Option<&dyn ServiceAuthenticator>,
    service_clause: Option<ServiceClause>,
    user_auth: Option<&dyn Authenticator>,
    required_permissions: &[&str],
    operation: Option<&str>,
) -> Result<(Option<ServiceCaller>, Option<Principal>), ApiError> {
    service_and_auth(
        parts,
        service_auth,
        service_clause,
        user_auth,
        required_permissions,
        operation,
        false,
    )
    .await
}

/// [`check_service_and_auth`] of a route open to share links (#1360): a link
/// with nobody signed in passes, which any other route answers 401.
pub async fn check_service_and_auth_open_to_links(
    parts: &Parts,
    service_auth: Option<&dyn ServiceAuthenticator>,
    service_clause: Option<ServiceClause>,
    user_auth: Option<&dyn Authenticator>,
    required_permissions: &[&str],
    operation: Option<&str>,
) -> Result<(Option<ServiceCaller>, Option<Principal>), ApiError> {
    service_and_auth(
        parts,
        service_auth,
        service_clause,
        user_auth,
        required_permissions,
        operation,
        true,
    )
    .await
}

/// [`check_service_and_auth`] of a public route of a server whose database
/// keeps share links (#1360): a request that carries one has the caller
/// `user_auth` finds, and is refused once the link has ended; any other has
/// none. The route needs no permission, and nobody is told of its call.
pub async fn check_service_and_link(
    parts: &Parts,
    service_auth: Option<&dyn ServiceAuthenticator>,
    service_clause: Option<ServiceClause>,
    user_auth: Option<&dyn Authenticator>,
    _required_permissions: &[&str],
    _operation: Option<&str>,
) -> Result<(Option<ServiceCaller>, Option<Principal>), ApiError> {
    let (service_caller, _) =
        check_service_and_auth(parts, service_auth, service_clause, None, &[], None).await?;
    let principal = match user_auth {
        Some(authenticator) => crate::auth::caller_of_public_request(authenticator, parts).await?,
        None => None,
    };
    Ok((service_caller, principal))
}

async fn service_and_auth(
    parts: &Parts,
    service_auth: Option<&dyn ServiceAuthenticator>,
    service_clause: Option<ServiceClause>,
    user_auth: Option<&dyn Authenticator>,
    required_permissions: &[&str],
    operation: Option<&str>,
    open_to_links: bool,
) -> Result<(Option<ServiceCaller>, Option<Principal>), ApiError> {
    let service_caller = match service_auth {
        Some(authenticator) => authenticator.authenticate(parts).await?,
        None => None,
    };
    let admitted_by_service = match service_clause {
        Some(clause) => crate::service_auth::service_step(
            clause.mode,
            clause.from,
            service_caller.as_ref(),
            user_auth.is_some(),
        )?,
        None => false,
    };
    let principal = if let (Some(authenticator), false) = (user_auth, admitted_by_service) {
        let route = format!("{} {}", parts.method, parts.uri.path());
        crate::conformance::set_route(&route, operation);
        let mut seam = crate::conformance::arm_seam("auth_gate");
        let required: Vec<String> = required_permissions
            .iter()
            .map(|permission| (*permission).to_owned())
            .collect();
        let principal = match crate::auth::caller_of_request(authenticator, parts).await {
            Ok(p) => p,
            Err(err) => {
                crate::conformance::set_actor(None, crate::conformance::ACTOR_KIND_ANONYMOUS, None);
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route,
                    operation: operation.map(str::to_owned),
                    required_permissions: required,
                    granted_permissions: None,
                    verdict: crate::conformance::VERDICT_DENY.to_owned(),
                });
                return Err(err);
            }
        };
        if let Some(p) = principal.as_ref() {
            crate::conformance::set_actor(
                Some(&p.subject),
                p.kind.as_str(),
                p.acting_for.as_ref().map(|af| af.subject.as_str()),
            );
        } else {
            crate::conformance::set_actor(None, crate::conformance::ACTOR_KIND_ANONYMOUS, None);
        }
        if let Some(operation) = operation {
            if let Err(err) = authenticator
                .called(principal.as_ref(), operation, &parts.method)
                .await
            {
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route,
                    operation: Some(operation.to_owned()),
                    required_permissions: required,
                    granted_permissions: principal.as_ref().map(|p| p.permissions.clone()),
                    verdict: crate::conformance::VERDICT_DENY.to_owned(),
                });
                return Err(err);
            }
        }
        let granted = principal.as_ref().map(|p| p.permissions.clone());
        let admit = if open_to_links {
            crate::auth::admit_open_to_links
        } else {
            crate::auth::admit
        };
        match admit(authenticator, principal, &required) {
            Ok(admitted) => {
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_ALLOW);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route,
                    operation: operation.map(str::to_owned),
                    required_permissions: required,
                    granted_permissions: granted,
                    verdict: crate::conformance::VERDICT_ALLOW.to_owned(),
                });
                Some(admitted)
            }
            Err(err) => {
                crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_DENY);
                seam.record(crate::conformance::TraceAction::AuthCheck {
                    route,
                    operation: operation.map(str::to_owned),
                    required_permissions: required,
                    granted_permissions: granted,
                    verdict: crate::conformance::VERDICT_DENY.to_owned(),
                });
                return Err(err);
            }
        }
    } else {
        if admitted_by_service {
            crate::conformance::set_auth_verdict(crate::conformance::AUTH_VERDICT_ALLOW);
        }
        None
    };
    Ok((service_caller, principal))
}

/// Empty 404 Not Found response matching axum's default fallback.
pub fn not_found_response() -> Response<Bytes> {
    let mut response = Response::new(Bytes::new());
    *response.status_mut() = StatusCode::NOT_FOUND;
    response
}

/// Empty 405 Method Not Allowed response with an `Allow` header matching axum.
pub fn method_not_allowed_response(allow: &str) -> Response<Bytes> {
    let mut response = Response::new(Bytes::new());
    *response.status_mut() = StatusCode::METHOD_NOT_ALLOWED;
    if let Ok(value) = HeaderValue::from_str(allow) {
        response.headers_mut().insert(ALLOW, value);
    }
    response
}

/// Wakes the thread that polls a future in [`block_on`].
struct Unpark(Thread);

impl Wake for Unpark {
    fn wake(self: Arc<Self>) {
        self.0.unpark();
    }

    fn wake_by_ref(self: &Arc<Self>) {
        self.0.unpark();
    }
}

/// Runs `future` to its end on the calling thread, which sleeps while the
/// future waits and wakes when it is woken: what a host with no async
/// runtime drives `handle` with (D116). It is no reactor: a future that
/// waits on a socket or a timer of tokio's never wakes here. An API whose
/// databases are all SQLite files, and that calls no other server, awaits
/// nothing that needs one.
pub fn block_on<F: Future>(future: F) -> F::Output {
    let mut future = pin!(future);
    let waker = Waker::from(Arc::new(Unpark(thread::current())));
    let mut context = Context::from_waker(&waker);
    loop {
        match future.as_mut().poll(&mut context) {
            Poll::Ready(output) => return output,
            // A wake between the poll and the park leaves the thread's
            // token set, so the park returns at once.
            Poll::Pending => thread::park(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{mpsc, Mutex};

    struct OneshotState<T> {
        value: Option<T>,
        waker: Option<Waker>,
    }

    struct OneshotFuture<T> {
        state: Arc<Mutex<OneshotState<T>>>,
        started: Option<mpsc::Sender<()>>,
    }

    impl<T> Future for OneshotFuture<T> {
        type Output = T;

        fn poll(mut self: std::pin::Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Self::Output> {
            let mut guard = self.state.lock().unwrap();
            if let Some(value) = guard.value.take() {
                return Poll::Ready(value);
            }
            guard.waker = Some(cx.waker().clone());
            drop(guard);
            if let Some(started) = self.started.take() {
                let _ = started.send(());
            }
            Poll::Pending
        }
    }

    #[test]
    fn block_on_runs_a_future_that_is_woken_from_another_thread() {
        let state = Arc::new(Mutex::new(OneshotState::<u32> {
            value: None,
            waker: None,
        }));
        let (started, wait) = mpsc::channel::<()>();
        let worker_state = Arc::clone(&state);
        let worker = thread::spawn(move || {
            wait.recv().expect("the future is polled");
            thread::sleep(std::time::Duration::from_millis(20));
            let mut guard = worker_state.lock().unwrap();
            guard.value = Some(7);
            if let Some(waker) = guard.waker.take() {
                waker.wake();
            }
        });
        let value = block_on(OneshotFuture {
            state,
            started: Some(started),
        });
        assert_eq!(value, 7);
        worker.join().expect("the worker ends");
        assert_eq!(block_on(async { 1 + 1 }), 2);
    }

    #[test]
    fn match_route_prefers_static_segments_handles_head_and_reports_405() {
        #[derive(Clone, Copy, Debug, PartialEq, Eq)]
        enum Op {
            List,
            Create,
            Summary,
            Get,
        }
        let routes = [
            ("GET", "/api/items", Op::List),
            ("POST", "/api/items", Op::Create),
            ("GET", "/api/items/{id}", Op::Get),
            ("GET", "/api/items/summary", Op::Summary),
        ];

        assert_eq!(
            match_route(&routes, &Method::GET, "/api/items/summary"),
            RouteMatch::Matched {
                handler: Op::Summary,
                params: HashMap::new(),
            }
        );
        assert_eq!(
            match_route(&routes, &Method::GET, "/api/items/abc%20123"),
            RouteMatch::Matched {
                handler: Op::Get,
                params: HashMap::from([("id".to_owned(), "abc%20123".to_owned())]),
            }
        );
        assert_eq!(
            match_route(&routes, &Method::HEAD, "/api/items"),
            RouteMatch::Matched {
                handler: Op::List,
                params: HashMap::new(),
            }
        );
        assert_eq!(
            match_route(&routes, &Method::DELETE, "/api/items"),
            RouteMatch::MethodNotAllowed {
                allow: "GET, HEAD, POST".to_owned(),
            }
        );
        assert_eq!(
            match_route(&routes, &Method::GET, "/api/items/"),
            RouteMatch::NotFound
        );
        assert_eq!(
            match_route(&routes, &Method::GET, "/api/missing"),
            RouteMatch::NotFound
        );
    }

    #[test]
    fn decode_path_captures_decodes_valid_escapes_and_refuses_bad_ones() {
        let raw = HashMap::from([("id".to_owned(), "caf%C3%A9%2F1".to_owned())]);
        let decoded = decode_path_captures("/api/items/caf%C3%A9%2F1", raw).unwrap();
        assert_eq!(decoded.get("id").map(String::as_str), Some("caf\u{00e9}/1"));

        let bad = HashMap::from([("id".to_owned(), "%ZZ".to_owned())]);
        let err = decode_path_captures("/api/items/%ZZ", bad).unwrap_err();
        assert_eq!(err.status, StatusCode::BAD_REQUEST);
    }

    #[cfg(feature = "server")]
    #[test]
    fn handle_answers_a_whole_request_with_a_whole_response() {
        use axum::routing::{get, post};

        let router = Router::new()
            .route("/api/ping", get(|| async { "pong" }))
            .route(
                "/api/echo",
                post(|body: Bytes| async move { (StatusCode::CREATED, body) }),
            );
        let request = |method: &str, path: &str, body: &'static str| {
            Request::builder()
                .method(method)
                .uri(path)
                .body(Bytes::from_static(body.as_bytes()))
                .expect("a request")
        };
        // No runtime drives the router: block_on polls it where it stands.
        let pong = block_on(handle(&router, request("GET", "/api/ping", "")));
        assert_eq!(
            (pong.status(), pong.body().as_ref()),
            (StatusCode::OK, &b"pong"[..])
        );
        let echo = block_on(handle(&router, request("POST", "/api/echo", "hello")));
        assert_eq!(
            (echo.status(), echo.body().as_ref()),
            (StatusCode::CREATED, &b"hello"[..])
        );
        let missing = block_on(handle(&router, request("GET", "/api/none", "")));
        assert_eq!(missing.status(), StatusCode::NOT_FOUND);
    }
}
