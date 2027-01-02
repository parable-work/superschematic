//! The cross-origin requests a static site's browser makes to the APIs it
//! calls (D55, section 8.10 of `docs/stack-model.md`), the twin of the Go
//! runtime's `cors` package and the TypeScript runtime's `corsHandler`.
//! Each API a site calls has a CORS field in a stack, the origins of the
//! sites that call it, which [`crate::stackconfig::load_cors`] reads; its
//! server answers CORS for those origins, with credentials, the
//! `Authorization` header and the methods the API's operations use.
//!
//! It answers no other origin itself: a preflight from one reaches the
//! API's router, whose identity runtime (`identity::CorsLayer`, with the
//! `identity` feature) answers its config's trusted origins (D55,
//! amended). So an API that a site calls and that serves the user model
//! answers both the site and the origins its identity config trusts.
//!
//! [`Policy::decide`] is the decision, which the vectors in
//! `runtime/http/testdata/cors_parity.json` hold to Go's and TypeScript's.
//! [`SiteCorsLayer`] applies it around a server's router, for each API the
//! server serves ([`Api`]), the API a request is by the operations whose
//! routes take it:
//!
//! ```ignore
//! let shop = stackconfig::load_cors("SHOP_API_CORS")?;
//! let router = router.layer(cors::SiteCorsLayer::new(vec![cors::Api::new(
//!     &shop,
//!     shop_api::operations::ALL,
//! )]));
//! ```

use std::collections::BTreeMap;
#[cfg(feature = "server")]
use std::convert::Infallible;
#[cfg(feature = "server")]
use std::future::Future;
#[cfg(feature = "server")]
use std::pin::Pin;
#[cfg(feature = "server")]
use std::sync::Arc;
#[cfg(feature = "server")]
use std::task::{Context, Poll};

#[cfg(feature = "server")]
use axum::extract::Request;
#[cfg(feature = "server")]
use axum::response::{IntoResponse, Response};
use http::header::{ACCESS_CONTROL_REQUEST_METHOD, ORIGIN};
#[cfg(feature = "server")]
use http::StatusCode;
use http::{HeaderMap, HeaderName, HeaderValue, Method};

use crate::stackconfig;
use crate::OperationInfo;

/// The request headers a site's browser may send an API: what the generated
/// SDKs send, the end user's token in `Authorization` among them, the key of
/// an `@idempotent` operation (D140), a share link's token (#1360) and the
/// client's name and version (D143). A service credential never travels from
/// a browser, so `Service-Authorization` is not one.
pub const ALLOWED_HEADERS: [&str; 6] = [
    "Accept",
    "Authorization",
    "Content-Type",
    "Idempotency-Key",
    "Share-Link",
    "X-Client-Version",
];

/// The answer headers a site's script may read beyond those a browser always
/// shows it: `Idempotent-Replay`, which says an `@idempotent` operation's
/// answer is the kept one, and `Retry-After`, which the 409 of a call still
/// running and a 429 carry (D140).
pub const EXPOSED_HEADERS: [&str; 2] = ["Idempotent-Replay", "Retry-After"];

/// How long, in seconds, a browser may keep a preflight's answer.
pub const MAX_AGE: u32 = 600;

/// The `Vary` of an answer to a request with an `Origin`.
pub const VARY: &str = "Origin";

/// The `Vary` of an answer to a preflight.
pub const PREFLIGHT_VARY: &str =
    "Origin, Access-Control-Request-Method, Access-Control-Request-Headers";

/// One API's CORS: the origins of the sites that call it, as its CORS field
/// lists them, and the methods its operations use.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Policy {
    /// The origins the API answers, `<scheme>://<host>[:<port>]` each,
    /// compared exactly. None answers no CORS at all.
    pub origins: Vec<String>,
    /// The HTTP methods of the API's operations, in upper case, which a
    /// preflight's answer allows.
    pub methods: Vec<String>,
}

/// What a request's CORS check decides.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Decision {
    /// An `OPTIONS` request with an `Origin` and an
    /// `Access-Control-Request-Method`.
    pub preflight: bool,
    /// A preflight from an origin the policy lists, which the server
    /// answers itself with 204 and the headers alone. Any other request
    /// reaches the API with the headers, a preflight from an origin the
    /// policy does not list included, so a CORS check of the API's own,
    /// the identity runtime's for its trusted origins, answers it.
    pub answer: bool,
    /// The headers the answer carries, by canonical name; none for a
    /// request without an `Origin`.
    pub headers: BTreeMap<&'static str, String>,
}

/// A request header's first value, empty when it is absent.
fn first<'a>(headers: &'a HeaderMap, name: &HeaderName) -> &'a [u8] {
    headers.get(name).map_or(&[], HeaderValue::as_bytes)
}

/// Whether a request with `method` and `headers` is a CORS preflight:
/// `OPTIONS` with an `Origin` and an `Access-Control-Request-Method`.
pub fn is_preflight(method: &Method, headers: &HeaderMap) -> bool {
    method == Method::OPTIONS
        && !first(headers, &ORIGIN).is_empty()
        && !first(headers, &ACCESS_CONTROL_REQUEST_METHOD).is_empty()
}

impl Policy {
    /// The policy of an API whose CORS field is `cors` and whose operations
    /// are `operations`: the field's origins and [`methods`].
    pub fn new(cors: &stackconfig::Cors, operations: &[OperationInfo]) -> Self {
        Policy {
            origins: cors.origins.clone(),
            methods: methods(operations),
        }
    }

    /// Decides a request's CORS, as Go's `Policy.Decide` does. A request
    /// with no `Origin` gets no header. One with an `Origin` the policy
    /// lists gets `Access-Control-Allow-Origin` with that origin and
    /// `Access-Control-Allow-Credentials`; its preflight is the server's to
    /// answer, and gets the methods, the headers and the max age too, and
    /// any other request of it gets `Access-Control-Expose-Headers`. One
    /// with an `Origin` the policy does not list gets `Vary` alone and is
    /// not the server's to answer, a preflight included: the API answers
    /// it, and unless a CORS check of its own allows the origin, the
    /// browser refuses the answer.
    pub fn decide(&self, method: &Method, headers: &HeaderMap) -> Decision {
        let preflight = is_preflight(method, headers);
        let mut decision = Decision {
            preflight,
            ..Decision::default()
        };
        let origin = first(headers, &ORIGIN);
        if origin.is_empty() {
            return decision;
        }
        let vary = if preflight { PREFLIGHT_VARY } else { VARY };
        decision.headers.insert("Vary", vary.to_string());
        let Some(origin) = self.origins.iter().find(|o| o.as_bytes() == origin) else {
            return decision;
        };
        let headers = &mut decision.headers;
        headers.insert("Access-Control-Allow-Origin", origin.clone());
        headers.insert("Access-Control-Allow-Credentials", "true".to_string());
        if preflight {
            decision.answer = true;
            headers.insert("Access-Control-Allow-Methods", self.methods.join(", "));
            headers.insert("Access-Control-Allow-Headers", ALLOWED_HEADERS.join(", "));
            headers.insert("Access-Control-Max-Age", MAX_AGE.to_string());
        } else {
            headers.insert("Access-Control-Expose-Headers", EXPOSED_HEADERS.join(", "));
        }
        decision
    }
}

/// The methods of `operations`, upper case, each once, in order: what an
/// API's [`Policy`] allows, as TypeScript's `corsMethods` lists them.
pub fn methods(operations: &[OperationInfo]) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    for operation in operations {
        let method = operation.method.to_ascii_uppercase();
        if !out.contains(&method) {
            out.push(method);
        }
    }
    out
}

// A literal segment matches exactly, including the empty segment on
// either side of a slash. None denotes a nonempty parameter segment.
fn segments(pattern: &str) -> impl Iterator<Item = Option<&str>> {
    pattern.split('/').map(|part| {
        let parameter = part.len() > 2 && part.starts_with('{') && part.ends_with('}');
        (!parameter).then_some(part)
    })
}

fn takes_path<'a>(pattern: impl Iterator<Item = Option<&'a str>>, path: &str) -> bool {
    let mut parts = path.split('/');
    for expected in pattern {
        match (expected, parts.next()) {
            (None, Some(part)) if !part.is_empty() => {}
            (Some(literal), Some(part)) if literal == part => {}
            _ => return false,
        }
    }
    parts.next().is_none()
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct Route {
    method: String,
    segments: Vec<Option<String>>,
}

impl Route {
    fn new(method: &str, path: &str) -> Self {
        Route {
            method: method.to_ascii_uppercase(),
            segments: segments(path).map(|s| s.map(str::to_owned)).collect(),
        }
    }
}

/// One API's operation routes, compiled when the server builds its router.
/// Dispatch and CORS both check the method before inspecting the path.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Routes(Vec<Route>);

impl Routes {
    /// Compile the generated `operations::ALL` once.
    pub fn of(operations: &[OperationInfo]) -> Self {
        Self(
            operations
                .iter()
                .map(|op| Route::new(op.method, op.path))
                .collect(),
        )
    }

    /// Whether any route takes this method and path without decoding captures.
    pub fn takes(&self, method: &str, path: &str) -> bool {
        self.0.iter().any(|route| {
            route.method.eq_ignore_ascii_case(method)
                && takes_path(route.segments.iter().map(Option::as_deref), path)
        })
    }
}

/// Whether one of `operations` takes `method` on `path`, as TypeScript's
/// `matchOperations` decides. For repeated queries use [`Routes::of`].
pub fn match_operations(operations: &[OperationInfo], method: &str, path: &str) -> bool {
    operations
        .iter()
        .any(|op| op.method.eq_ignore_ascii_case(method) && takes_path(segments(op.path), path))
}

/// One API a server serves, with its policy and the routes its operations
/// take; [`Api::any`] takes every request.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Api {
    policy: Policy,
    routes: Option<Routes>,
}

impl Api {
    /// The API whose CORS field is `cors` and whose operations are
    /// `operations`, the generated `operations::ALL`: its policy is
    /// [`Policy::new`], and it takes the requests its operations' routes
    /// take.
    pub fn new(cors: &stackconfig::Cors, operations: &[OperationInfo]) -> Self {
        Api::with_policy(Policy::new(cors, operations), operations)
    }

    /// The API of `policy`, taking the requests the routes of `operations`
    /// take.
    pub fn with_policy(policy: Policy, operations: &[OperationInfo]) -> Self {
        Api {
            policy,
            routes: Some(Routes::of(operations)),
        }
    }

    /// The API of `policy`, taking the requests on `routes`, each a method
    /// and a path with `{param}` captures: routes a server mounts beside
    /// an API's operations, as the engine's are (D58), whose policy lists
    /// their methods.
    pub fn with_routes<M, P>(policy: Policy, routes: impl IntoIterator<Item = (M, P)>) -> Self
    where
        M: AsRef<str>,
        P: AsRef<str>,
    {
        Api {
            policy,
            routes: Some(Routes(
                routes
                    .into_iter()
                    .map(|(method, path)| Route::new(method.as_ref(), path.as_ref()))
                    .collect(),
            )),
        }
    }

    /// The API of `policy`, taking every request: a server that serves one
    /// API, or a test.
    pub fn any(policy: Policy) -> Self {
        Api {
            policy,
            routes: None,
        }
    }

    /// Its policy.
    pub fn policy(&self) -> &Policy {
        &self.policy
    }

    /// Whether the API's routes take `method` on `path`.
    pub fn takes(&self, method: &str, path: &str) -> bool {
        self.routes
            .as_ref()
            .is_none_or(|routes| routes.takes(method, path))
    }
}

/// Answers CORS for the APIs a server serves, around its router, as Go's
/// `cors.Handler` does. A request with an `Origin` is the first API's whose
/// routes take it, by the method a preflight asks for in place of
/// `OPTIONS`: a preflight from an origin its policy lists is answered here,
/// 204 with the policy's headers, and any other request it takes reaches
/// the router, whose answer gets the policy's headers where it set none
/// itself. A preflight from an origin the policy does not list is one of
/// those, which the router answers, through the identity runtime's CORS for
/// a trusted origin. A request no API takes reaches the router as it is.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
pub struct SiteCorsLayer {
    apis: Arc<[Api]>,
}

#[cfg(feature = "server")]
impl SiteCorsLayer {
    pub fn new(apis: Vec<Api>) -> Self {
        SiteCorsLayer { apis: apis.into() }
    }
}

#[cfg(feature = "server")]
impl<S> tower_layer::Layer<S> for SiteCorsLayer {
    type Service = SiteCors<S>;

    fn layer(&self, inner: S) -> Self::Service {
        SiteCors {
            inner,
            apis: Arc::clone(&self.apis),
        }
    }
}

/// The service [`SiteCorsLayer`] wraps a router's in.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
pub struct SiteCors<S> {
    inner: S,
    apis: Arc<[Api]>,
}

#[cfg(feature = "server")]
impl<S> tower_service::Service<Request> for SiteCors<S>
where
    S: tower_service::Service<Request, Response = Response, Error = Infallible>
        + Clone
        + Send
        + 'static,
    S::Future: Send + 'static,
{
    type Response = Response;
    type Error = Infallible;
    type Future = Pin<Box<dyn Future<Output = Result<Response, Infallible>> + Send>>;

    fn poll_ready(&mut self, cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        self.inner.poll_ready(cx)
    }

    fn call(&mut self, request: Request) -> Self::Future {
        let clone = self.inner.clone();
        let mut inner = std::mem::replace(&mut self.inner, clone);
        let decision = self.decide(&request);
        let Some(decision) = decision else {
            return Box::pin(inner.call(request));
        };
        if decision.answer {
            let mut response = StatusCode::NO_CONTENT.into_response();
            set_headers(response.headers_mut(), &decision.headers, true);
            return Box::pin(async move { Ok(response) });
        }
        Box::pin(async move {
            let mut response = inner.call(request).await?;
            set_headers(response.headers_mut(), &decision.headers, false);
            Ok(response)
        })
    }
}

#[cfg(feature = "server")]
impl<S> SiteCors<S> {
    /// The decision of the API that takes `request`, or `None` for a
    /// request without an `Origin` or one no API takes.
    fn decide(&self, request: &Request) -> Option<Decision> {
        let headers = request.headers();
        if first(headers, &ORIGIN).is_empty() {
            return None;
        }
        let method = if is_preflight(request.method(), headers) {
            std::str::from_utf8(first(headers, &ACCESS_CONTROL_REQUEST_METHOD)).ok()?
        } else {
            request.method().as_str()
        };
        let path = request.uri().path();
        let api = self.apis.iter().find(|api| api.takes(method, path))?;
        Some(api.policy.decide(request.method(), headers))
    }
}

/// Sets a decision's headers on an answer: each in place of what is there
/// for the answer the layer makes, and only where the router set none on
/// one it made, so a CORS check of the API's own keeps its answer.
#[cfg(feature = "server")]
fn set_headers(headers: &mut HeaderMap, decided: &BTreeMap<&'static str, String>, replace: bool) {
    for (name, value) in decided {
        let (Ok(name), Ok(value)) = (
            HeaderName::from_bytes(name.as_bytes()),
            HeaderValue::from_str(value),
        ) else {
            continue;
        };
        if replace {
            headers.insert(name, value);
        } else {
            headers.entry(name).or_insert(value);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[cfg(feature = "server")]
    use axum::body::Body;
    #[cfg(feature = "server")]
    use axum::routing::{get, post};
    #[cfg(feature = "server")]
    use axum::Router;
    #[cfg(feature = "server")]
    use tower::ServiceExt;

    fn operation(method: &'static str, path: &'static str) -> OperationInfo {
        OperationInfo {
            namespace: "Shop",
            name: "op",
            method,
            path,
            requires_auth: false,
            permissions: &[],
            require_ownership: false,
            manual: false,
            rate_limit: None,
            body_limit: None,
            service: None,
        }
    }

    #[test]
    fn a_path_parameter_takes_one_segment() {
        let operations = [
            operation("GET", "/api/products"),
            operation("POST", "/api/carts/{cartId}/lines"),
        ];
        assert!(match_operations(&operations, "POST", "/api/carts/42/lines"));
        assert!(match_operations(&operations, "post", "/api/carts/42/lines"));
        assert!(!match_operations(
            &operations,
            "POST",
            "/api/carts/42/43/lines"
        ));
        assert!(!match_operations(&operations, "POST", "/api/carts//lines"));
        assert!(!match_operations(&operations, "GET", "/api/carts/42/lines"));
        assert!(match_operations(&operations, "GET", "/api/products"));
        assert!(!match_operations(&operations, "GET", "/api/products/"));
        assert!(!match_operations(&operations, "GET", "/api"));
    }

    #[test]
    fn compiled_routes_match_one_off_checks_and_site_cors() {
        let operations = [
            operation("get", "/items/{id}"),
            operation("POST", "/items/"),
            operation("PUT", "/items/{}/edit"),
        ];
        let routes = Routes::of(&operations);
        assert_eq!(
            Routes::of(&[operation("get", "/items")]),
            Routes::of(&[operation("GET", "/items")]),
        );
        let api = Api::with_policy(Policy::default(), &operations);
        for (method, path, expected) in [
            ("GET", "/items/42", true),
            ("get", "/items/a%2Fb", true),
            ("GET", "/items/42/", false),
            ("GET", "/items/", false),
            ("post", "/items/", true),
            ("POST", "/items", false),
            ("HEAD", "/items/42", false),
            ("PUT", "/items/{}/edit", true),
            ("PUT", "/items/x/edit", false),
        ] {
            assert_eq!(routes.takes(method, path), expected, "{method} {path}");
            assert_eq!(api.takes(method, path), expected);
            assert_eq!(match_operations(&operations, method, path), expected);
        }
    }

    #[test]
    fn an_api_of_routes_takes_their_methods_and_paths() {
        let api = Api::with_routes(
            Policy::default(),
            [
                ("GET", "/engine/shop/namespaces/{namespace}/schemas"),
                (
                    "post",
                    "/engine/shop/namespaces/{namespace}/schemas/{name}/instances",
                ),
            ],
        );
        assert!(api.takes("GET", "/engine/shop/namespaces/shop/schemas"));
        assert!(api.takes(
            "POST",
            "/engine/shop/namespaces/shop/schemas/Ticket/instances"
        ));
        assert!(!api.takes("POST", "/engine/shop/namespaces/shop/schemas"));
        assert!(!api.takes("GET", "/api/products"));
    }

    #[test]
    fn the_methods_of_the_operations_each_once() {
        let operations = [
            operation("GET", "/api/products"),
            operation("POST", "/api/carts/{cartId}/lines"),
            operation("get", "/api/products/{id}"),
        ];
        assert_eq!(methods(&operations), ["GET", "POST"]);
        let policy = Policy::new(
            &stackconfig::Cors {
                origins: vec!["https://a.dev".to_string()],
            },
            &operations,
        );
        assert_eq!(policy.methods, ["GET", "POST"]);
        assert_eq!(policy.origins, ["https://a.dev"]);
    }

    #[cfg(feature = "server")]
    async fn send(
        app: &Router,
        method: &str,
        path: &str,
        origin: &str,
        ask: Option<&str>,
    ) -> Response {
        let mut request = http::Request::builder()
            .method(method)
            .uri(path)
            .header("Origin", origin);
        if let Some(ask) = ask {
            request = request.header("Access-Control-Request-Method", ask);
        }
        app.clone()
            .oneshot(request.body(Body::empty()).unwrap())
            .await
            .unwrap()
    }

    #[cfg(feature = "server")]
    fn allowed(response: &Response) -> Option<&str> {
        response
            .headers()
            .get("access-control-allow-origin")
            .map(|value| value.to_str().unwrap())
    }

    /// Go's `TestHandlerPicksTheAPIThatTakesTheRequest`.
    #[cfg(feature = "server")]
    #[tokio::test]
    async fn a_request_is_the_first_api_whose_routes_take_it() {
        let policy = |origin: &str, method: &str| Policy {
            origins: vec![origin.to_string()],
            methods: vec![method.to_string()],
        };
        let app = Router::new()
            .route("/api/a", get(|| async { "a" }))
            .route("/api/b", post(|| async { "b" }))
            .route("/api/c", get(|| async { "c" }).options(|| async { "c" }))
            .layer(SiteCorsLayer::new(vec![
                Api::with_policy(
                    policy("https://a.dev", "GET"),
                    &[operation("GET", "/api/a")],
                ),
                Api::with_policy(
                    policy("https://b.dev", "POST"),
                    &[operation("POST", "/api/b")],
                ),
            ]));
        let cases = [
            (
                "a's preflight from a",
                "OPTIONS",
                "/api/a",
                "https://a.dev",
                Some("GET"),
                StatusCode::NO_CONTENT,
                Some("https://a.dev"),
            ),
            (
                "b's preflight from a",
                "OPTIONS",
                "/api/b",
                "https://a.dev",
                Some("POST"),
                StatusCode::METHOD_NOT_ALLOWED,
                None,
            ),
            (
                "b's preflight from b",
                "OPTIONS",
                "/api/b",
                "https://b.dev",
                Some("POST"),
                StatusCode::NO_CONTENT,
                Some("https://b.dev"),
            ),
            (
                "b's request from b",
                "POST",
                "/api/b",
                "https://b.dev",
                None,
                StatusCode::OK,
                Some("https://b.dev"),
            ),
            (
                "a preflight neither takes",
                "OPTIONS",
                "/api/c",
                "https://a.dev",
                Some("GET"),
                StatusCode::OK,
                None,
            ),
        ];
        for (name, method, path, origin, ask, status, want) in cases {
            let response = send(&app, method, path, origin, ask).await;
            assert_eq!(response.status(), status, "{name}");
            assert_eq!(allowed(&response), want, "{name}");
        }
        let unlisted = send(&app, "OPTIONS", "/api/b", "https://a.dev", Some("POST")).await;
        assert_eq!(unlisted.headers()["vary"], PREFLIGHT_VARY);
        let neither = send(&app, "OPTIONS", "/api/c", "https://a.dev", Some("GET")).await;
        assert!(neither.headers().get("vary").is_none());
    }

    /// Go's `TestHandlerLeavesTheIdentityRuntimeItsTrustedOrigins`: an API
    /// that a site calls and whose identity config trusts another origin
    /// answers both, the site layer around the router and the identity
    /// runtime's CORS on it.
    #[cfg(all(feature = "server", feature = "identity"))]
    #[tokio::test]
    async fn the_identity_runtime_answers_its_trusted_origins() {
        const SITE: &str = "https://shop-web.acme.dev";
        const TRUSTED: &str = "https://admin.acme.dev";
        const OTHER: &str = "https://evil.example";
        let operations = [
            operation("GET", "/api/products"),
            operation("POST", "/api/auth/login"),
        ];
        let site = stackconfig::Cors {
            origins: vec![SITE.to_string()],
        };
        let app = Router::new()
            .route("/api/products", get(|| async { "ok" }))
            .route("/api/auth/login", post(|| async { "ok" }))
            .layer(crate::identity::CorsLayer::new(vec![TRUSTED.to_string()]))
            .layer(SiteCorsLayer::new(vec![Api::new(&site, &operations)]));
        let preflight = |origin: &'static str| {
            let app = app.clone();
            async move {
                let request = http::Request::builder()
                    .method("OPTIONS")
                    .uri("/api/auth/login")
                    .header("Origin", origin)
                    .header("Access-Control-Request-Method", "POST")
                    .header("Access-Control-Request-Headers", "content-type")
                    .body(Body::empty())
                    .unwrap();
                app.oneshot(request).await.unwrap()
            }
        };
        let header = |response: &Response, name: &str| {
            response
                .headers()
                .get(name)
                .map(|value| value.to_str().unwrap().to_string())
        };

        let response = preflight(SITE).await;
        assert_eq!(response.status(), StatusCode::NO_CONTENT);
        assert_eq!(allowed(&response), Some(SITE));
        assert_eq!(
            header(&response, "access-control-allow-methods").as_deref(),
            Some("GET, POST")
        );
        assert_eq!(
            header(&response, "access-control-allow-headers").as_deref(),
            Some("Accept, Authorization, Content-Type, Idempotency-Key, Share-Link, X-Client-Version")
        );

        let response = preflight(TRUSTED).await;
        assert_eq!(response.status(), StatusCode::NO_CONTENT);
        assert_eq!(allowed(&response), Some(TRUSTED));
        assert_eq!(
            header(&response, "access-control-allow-credentials").as_deref(),
            Some("true")
        );
        assert_eq!(
            header(&response, "access-control-allow-methods").as_deref(),
            Some("POST")
        );
        assert_eq!(
            header(&response, "access-control-allow-headers").as_deref(),
            Some("content-type")
        );

        for origin in [SITE, TRUSTED] {
            let response = send(&app, "GET", "/api/products", origin, None).await;
            assert_eq!(response.status(), StatusCode::OK, "{origin}");
            assert_eq!(allowed(&response), Some(origin));
            assert_eq!(
                header(&response, "access-control-allow-credentials").as_deref(),
                Some("true")
            );
        }

        let response = preflight(OTHER).await;
        assert_eq!(response.status(), StatusCode::METHOD_NOT_ALLOWED);
        assert_eq!(allowed(&response), None);
        let response = send(&app, "GET", "/api/products", OTHER, None).await;
        assert_eq!(response.status(), StatusCode::OK);
        assert_eq!(allowed(&response), None);
        assert_eq!(header(&response, "vary").as_deref(), Some("Origin"));
    }
}
