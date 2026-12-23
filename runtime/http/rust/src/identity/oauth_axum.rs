//! The OAuth 2.1 authorization server's Axum routes (#695), mirroring
//! `oauth-hono.ts` in the TypeScript runtime:
//!
//! - Discovery documents at the origin's root:
//!   `GET /.well-known/oauth-protected-resource` (and `/{*rest}`),
//!   `GET /.well-known/oauth-authorization-server` (and `/{*rest}`),
//!   `GET /.well-known/openid-configuration` (and `/{*rest}`).
//! - Protocol endpoints: `GET`/`POST /oauth/authorize`, `POST /oauth/token`,
//!   `POST /oauth/revoke`, and `POST /oauth/register` (when registration is
//!   enabled).
//! - Default consent page: `GET /oauth/consent` (when `consent_path` is not
//!   configured).

use std::sync::Arc;

use aws_lc_rs::rand::{SecureRandom, SystemRandom};
#[cfg(feature = "server")]
use axum::body::Body;
#[cfg(feature = "server")]
use axum::extract::Request;
#[cfg(feature = "server")]
use axum::middleware::from_fn;
#[cfg(feature = "server")]
use axum::routing::{get, post};
#[cfg(feature = "server")]
use axum::Router;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use bytes::Bytes;
use http::header::{
    ACCESS_CONTROL_ALLOW_ORIGIN, ALLOW, AUTHORIZATION, CACHE_CONTROL, CONTENT_SECURITY_POLICY,
    CONTENT_TYPE, LOCATION, PRAGMA, REFERRER_POLICY, X_CONTENT_TYPE_OPTIONS, X_FRAME_OPTIONS,
};
use http::request::Parts;
use http::{HeaderMap, HeaderValue, Method, StatusCode};
use serde_json::{json, Value};

use crate::mcp::ChallengeFn;
use crate::request_id::{request_id_of, stamp_request_id};
use crate::response::error_bytes_response;
#[cfg(feature = "server")]
use crate::{request_ids, OperationInfo, RouteControls, RouterOptions};

use super::cross_origin::request_host;
use super::oauth::{AuthorizeOutcome, ConsentSignIn, OAuthAnswer};
use super::oauth_protocol::{
    bearer_challenge, discovery_paths, parse_form_urlencoded, public_base_of, OAUTH_AUTHORIZE_PATH,
    OAUTH_CONSENT_PATH, OAUTH_REGISTER_PATH, OAUTH_REVOKE_PATH, OAUTH_TOKEN_PATH,
};
use super::service::Service;

/// The requests per minute each OAuth protocol endpoint takes from one client.
pub const OAUTH_AUTHORIZE_RATE_LIMIT: u32 = 30;
pub const OAUTH_TOKEN_RATE_LIMIT: u32 = 120;
pub const OAUTH_REGISTER_RATE_LIMIT: u32 = 10;
pub const OAUTH_REVOKE_RATE_LIMIT: u32 = 60;
pub const OAUTH_DISCOVERY_RATE_LIMIT: u32 = 120;

/// The most bytes a form or registration body holds (16 KiB).
const MAX_BODY_BYTES: usize = 16 * 1024;
const ROUTES_PREFIX: &str = "/api";

#[derive(Clone, Copy)]
enum DiscoveryKind {
    ProtectedResource,
    AuthorizationServer,
}

/// The API's public base for a request: the config's `public_base_url`, or the
/// request's own scheme, `Host`, and `X-Forwarded-Prefix`.
pub fn oauth_base_of(service: &Service, parts: &Parts) -> String {
    let host_bytes = request_host(parts);
    let host = String::from_utf8_lossy(&host_bytes);
    let scheme = request_scheme(parts);
    let request_url = format!("{scheme}://x/");
    let forwarded_prefix = parts
        .headers
        .get("x-forwarded-prefix")
        .and_then(|v| v.to_str().ok());
    public_base_of(
        &service.config().oauth.public_base_url,
        &request_url,
        &host,
        forwarded_prefix,
    )
}

fn request_scheme(parts: &Parts) -> &str {
    if let Some(scheme) = parts.uri.scheme_str() {
        if scheme.eq_ignore_ascii_case("https") {
            return "https";
        }
        if scheme.eq_ignore_ascii_case("http") {
            return "http";
        }
    }
    if let Some(proto) = parts
        .headers
        .get("x-forwarded-proto")
        .and_then(|v| v.to_str().ok())
    {
        let first = proto.split(',').next().unwrap_or_default().trim();
        if first.eq_ignore_ascii_case("https") {
            return "https";
        }
        if first.eq_ignore_ascii_case("http") {
            return "http";
        }
    }
    "http"
}

/// The `WWW-Authenticate` callback the MCP endpoint's 401 carries for an API
/// with an OAuth server (RFC 9728 section 5.1), adding `error="invalid_token"`
/// when the request sent an `Authorization` header; `None` for a service
/// without an OAuth server.
pub fn oauth_challenge(service: Arc<Service>) -> Option<ChallengeFn> {
    service.oauth()?;
    Some(Arc::new(move |parts: &Parts| {
        let base = oauth_base_of(&service, parts);
        Some(bearer_challenge(
            &base,
            parts.headers.contains_key(AUTHORIZATION),
        ))
    }))
}

#[cfg(feature = "server")]
fn route_info(
    name: &'static str,
    method: &'static str,
    path: &'static str,
    rate_limit: u32,
) -> OperationInfo {
    OperationInfo {
        namespace: "oauth",
        name,
        method,
        path,
        requires_auth: false,
        permissions: &[],
        require_ownership: false,
        manual: true,
        rate_limit: Some(rate_limit),
        body_limit: None,
        service: None,
    }
}

#[cfg(feature = "server")]
fn controls_for(
    options: &RouterOptions,
    name: &'static str,
    method: &'static str,
    path: &'static str,
    rate_limit: u32,
) -> RouteControls {
    let info = route_info(name, method, path, rate_limit);
    RouteControls::under(options.transport).rate_limiter(options.rate_limits.of(&info))
}

/// Mounts the OAuth 2.1 protocol and discovery routes for `service` on a new
/// Axum [`Router`], rate-limited through `options.rate_limits` under
/// `options.transport`. Returns an empty router when `service` has no OAuth
/// server attached.
#[cfg(feature = "server")]
pub fn mount_oauth_routes(service: Arc<Service>, options: &RouterOptions) -> Router {
    let Some(oauth) = service.oauth() else {
        return Router::new();
    };
    let registration_enabled = oauth.registration();
    let default_consent = oauth.consent_path().is_none();

    let mut router = Router::new();
    let discovery_routes: [(&'static str, DiscoveryKind); 6] = [
        (
            "/.well-known/oauth-protected-resource",
            DiscoveryKind::ProtectedResource,
        ),
        (
            "/.well-known/oauth-protected-resource/{*rest}",
            DiscoveryKind::ProtectedResource,
        ),
        (
            "/.well-known/oauth-authorization-server",
            DiscoveryKind::AuthorizationServer,
        ),
        (
            "/.well-known/oauth-authorization-server/{*rest}",
            DiscoveryKind::AuthorizationServer,
        ),
        (
            "/.well-known/openid-configuration",
            DiscoveryKind::AuthorizationServer,
        ),
        (
            "/.well-known/openid-configuration/{*rest}",
            DiscoveryKind::AuthorizationServer,
        ),
    ];
    for (path, kind) in discovery_routes {
        let svc = Arc::clone(&service);
        let controls = controls_for(
            options,
            "discovery",
            "GET",
            path,
            OAUTH_DISCOVERY_RATE_LIMIT,
        );
        router = router.route(
            path,
            controls.apply(get(move |req: Request| {
                let svc = Arc::clone(&svc);
                async move {
                    let (parts, _) = req.into_parts();
                    handle_discovery_bytes(&svc, kind, &parts).map(Body::from)
                }
            })),
        );
    }

    {
        let svc_get = Arc::clone(&service);
        let svc_post = Arc::clone(&service);
        let controls = controls_for(
            options,
            "authorize",
            "GET",
            OAUTH_AUTHORIZE_PATH,
            OAUTH_AUTHORIZE_RATE_LIMIT,
        );
        router = router.route(
            OAUTH_AUTHORIZE_PATH,
            controls.apply(
                get(move |req: Request| {
                    let svc = Arc::clone(&svc_get);
                    async move {
                        let (parts, body) = req.into_parts();
                        let bytes = read_bytes(body).await;
                        handle_authorize_bytes(&svc, &parts, bytes.as_ref())
                            .await
                            .map(Body::from)
                    }
                })
                .post(move |req: Request| {
                    let svc = Arc::clone(&svc_post);
                    async move {
                        let (parts, body) = req.into_parts();
                        let bytes = read_bytes(body).await;
                        handle_authorize_bytes(&svc, &parts, bytes.as_ref())
                            .await
                            .map(Body::from)
                    }
                }),
            ),
        );
    }

    {
        let svc = Arc::clone(&service);
        let controls = controls_for(
            options,
            "token",
            "POST",
            OAUTH_TOKEN_PATH,
            OAUTH_TOKEN_RATE_LIMIT,
        );
        router = router.route(
            OAUTH_TOKEN_PATH,
            controls.apply(post(move |req: Request| {
                let svc = Arc::clone(&svc);
                async move {
                    let (parts, body) = req.into_parts();
                    let bytes = read_bytes(body).await;
                    handle_token_bytes(&svc, &parts, bytes.as_ref())
                        .await
                        .map(Body::from)
                }
            })),
        );
    }

    {
        let svc = Arc::clone(&service);
        let controls = controls_for(
            options,
            "revoke",
            "POST",
            OAUTH_REVOKE_PATH,
            OAUTH_REVOKE_RATE_LIMIT,
        );
        router = router.route(
            OAUTH_REVOKE_PATH,
            controls.apply(post(move |req: Request| {
                let svc = Arc::clone(&svc);
                async move {
                    let (parts, body) = req.into_parts();
                    let bytes = read_bytes(body).await;
                    handle_revoke_bytes(&svc, &parts, bytes.as_ref())
                        .await
                        .map(Body::from)
                }
            })),
        );
    }

    if registration_enabled {
        let svc = Arc::clone(&service);
        let controls = controls_for(
            options,
            "register",
            "POST",
            OAUTH_REGISTER_PATH,
            OAUTH_REGISTER_RATE_LIMIT,
        );
        router = router.route(
            OAUTH_REGISTER_PATH,
            controls.apply(post(move |req: Request| {
                let svc = Arc::clone(&svc);
                async move {
                    let (parts, body) = req.into_parts();
                    let bytes = read_bytes(body).await;
                    handle_register_bytes(&svc, &parts, bytes.as_ref())
                        .await
                        .map(Body::from)
                }
            })),
        );
    }

    if default_consent {
        let svc = Arc::clone(&service);
        let controls = controls_for(
            options,
            "consent",
            "GET",
            OAUTH_CONSENT_PATH,
            OAUTH_AUTHORIZE_RATE_LIMIT,
        );
        router = router.route(
            OAUTH_CONSENT_PATH,
            controls.apply(get(move |req: Request| {
                let svc = Arc::clone(&svc);
                async move {
                    let (parts, _) = req.into_parts();
                    handle_consent_bytes(&svc, &parts).map(Body::from)
                }
            })),
        );
    }

    router.layer(from_fn(request_ids))
}

impl Service {
    /// Mounts this service's OAuth 2.1 discovery and protocol routes on a new
    /// Axum [`Router`] (empty when the service has no OAuth server).
    #[cfg(feature = "server")]
    pub fn oauth_router(self: &Arc<Self>, options: &RouterOptions) -> Router {
        mount_oauth_routes(Arc::clone(self), options)
    }

    /// Dispatches OAuth 2.1 discovery and protocol routes directly over a whole
    /// `http::Request<Bytes>` with no axum router under it (D116). Returns
    /// `None` when the service has no OAuth server or the path does not match
    /// an OAuth route.
    pub async fn handle_oauth_bytes(
        &self,
        request: &http::Request<Bytes>,
    ) -> Option<http::Response<Bytes>> {
        let oauth = self.oauth()?;
        let path = request.uri().path();
        let method = request.method();
        let request_id = request_id_of(request.headers());
        let mut parts_req = http::Request::builder()
            .method(method.clone())
            .uri(request.uri().clone())
            .version(request.version());
        if let Some(headers) = parts_req.headers_mut() {
            *headers = request.headers().clone();
        }
        let (parts, ()) = parts_req.body(()).ok()?.into_parts();
        let body = (request.body().len() <= MAX_BODY_BYTES).then_some(request.body());

        let discovery_kind = if path == "/.well-known/oauth-protected-resource"
            || path.starts_with("/.well-known/oauth-protected-resource/")
        {
            Some(DiscoveryKind::ProtectedResource)
        } else if path == "/.well-known/oauth-authorization-server"
            || path.starts_with("/.well-known/oauth-authorization-server/")
            || path == "/.well-known/openid-configuration"
            || path.starts_with("/.well-known/openid-configuration/")
        {
            Some(DiscoveryKind::AuthorizationServer)
        } else {
            None
        };
        if let Some(kind) = discovery_kind {
            let response = if method == Method::GET || method == Method::HEAD {
                let mut response = handle_discovery_bytes(self, kind, &parts);
                if method == Method::HEAD {
                    *response.body_mut() = Bytes::new();
                }
                response
            } else {
                method_not_allowed_bytes("GET, HEAD")
            };
            return Some(stamp_request_id(response, &request_id));
        }

        let response = match path {
            OAUTH_AUTHORIZE_PATH => {
                if method == Method::GET || method == Method::HEAD || method == Method::POST {
                    let mut response = handle_authorize_bytes(self, &parts, body).await;
                    if method == Method::HEAD {
                        *response.body_mut() = Bytes::new();
                    }
                    response
                } else {
                    method_not_allowed_bytes("GET, HEAD, POST")
                }
            }
            OAUTH_TOKEN_PATH => {
                if method == Method::POST {
                    handle_token_bytes(self, &parts, body).await
                } else {
                    method_not_allowed_bytes("POST")
                }
            }
            OAUTH_REVOKE_PATH => {
                if method == Method::POST {
                    handle_revoke_bytes(self, &parts, body).await
                } else {
                    method_not_allowed_bytes("POST")
                }
            }
            OAUTH_REGISTER_PATH if oauth.registration() => {
                if method == Method::POST {
                    handle_register_bytes(self, &parts, body).await
                } else {
                    method_not_allowed_bytes("POST")
                }
            }
            OAUTH_CONSENT_PATH if oauth.consent_path().is_none() => {
                if method == Method::GET || method == Method::HEAD {
                    let mut response = handle_consent_bytes(self, &parts);
                    if method == Method::HEAD {
                        *response.body_mut() = Bytes::new();
                    }
                    response
                } else {
                    method_not_allowed_bytes("GET, HEAD")
                }
            }
            _ => return None,
        };
        Some(stamp_request_id(response, &request_id))
    }
}

fn method_not_allowed_bytes(allow: &'static str) -> http::Response<Bytes> {
    let mut response = http::Response::new(Bytes::new());
    *response.status_mut() = StatusCode::METHOD_NOT_ALLOWED;
    response
        .headers_mut()
        .insert(ALLOW, HeaderValue::from_static(allow));
    response
}

fn handle_discovery_bytes(
    service: &Service,
    kind: DiscoveryKind,
    parts: &Parts,
) -> http::Response<Bytes> {
    let Some(oauth) = service.oauth() else {
        return oauth_error(404, "not_found", "No discovery document is at this path.");
    };
    let base = oauth_base_of(service, parts);
    let path = parts.uri.path().trim_end_matches('/');
    let paths = discovery_paths(&base);
    let allowed = match kind {
        DiscoveryKind::ProtectedResource => &paths.protected_resource,
        DiscoveryKind::AuthorizationServer => &paths.authorization_server,
    };
    if !allowed.iter().any(|p| p == path) {
        return oauth_error(404, "not_found", "No discovery document is at this path.");
    }
    let body = match kind {
        DiscoveryKind::ProtectedResource => oauth.protected_resource_metadata(service, &base),
        DiscoveryKind::AuthorizationServer => oauth.authorization_server_metadata(service, &base),
    };
    let bytes = serde_json::to_vec(&body).unwrap_or_default();
    let mut response = http::Response::new(Bytes::from(bytes));
    *response.status_mut() = StatusCode::OK;
    let headers = response.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static("application/json"));
    headers.insert(
        CACHE_CONTROL,
        HeaderValue::from_static("public, max-age=300"),
    );
    headers.insert(ACCESS_CONTROL_ALLOW_ORIGIN, HeaderValue::from_static("*"));
    response
}

async fn handle_authorize_bytes(
    service: &Service,
    parts: &Parts,
    body: Option<&Bytes>,
) -> http::Response<Bytes> {
    let Some(oauth) = service.oauth() else {
        return error_page(404, "not_found", "OAuth is not available.");
    };
    let base = oauth_base_of(service, parts);
    let params = if parts.method == Method::POST {
        match form_of_bytes(&parts.headers, body) {
            Some(form) => form,
            None => {
                return error_page(
                    400,
                    "invalid_request",
                    "The authorization request is not a form.",
                );
            }
        }
    } else {
        parse_form_urlencoded(parts.uri.query().unwrap_or_default())
    };
    match oauth.authorize(service, &params, &base).await {
        Ok(AuthorizeOutcome::Error {
            status,
            error,
            description,
        }) => error_page(status, &error, &description),
        Ok(AuthorizeOutcome::Redirect { location }) => {
            let mut response = http::Response::new(Bytes::new());
            *response.status_mut() = StatusCode::FOUND;
            if let Ok(value) = HeaderValue::from_str(&location) {
                response.headers_mut().insert(LOCATION, value);
            }
            response
                .headers_mut()
                .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
            response
                .headers_mut()
                .insert(REFERRER_POLICY, HeaderValue::from_static("no-referrer"));
            response
        }
        Err(err) => error_bytes_response(err),
    }
}

async fn handle_token_bytes(
    service: &Service,
    parts: &Parts,
    body: Option<&Bytes>,
) -> http::Response<Bytes> {
    let Some(oauth) = service.oauth() else {
        return oauth_error(404, "not_found", "OAuth is not available.");
    };
    let Some(form) = form_of_bytes(&parts.headers, body) else {
        return oauth_error(
            400,
            "invalid_request",
            "The token request is an application/x-www-form-urlencoded body of at most 16 KB.",
        );
    };
    match oauth.token(service, &form).await {
        Ok(answer) => json_answer(answer),
        Err(err) => error_bytes_response(err),
    }
}

async fn handle_revoke_bytes(
    service: &Service,
    parts: &Parts,
    body: Option<&Bytes>,
) -> http::Response<Bytes> {
    let Some(oauth) = service.oauth() else {
        return oauth_error(404, "not_found", "OAuth is not available.");
    };
    let Some(form) = form_of_bytes(&parts.headers, body) else {
        return oauth_error(
            400,
            "invalid_request",
            "The revocation request is an application/x-www-form-urlencoded body of at most 16 KB.",
        );
    };
    match oauth.revoke(service, &form).await {
        Ok(answer) => json_answer(answer),
        Err(err) => error_bytes_response(err),
    }
}

async fn handle_register_bytes(
    service: &Service,
    parts: &Parts,
    body: Option<&Bytes>,
) -> http::Response<Bytes> {
    let Some(oauth) = service.oauth() else {
        return oauth_error(404, "not_found", "OAuth is not available.");
    };
    if media_type(&parts.headers) != "application/json" {
        return oauth_error(
            400,
            "invalid_client_metadata",
            "The registration is a JSON body.",
        );
    }
    let Some(bytes) = body else {
        return oauth_error(
            400,
            "invalid_client_metadata",
            "The registration is larger than 16 KB.",
        );
    };
    let text = String::from_utf8_lossy(bytes);
    let parsed: Value = match serde_json::from_str(&text) {
        Ok(v) => v,
        Err(_) => {
            return oauth_error(
                400,
                "invalid_client_metadata",
                "The registration is not JSON.",
            );
        }
    };
    match oauth.register(service, &parsed).await {
        Ok(answer) => json_answer(answer),
        Err(err) => error_bytes_response(err),
    }
}

fn handle_consent_bytes(service: &Service, parts: &Parts) -> http::Response<Bytes> {
    let Some(oauth) = service.oauth() else {
        return error_page(404, "not_found", "OAuth is not available.");
    };
    let base = oauth_base_of(service, parts);
    let nonce = random_nonce();
    let api = format!("{base}{ROUTES_PREFIX}/{}", oauth.sessions_path());
    let page = match oauth.consent_sign_in(service, &base) {
        None => consent_page(&nonce, &api),
        Some(sign_in) => consent_page_without_passwords(&nonce, &api, &sign_in),
    };
    html_page(StatusCode::OK, page, &nonce)
}

fn random_nonce() -> String {
    let mut bytes = [0u8; 16];
    let _ = SystemRandom::new().fill(&mut bytes);
    URL_SAFE_NO_PAD.encode(bytes)
}

fn media_type(headers: &HeaderMap) -> String {
    headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
        .split(';')
        .next()
        .unwrap_or_default()
        .trim()
        .to_ascii_lowercase()
}

#[cfg(feature = "server")]
async fn read_bytes(body: Body) -> Option<Bytes> {
    axum::body::to_bytes(body, MAX_BODY_BYTES).await.ok()
}

fn form_of_bytes(headers: &HeaderMap, body: Option<&Bytes>) -> Option<Vec<(String, String)>> {
    if media_type(headers) != "application/x-www-form-urlencoded" {
        return None;
    }
    let text = String::from_utf8_lossy(body?);
    Some(parse_form_urlencoded(&text))
}

fn json_answer(answer: OAuthAnswer) -> http::Response<Bytes> {
    let status = StatusCode::from_u16(answer.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
    let mut response = match answer.body {
        None => {
            let mut r = http::Response::new(Bytes::new());
            *r.status_mut() = status;
            r
        }
        Some(value) => {
            let bytes = serde_json::to_vec(&value).unwrap_or_default();
            let mut r = http::Response::new(Bytes::from(bytes));
            *r.status_mut() = status;
            r.headers_mut()
                .insert(CONTENT_TYPE, HeaderValue::from_static("application/json"));
            r
        }
    };
    let headers = response.headers_mut();
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    headers.insert(PRAGMA, HeaderValue::from_static("no-cache"));
    response
}

fn oauth_error(status: u16, error: &str, description: &str) -> http::Response<Bytes> {
    json_answer(OAuthAnswer {
        status,
        body: Some(json!({
            "error": error,
            "error_description": description,
        })),
    })
}

fn escape_html(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for ch in text.chars() {
        match ch {
            '&' => out.push_str("&#38;"),
            '<' => out.push_str("&#60;"),
            '>' => out.push_str("&#62;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            other => out.push(other),
        }
    }
    out
}

fn error_page(status: u16, error: &str, description: &str) -> http::Response<Bytes> {
    let code = StatusCode::from_u16(status).unwrap_or(StatusCode::BAD_REQUEST);
    let body = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>Cannot connect</title></head><body><main><h1>Cannot connect</h1><p>{}</p><p><code>{}</code></p></main></body></html>",
        escape_html(description),
        escape_html(error),
    );
    html_page(code, body, "")
}

fn html_page(status: StatusCode, body: String, nonce: &str) -> http::Response<Bytes> {
    let sources = if nonce.is_empty() {
        "'none'".to_owned()
    } else {
        format!("'nonce-{nonce}'")
    };
    let csp = format!(
        "default-src 'none'; script-src {sources}; style-src {sources}; connect-src 'self'; img-src 'self' data:; form-action 'none'; frame-ancestors 'none'; base-uri 'none'"
    );
    let mut response = http::Response::new(Bytes::from(body));
    *response.status_mut() = status;
    let headers = response.headers_mut();
    headers.insert(
        CONTENT_TYPE,
        HeaderValue::from_static("text/html; charset=utf-8"),
    );
    if let Ok(value) = HeaderValue::from_str(&csp) {
        headers.insert(CONTENT_SECURITY_POLICY, value);
    }
    headers.insert(X_FRAME_OPTIONS, HeaderValue::from_static("DENY"));
    headers.insert(X_CONTENT_TYPE_OPTIONS, HeaderValue::from_static("nosniff"));
    headers.insert(REFERRER_POLICY, HeaderValue::from_static("no-referrer"));
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    response
}

/// The consent page's sign-in form, for an API with a login.
const LOGIN_FORM: &str = r#"<form class="card" id="login" hidden>
<h1>Sign in to continue</h1>
<p>An app asks to connect to your account.</p>
<label>Login <input type="text" id="login-name" autocomplete="username" required></label>
<label>Password <input type="password" id="login-password" autocomplete="current-password" required></label>
<p class="error" id="login-error" hidden></p>
<div class="row"><button class="primary" type="submit">Sign in</button></div>
</form>"#;

const LOGIN_SCRIPT: &str = r"  $('login').addEventListener('submit', async event => {
    event.preventDefault();
    const answer = await call('POST', '/login', { login: $('login-name').value, password: $('login-password').value, session: 'cookie' });
    if (answer.status !== 200) {
      $('login-error').textContent = answer.status === 429 ? 'Too many attempts; wait a minute.' : 'The login or the password is not right.';
      $('login-error').hidden = false;
      return;
    }
    await load();
  });";

/// What the page shows in the form's place for an API that takes no
/// passwords.
const SIGN_IN_CARD: &str = r#"<div class="card" id="login" hidden>
<h1>Sign in to continue</h1>
<p>An app asks to connect to your account.</p>
__SIGN_IN_TEXT__
</div>"#;

const SIGN_IN_SCRIPT: &str = r"  const signIn = () => {
    show('login');
    if (config.signIn.path === null) return;
    const target = config.signIn.path + '?return_to=' + encodeURIComponent(config.signIn.returnTo + encodeURIComponent(id));
    $('sign-in').href = target;
    const key = 'oauth-sign-in:' + id;
    try {
      if (sessionStorage.getItem(key) !== null) return;
      sessionStorage.setItem(key, 'sent');
    } catch { return; }
    location.assign(target);
  };";

const CONSENT_PAGE_TEMPLATE: &str = r##"<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect an app</title>
<style nonce="__NONCE__">
:root { color-scheme: light dark; --fg: #1d1d1f; --muted: #5f6368; --bg: #fff; --card: #f6f7f9; --line: #d8dbe0; --accent: #2b59c3; --warn: #8a5a00; --warn-bg: #fff4d6; }
@media (prefers-color-scheme: dark) { :root { --fg: #ececf1; --muted: #a0a4ab; --bg: #16171a; --card: #1f2125; --line: #33363c; --accent: #7aa2ff; --warn: #ffcf70; --warn-bg: #3a2f12; } }
* { box-sizing: border-box; }
body { margin: 0; font: 16px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; color: var(--fg); background: var(--bg); }
main { max-width: 440px; margin: 48px auto; padding: 0 16px; }
.card { background: var(--card); border: 1px solid var(--line); border-radius: 12px; padding: 24px; }
h1 { font-size: 20px; margin: 0 0 8px; }
p { margin: 0 0 16px; color: var(--muted); }
label { display: block; margin: 0 0 12px; }
input[type=text], input[type=password], input[type=email] { width: 100%; padding: 10px 12px; border: 1px solid var(--line); border-radius: 8px; background: var(--bg); color: var(--fg); font: inherit; }
ul { list-style: none; padding: 0; margin: 0 0 16px; }
li label { display: flex; gap: 10px; align-items: baseline; margin: 0 0 6px; }
code { font-size: 14px; }
.warn { background: var(--warn-bg); color: var(--warn); border-radius: 8px; padding: 10px 12px; margin: 0 0 16px; }
.row { display: flex; gap: 12px; }
button { flex: 1; padding: 10px 14px; border-radius: 8px; border: 1px solid var(--line); font: inherit; cursor: pointer; background: var(--bg); color: var(--fg); }
button.primary { background: var(--accent); border-color: var(--accent); color: #fff; }
.error { color: #c5221f; }
[hidden] { display: none !important; }
</style>
</head>
<body>
<main>
<div class="card" id="loading"><p>Loading...</p></div>
__SIGN_IN__
<form class="card" id="consent" hidden>
<h1 id="title"></h1>
<p id="who"></p>
<p id="where"></p>
<p class="warn" id="loopback" hidden>Every address this app sends you back to is on your own computer. Connect it only if you started it yourself, such as a command-line tool.</p>
<p>It may, as you:</p>
<ul id="permissions"></ul>
<p id="none" hidden>Nothing beyond what any signed-in user may do.</p>
<p id="offline" hidden>It keeps this access while you are away, until you disconnect it.</p>
<p class="error" id="consent-error" hidden></p>
<div class="row"><button type="button" id="deny">Deny</button><button class="primary" type="submit">Allow</button></div>
</form>
<div class="card" id="failed" hidden><h1>Cannot connect</h1><p id="failed-reason"></p></div>
</main>
<script nonce="__NONCE__">
(() => {
  const config = __CONFIG__;
  const id = new URLSearchParams(location.search).get('request') || '';
  const $ = name => document.getElementById(name);
  const show = name => { for (const part of ['loading', 'login', 'consent', 'failed']) $(part).hidden = part !== name; };
  const fail = text => { $('failed-reason').textContent = text; show('failed'); };
  const call = async (method, path, body) => {
    const response = await fetch(config.api + path, {
      method,
      credentials: 'same-origin',
      headers: body === undefined ? {} : { 'content-type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await response.text();
    let json = null;
    try { json = text ? JSON.parse(text) : null; } catch {}
    return { status: response.status, json };
  };
  let request = null;
  const load = async () => {
    show('loading');
    const answer = await call('GET', '/oauth/requests/' + encodeURIComponent(id));
    if (answer.status === 401) { __UNAUTHENTICATED__ return; }
    if (answer.status !== 200 || !answer.json || !answer.json.data) {
      fail(answer.status === 404 ? 'This request has ended or was answered already. Start again from the app.' : 'This request could not be read.');
      return;
    }
    request = answer.json.data;
    $('title').textContent = request.client.name + ' wants to connect';
    $('who').textContent = request.client.kind === 'metadataDocument'
      ? 'Its identity is vouched for by ' + new URL(request.client.id).host + '.'
      : 'This app registered itself, so its name is its own claim.';
    $('where').textContent = 'You will be sent back to ' + request.client.redirectHost + '.';
    $('loopback').hidden = !request.client.loopbackOnly;
    $('offline').hidden = !request.offlineAccess;
    const list = $('permissions');
    list.replaceChildren();
    for (const permission of request.held) {
      const item = document.createElement('li');
      const label = document.createElement('label');
      const box = document.createElement('input');
      box.type = 'checkbox';
      box.checked = true;
      box.value = permission;
      const name = document.createElement('code');
      name.textContent = permission;
      label.append(box, name);
      item.append(label);
      list.append(item);
    }
    $('none').hidden = request.held.length > 0;
    show('consent');
  };
__SIGN_IN_SCRIPT__
  const decide = async verb => {
    const body = { nonce: request.nonce };
    if (verb === 'approve') body.permissions = [...$('permissions').querySelectorAll('input:checked')].map(box => box.value);
    const answer = await call('POST', '/oauth/requests/' + encodeURIComponent(id) + '/' + verb, body);
    if (answer.status !== 200 || !answer.json || !answer.json.data) {
      $('consent-error').textContent = 'That did not work. Start again from the app.';
      $('consent-error').hidden = false;
      return;
    }
    location.assign(answer.json.data.redirectTo);
  };
  $('consent').addEventListener('submit', event => { event.preventDefault(); decide('approve'); });
  $('deny').addEventListener('click', () => decide('deny'));
  if (id === '') fail('The page was opened without a request. Start again from the app.');
  else load().catch(() => fail('This request could not be read.'));
})();
</script>
</body>
</html>
"##;

fn consent_config(config: &Value) -> String {
    serde_json::to_string(config)
        .unwrap_or_else(|_| "{}".to_owned())
        .replace('<', "\\u003c")
}

/// The runtime's default consent page, with CSP `nonce` and session API URL
/// `api`.
pub fn consent_page(nonce: &str, api: &str) -> String {
    CONSENT_PAGE_TEMPLATE
        .replace("__SIGN_IN__", LOGIN_FORM)
        .replace("__SIGN_IN_SCRIPT__", LOGIN_SCRIPT)
        .replace(
            "__UNAUTHENTICATED__",
            "show('login'); $('login-name').focus();",
        )
        .replace("__NONCE__", nonce)
        .replace("__CONFIG__", &consent_config(&json!({ "api": api })))
}

/// [`consent_page`] for an API that takes no passwords. It has no form: a
/// person with no session goes to `sign_in`'s path with `?return_to`, the
/// page's own path, once, and then sees a link to it, so a sign-in that
/// starts no session does not send them around again. Without a path it says
/// to sign in and open the link again.
pub fn consent_page_without_passwords(nonce: &str, api: &str, sign_in: &ConsentSignIn) -> String {
    let text = match &sign_in.path {
        None => "<p>Sign in to this site, then open this page again.</p>",
        Some(_) => r#"<p><a id="sign-in">Sign in</a></p>"#,
    };
    let config = json!({
        "api": api,
        "signIn": { "path": sign_in.path, "returnTo": sign_in.return_to },
    });
    CONSENT_PAGE_TEMPLATE
        .replace(
            "__SIGN_IN__",
            &SIGN_IN_CARD.replace("__SIGN_IN_TEXT__", text),
        )
        .replace("__SIGN_IN_SCRIPT__", SIGN_IN_SCRIPT)
        .replace("__UNAUTHENTICATED__", "signIn();")
        .replace("__NONCE__", nonce)
        .replace("__CONFIG__", &consent_config(&config))
}
