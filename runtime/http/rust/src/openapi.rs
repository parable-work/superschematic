//! Serving a generated server's OpenAPI document and its documentation page,
//! as the generated Go server serves them.

#[cfg(feature = "server")]
use axum::response::IntoResponse;
#[cfg(feature = "server")]
use axum::routing::get;
#[cfg(feature = "server")]
use axum::Router;
use bytes::Bytes;
use http::header::{ALLOW, CONTENT_TYPE};
use http::{HeaderValue, Method, Response, StatusCode};
use serde_json::{json, Map, Value};
use std::fmt;
use std::sync::Arc;

use crate::mcp::{EndpointOptions, WebhookEndpointHandler};
use crate::{RateLimits, RouteGate};

/// The `info.version` a served document states when the service sets none,
/// the generated Go server's default.
pub const DEFAULT_OPENAPI_VERSION: &str = "1.0.0";

/// The server URL a served document states when the service sets none, the
/// generated Go server's default.
pub const DEFAULT_OPENAPI_BASE_URL: &str = "http://localhost:8080";

/// What a generated server's `build_router_with` mounts beside its routes,
/// and the rate limiters its routes take.
///
/// Two options are equal when their fields are and they share one
/// registry: `RateLimits` compares by identity, so a clone of an options
/// value is equal to it, while two `RouterOptions::default()` are not. The
/// MCP endpoint's confirmation store compares by identity too.
#[derive(Clone)]
pub struct RouterOptions {
    /// Serve the OpenAPI document at `GET /api/openapi.json` and its RapiDoc
    /// page at `GET /api/docs`. On by default, as in the generated Go server.
    pub serve_openapi: bool,
    /// The `info.version` the served document states.
    pub openapi_version: String,
    /// The URL of the one server the served document lists.
    pub openapi_base_url: String,
    /// The registry each `@rateLimit` route takes its operation's limiter
    /// from (D44, amended). A new one by default, so a router counts its
    /// clients alone; routers built from one registry, or from clones of
    /// one `RouterOptions`, share each operation's budget.
    pub rate_limits: RateLimits,
    /// The router serves with a transport under it, which is the case
    /// unless a host calls it with requests it holds whole (D116): each
    /// route then holds its `@rateLimit`, `@bodyLimit` and `@timeout`.
    /// Off, those are the host's, which has the socket, the clock and the
    /// store of counts they need.
    pub transport: bool,
    /// The MCP endpoint of an API with `outputs.api.mcp` on (D81, D116):
    /// its server info, its own rate limit and timeout, and the key and
    /// the store of its confirmations (D93). A router of an API with it
    /// off reads none of it.
    pub mcp: EndpointOptions,
    /// What serves the operations of an API's `@webhookEndpointOperations`
    /// set (#821): `mcp::WebhookEndpoints` over the API's database, which a
    /// generated server gives it, or a project's own. An API without the
    /// set reads none of it; one with it answers each of its operations
    /// with a 500 until it is given one.
    pub webhook_endpoints: Option<Arc<dyn WebhookEndpointHandler>>,
    /// What holds direct HTTP route calls made by an agent run token to the
    /// run's autonomy policy by each route's `@autonomy` (D158, #622).
    pub route_gate: Option<Arc<dyn RouteGate>>,
    /// The oldest version of each client the API serves (D143): a request
    /// whose `X-Client-Version` names a listed client at a lower version
    /// is answered 426 `client_too_old`, before any other step of its
    /// route. None by default, which serves every client. A generated
    /// EnvConfig reads it from `MIN_CLIENT_VERSIONS` for an API whose
    /// config says `clientVersions`.
    pub min_client_versions: crate::client_version::Minimums,
    /// Shared SSE subscription hub for `@subscribable` GET routes (#696), fed
    /// by Postgres `LISTEN` or SQLite commit bridges.
    pub subscriptions: crate::subscribe::SubscriptionHub,
    /// Optional runtime conformance trace sink (#928). When `None` on routers
    /// generated with `outputs.api.conformanceTrace: true`, the router checks
    /// `SUPERSCHEMATIC_CONFORMANCE_TRACE` once at build time.
    pub conformance_sink: Option<Arc<dyn crate::conformance::ConformanceSink>>,
}

impl fmt::Debug for RouterOptions {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("RouterOptions")
            .field("serve_openapi", &self.serve_openapi)
            .field("openapi_version", &self.openapi_version)
            .field("openapi_base_url", &self.openapi_base_url)
            .field("rate_limits", &self.rate_limits)
            .field("transport", &self.transport)
            .field("mcp", &self.mcp)
            .field(
                "webhook_endpoints",
                &self.webhook_endpoints.as_ref().map(|_| ".."),
            )
            .field("route_gate", &self.route_gate.as_ref().map(|_| ".."))
            .field("min_client_versions", &self.min_client_versions)
            .field("subscriptions", &self.subscriptions)
            .field(
                "conformance_sink",
                &self.conformance_sink.as_ref().map(|_| ".."),
            )
            .finish()
    }
}

impl PartialEq for RouterOptions {
    fn eq(&self, other: &Self) -> bool {
        let same_gate = match (&self.route_gate, &other.route_gate) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_sink = match (&self.conformance_sink, &other.conformance_sink) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_endpoints = match (&self.webhook_endpoints, &other.webhook_endpoints) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        same_gate
            && same_sink
            && same_endpoints
            && self.serve_openapi == other.serve_openapi
            && self.openapi_version == other.openapi_version
            && self.openapi_base_url == other.openapi_base_url
            && self.rate_limits == other.rate_limits
            && self.transport == other.transport
            && self.mcp == other.mcp
            && self.min_client_versions == other.min_client_versions
            && self.subscriptions == other.subscriptions
    }
}

impl Eq for RouterOptions {}

impl Default for RouterOptions {
    fn default() -> Self {
        Self {
            serve_openapi: true,
            openapi_version: DEFAULT_OPENAPI_VERSION.to_owned(),
            openapi_base_url: DEFAULT_OPENAPI_BASE_URL.to_owned(),
            rate_limits: RateLimits::new(),
            transport: true,
            mcp: EndpointOptions::default(),
            webhook_endpoints: None,
            route_gate: None,
            min_client_versions: crate::client_version::Minimums::default(),
            subscriptions: crate::subscribe::SubscriptionHub::new(),
            conformance_sink: None,
        }
    }
}

/// The document a build wrote, with `info.version` and the server list the
/// running service states in place of the build's placeholders. A document
/// that does not parse is served as it is, as the Go server serves it.
pub fn openapi_document(raw: &str, version: &str, base_url: &str) -> String {
    let Ok(Value::Object(mut document)) = serde_json::from_str::<Value>(raw) else {
        return raw.to_owned();
    };
    let info = document
        .entry("info")
        .or_insert_with(|| Value::Object(Map::new()));
    if !info.is_object() {
        *info = Value::Object(Map::new());
    }
    if let Value::Object(info) = info {
        info.insert("version".to_owned(), Value::String(version.to_owned()));
    }
    document.insert(
        "servers".to_owned(),
        json!([{"url": base_url, "description": "Runtime server"}]),
    );
    serde_json::to_string_pretty(&Value::Object(document)).unwrap_or_else(|_| raw.to_owned())
}

/// The RapiDoc page that renders `/api/openapi.json`, as the generated Go
/// server's `/api/docs` does.
pub fn rapidoc_html(title: &str) -> String {
    let title = escape_html(title);
    format!(
        r##"<!doctype html>
<html>
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{title} API Documentation</title>
  <script type="module" src="https://unpkg.com/rapidoc/dist/rapidoc-min.js"></script>
</head>
<body>
  <rapi-doc
    spec-url="/api/openapi.json"
    theme="dark"
    bg-color="#1a1a1a"
    text-color="#f0f0f0"
    primary-color="#4a9eff"
    header-color="#1a1a1a"
    nav-bg-color="#2d2d2d"
    nav-text-color="#f0f0f0"
    nav-hover-bg-color="#3d3d3d"
    nav-hover-text-color="#ffffff"
    nav-accent-color="#4a9eff"
    render-style="read"
    show-header="true"
    allow-authentication="true"
    persist-auth="true"
    allow-server-selection="true"
    allow-api-list-style-selection="false"
    fill-request-fields-with-example="true"
    show-method-in-nav-bar="as-colored-block"
    use-path-in-nav-bar="false"
    schema-style="table"
    schema-expand-level="2"
    schema-description-expanded="true"
    default-schema-tab="model"
    response-area-height="400px"
    regular-font="'Open Sans', sans-serif"
    mono-font="'Roboto Mono', monospace"
    font-size="default"
  >
    <div slot="nav-logo" style="padding: 20px; text-align: center;">
      <h2 style="margin: 0; color: #4a9eff;">{title}</h2>
      <p style="margin: 5px 0 0 0; color: #999; font-size: 14px;">API Documentation</p>
    </div>
  </rapi-doc>
</body>
</html>"##
    )
}

/// Answers `GET`/`HEAD` requests to `/api/openapi.json` and `/api/docs` without
/// axum, or returns `None` when `options.serve_openapi` is off or `path` is
/// neither route. Other methods on those paths answer 405 with `Allow: GET, HEAD`.
pub fn handle_openapi(
    raw: &str,
    title: &str,
    options: &RouterOptions,
    method: &Method,
    path: &str,
) -> Option<Response<Bytes>> {
    if !options.serve_openapi {
        return None;
    }
    let (content_type, body) = match path {
        "/api/openapi.json" => (
            "application/json",
            openapi_document(raw, &options.openapi_version, &options.openapi_base_url),
        ),
        "/api/docs" => ("text/html; charset=utf-8", rapidoc_html(title)),
        _ => return None,
    };
    if method != Method::GET && method != Method::HEAD {
        let mut response = Response::new(Bytes::new());
        *response.status_mut() = StatusCode::METHOD_NOT_ALLOWED;
        response
            .headers_mut()
            .insert(ALLOW, HeaderValue::from_static("GET, HEAD"));
        return Some(response);
    }
    let payload = if method == Method::HEAD {
        Bytes::new()
    } else {
        Bytes::from(body)
    };
    let mut response = Response::new(payload);
    *response.status_mut() = StatusCode::OK;
    response
        .headers_mut()
        .insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
    Some(response)
}

/// A router serving `raw` at `GET /api/openapi.json`, with the version and
/// server URL of `options`, and its RapiDoc page titled `title` at
/// `GET /api/docs`. Empty when `options.serve_openapi` is off.
#[cfg(feature = "server")]
pub fn openapi_router(raw: &str, title: &str, options: &RouterOptions) -> Router {
    if !options.serve_openapi {
        return Router::new();
    }
    let document = openapi_document(raw, &options.openapi_version, &options.openapi_base_url);
    let page = rapidoc_html(title);
    Router::new()
        .route(
            "/api/openapi.json",
            get(move || {
                let document = document.clone();
                async move { ([(CONTENT_TYPE, "application/json")], document).into_response() }
            }),
        )
        .route(
            "/api/docs",
            get(move || {
                let page = page.clone();
                async move { ([(CONTENT_TYPE, "text/html; charset=utf-8")], page).into_response() }
            }),
        )
}

fn escape_html(text: &str) -> String {
    text.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
}

#[cfg(test)]
mod tests {
    use super::*;

    const RAW: &str = r#"{"openapi":"3.0.3","info":{"title":"shop","version":"__OPENAPI_VERSION__"},"servers":[{"url":"__OPENAPI_BASE_URL__"}],"paths":{}}"#;

    #[test]
    fn the_document_states_the_running_version_and_server() {
        let document: Value =
            serde_json::from_str(&openapi_document(RAW, "2.3.4", "https://api.example")).unwrap();
        assert_eq!(document["info"]["version"], "2.3.4");
        assert_eq!(document["info"]["title"], "shop");
        assert_eq!(
            document["servers"],
            json!([{"url": "https://api.example", "description": "Runtime server"}])
        );
        assert_eq!(openapi_document("not json", "1", "x"), "not json");
        let without_info: Value =
            serde_json::from_str(&openapi_document(r#"{"info":7}"#, "1.0.0", "x")).unwrap();
        assert_eq!(without_info["info"], json!({"version": "1.0.0"}));
    }

    #[test]
    fn options_are_equal_when_they_share_their_registry() {
        let options = RouterOptions::default();
        assert_eq!(options, options.clone());
        assert_ne!(RouterOptions::default(), RouterOptions::default());
        let shared = RouterOptions {
            serve_openapi: false,
            ..options.clone()
        };
        assert_ne!(options, shared, "the fields still count");
        assert_eq!(
            options,
            RouterOptions {
                serve_openapi: true,
                ..shared
            }
        );
    }

    #[test]
    fn the_page_escapes_its_title() {
        let page = rapidoc_html("a<b>");
        assert!(page.contains("<title>a&lt;b&gt; API Documentation</title>"));
        assert!(page.contains(r#"spec-url="/api/openapi.json""#));
    }

    #[test]
    fn handle_openapi_serves_document_and_docs_directly() {
        let opts = RouterOptions::default();
        let doc_resp = handle_openapi(RAW, "shop", &opts, &Method::GET, "/api/openapi.json")
            .expect("serves document");
        assert_eq!(doc_resp.status(), StatusCode::OK);
        assert_eq!(doc_resp.headers()[CONTENT_TYPE], "application/json");
        let document: Value = serde_json::from_slice(doc_resp.body()).unwrap();
        assert_eq!(document["info"]["version"], DEFAULT_OPENAPI_VERSION);

        let docs_resp =
            handle_openapi(RAW, "shop", &opts, &Method::GET, "/api/docs").expect("serves docs");
        assert_eq!(docs_resp.status(), StatusCode::OK);
        assert_eq!(
            docs_resp.headers()[CONTENT_TYPE],
            "text/html; charset=utf-8"
        );

        let wrong_method = handle_openapi(RAW, "shop", &opts, &Method::POST, "/api/openapi.json")
            .expect("405 on POST");
        assert_eq!(wrong_method.status(), StatusCode::METHOD_NOT_ALLOWED);

        let off = RouterOptions {
            serve_openapi: false,
            ..RouterOptions::default()
        };
        assert!(handle_openapi(RAW, "shop", &off, &Method::GET, "/api/openapi.json").is_none());
    }

    #[cfg(feature = "server")]
    mod server_tests {
        use axum::body::Body;
        use axum::http::{Request, StatusCode};
        use http_body_util::BodyExt;
        use tower::ServiceExt;

        use super::super::*;
        use super::RAW;

        async fn get(router: Router, path: &str) -> (StatusCode, String, String) {
            let response = router
                .oneshot(Request::get(path).body(Body::empty()).unwrap())
                .await
                .unwrap();
            let status = response.status();
            let content_type = response
                .headers()
                .get(CONTENT_TYPE)
                .map(|v| v.to_str().unwrap().to_owned())
                .unwrap_or_default();
            let body = response.into_body().collect().await.unwrap().to_bytes();
            (
                status,
                content_type,
                String::from_utf8(body.to_vec()).unwrap(),
            )
        }

        #[tokio::test]
        async fn the_router_serves_the_document_and_the_page() {
            let router = openapi_router(RAW, "shop", &RouterOptions::default());
            let (status, content_type, body) = get(router.clone(), "/api/openapi.json").await;
            assert_eq!(status, StatusCode::OK);
            assert_eq!(content_type, "application/json");
            let document: Value = serde_json::from_str(&body).unwrap();
            assert_eq!(document["info"]["version"], DEFAULT_OPENAPI_VERSION);
            assert_eq!(document["servers"][0]["url"], DEFAULT_OPENAPI_BASE_URL);
            let (status, content_type, body) = get(router, "/api/docs").await;
            assert_eq!(status, StatusCode::OK);
            assert_eq!(content_type, "text/html; charset=utf-8");
            assert!(body.contains("<rapi-doc"));

            let off = RouterOptions {
                serve_openapi: false,
                ..RouterOptions::default()
            };
            let (status, _, _) = get(openapi_router(RAW, "shop", &off), "/api/openapi.json").await;
            assert_eq!(status, StatusCode::NOT_FOUND);
        }
    }
}
