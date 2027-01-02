//! The SCIM routes (#1323) of an API whose issuer's directory creates its
//! users ([`Service::directory`]), mirroring `scim-hono.ts` in the
//! TypeScript runtime. They are no operations of the router's table, as the
//! OAuth server's are none: [`mount_scim_routes`] mounts them under
//! [`SCIM_PATH`], beside the API's `/api`. Each takes the directory's secret
//! as its bearer token and nothing else, and that secret opens no other
//! route: it is no token of the issuer's.
//!
//! The router's own answers on these routes, a 500 among them, are the
//! problems every route answers.

use std::sync::Arc;

#[cfg(feature = "server")]
use axum::body::Body;
#[cfg(feature = "server")]
use axum::extract::Request;
#[cfg(feature = "server")]
use axum::middleware::from_fn;
#[cfg(feature = "server")]
use axum::routing::{on, MethodFilter, MethodRouter};
#[cfg(feature = "server")]
use axum::Router;
use bytes::Bytes;
use http::header::{AUTHORIZATION, CACHE_CONTROL, CONTENT_TYPE, LOCATION, WWW_AUTHENTICATE};
use http::request::Parts;
use http::{HeaderMap, HeaderValue, Method, StatusCode};

use crate::request_id::{request_id_of, stamp_request_id};
use crate::response::error_bytes_response;
#[cfg(feature = "server")]
use crate::{request_ids, OperationInfo, RouteControls, RouterOptions};

use super::errors::store_failure;
use super::oauth_axum::oauth_base_of;
use super::oauth_protocol::parse_form_urlencoded;
use super::scim::{scim_error, ScimAnswer, ScimMethod, ScimRequest, ScimServer, SCIM_PATH};
use super::service::Service;

/// The most bytes a request's body holds: a group of some tens of thousands
/// of members.
const MAX_BODY_BYTES: usize = 4 * 1024 * 1024;

fn response(answer: ScimAnswer) -> http::Response<Bytes> {
    let body = answer
        .body
        .as_ref()
        .map(|body| Bytes::from(body.to_string()));
    let mut response = http::Response::new(body.clone().unwrap_or_default());
    *response.status_mut() =
        StatusCode::from_u16(answer.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
    let headers = response.headers_mut();
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    if body.is_some() {
        headers.insert(
            CONTENT_TYPE,
            HeaderValue::from_static("application/scim+json"),
        );
    }
    if let Some(location) = answer
        .location
        .and_then(|location| HeaderValue::from_str(&location).ok())
    {
        headers.insert(LOCATION, location);
    }
    response
}

/// The one bearer token of a request's `Authorization` header.
fn bearer_of(headers: &HeaderMap) -> Option<&str> {
    let mut values = headers.get_all(AUTHORIZATION).iter();
    let value = values.next().filter(|_| values.next().is_none())?;
    let (scheme, token) = value.to_str().ok()?.trim().split_once(' ')?;
    let token = token.trim_start_matches(' ');
    (scheme.eq_ignore_ascii_case("bearer")
        && !token.is_empty()
        && !token.contains(char::is_whitespace))
    .then_some(token)
}

/// The refusal of a request without the secret, which none may be read past.
fn refusal(service: &Service, headers: &HeaderMap) -> Option<http::Response<Bytes>> {
    let opened = service.directory().is_some_and(|directory| {
        bearer_of(headers).is_some_and(|token| directory.verify_secret(token))
    });
    if opened {
        return None;
    }
    let mut refused = response(scim_error(401, "the SCIM secret is required", None));
    refused
        .headers_mut()
        .insert(WWW_AUTHENTICATE, HeaderValue::from_static("Bearer"));
    Some(refused)
}

/// Answers a request that carried the secret; `body` is `None` for one
/// larger than it may be.
async fn answer(
    service: &Service,
    method: ScimMethod,
    parts: &Parts,
    body: Option<&Bytes>,
) -> http::Response<Bytes> {
    let Some(directory) = service.directory() else {
        return response(scim_error(401, "the SCIM secret is required", None));
    };
    let Some(body) = body else {
        return response(scim_error(413, "the body is larger than 4 MB", None));
    };
    let path = parts.uri.path();
    let rest = path
        .find(SCIM_PATH)
        .map_or("", |at| &path[at + SCIM_PATH.len()..])
        .trim_start_matches('/');
    let decoded =
        |text: &str| crate::encoding::percent::decode_utf8(text).unwrap_or_else(|| text.to_owned());
    let (endpoint, id) = match rest.split_once('/') {
        Some((endpoint, id)) => (decoded(endpoint), Some(decoded(id))),
        None => (decoded(rest), None),
    };
    let request = ScimRequest {
        method,
        endpoint: &endpoint,
        id: id.as_deref(),
        query: &parse_form_urlencoded(parts.uri.query().unwrap_or_default()),
        body,
        base: &oauth_base_of(service, parts),
    };
    match ScimServer::new(Arc::clone(directory)).handle(request).await {
        Ok(answer) => response(answer),
        Err(err) => error_bytes_response(store_failure(err)),
    }
}

/// The router's record of the SCIM route of `method`, which its rate limits
/// and body limits read.
#[cfg(feature = "server")]
fn route_info(method: ScimMethod, path: &'static str) -> OperationInfo {
    OperationInfo {
        namespace: "scim",
        name: "scim",
        method: method.as_str(),
        path,
        requires_auth: false,
        permissions: &[],
        require_ownership: false,
        manual: true,
        rate_limit: None,
        body_limit: None,
        service: None,
    }
}

/// Mounts the SCIM routes for `service` on a new Axum [`Router`], under
/// `options.transport` and `options.rate_limits`. The router is empty when
/// the service has no directory with a secret.
#[cfg(feature = "server")]
pub fn mount_scim_routes(service: Arc<Service>, options: &RouterOptions) -> Router {
    if !service
        .directory()
        .is_some_and(|directory| directory.has_secret())
    {
        return Router::new();
    }
    let mut router = Router::new();
    for path in ["/scim/v2/{endpoint}", "/scim/v2/{endpoint}/{id}"] {
        let mut routes: MethodRouter = MethodRouter::new();
        for method in ScimMethod::ALL {
            let filter = match method {
                ScimMethod::Get => MethodFilter::GET,
                ScimMethod::Post => MethodFilter::POST,
                ScimMethod::Put => MethodFilter::PUT,
                ScimMethod::Patch => MethodFilter::PATCH,
                ScimMethod::Delete => MethodFilter::DELETE,
            };
            let service = Arc::clone(&service);
            let info = route_info(method, path);
            let controls =
                RouteControls::under(options.transport).rate_limiter(options.rate_limits.of(&info));
            routes = routes.merge(controls.apply(on(filter, move |request: Request| {
                let service = Arc::clone(&service);
                async move {
                    let (parts, body) = request.into_parts();
                    if let Some(refused) = refusal(&service, &parts.headers) {
                        return refused.map(Body::from);
                    }
                    let body = match method {
                        ScimMethod::Get | ScimMethod::Delete => Some(Bytes::new()),
                        _ => axum::body::to_bytes(body, MAX_BODY_BYTES).await.ok(),
                    };
                    answer(&service, method, &parts, body.as_ref())
                        .await
                        .map(Body::from)
                }
            })));
        }
        router = router.route(path, routes);
    }
    router.layer(from_fn(request_ids))
}

impl Service {
    /// Mounts this service's SCIM routes on a new Axum [`Router`], empty
    /// when it has no directory with a secret.
    #[cfg(feature = "server")]
    pub fn scim_router(self: &Arc<Self>, options: &RouterOptions) -> Router {
        mount_scim_routes(Arc::clone(self), options)
    }

    /// Dispatches the SCIM routes over a whole `http::Request<Bytes>` with
    /// no axum router under it (D116). Returns `None` when the service has
    /// no directory with a secret or the path is not one of a SCIM route.
    pub async fn handle_scim_bytes(
        &self,
        request: &http::Request<Bytes>,
    ) -> Option<http::Response<Bytes>> {
        self.directory()
            .filter(|directory| directory.has_secret())?;
        let rest = request.uri().path().strip_prefix(SCIM_PATH)?;
        let mut segments = rest.strip_prefix('/')?.split('/');
        if segments.next().is_none_or(str::is_empty)
            || segments.next().is_some_and(str::is_empty)
            || segments.next().is_some()
        {
            return None;
        }
        let method = match *request.method() {
            Method::GET | Method::HEAD => ScimMethod::Get,
            Method::POST => ScimMethod::Post,
            Method::PUT => ScimMethod::Put,
            Method::PATCH => ScimMethod::Patch,
            Method::DELETE => ScimMethod::Delete,
            _ => return None,
        };
        let mut head = http::Request::builder()
            .method(request.method().clone())
            .uri(request.uri().clone())
            .version(request.version());
        if let Some(headers) = head.headers_mut() {
            *headers = request.headers().clone();
        }
        let (parts, ()) = head.body(()).ok()?.into_parts();
        let mut answered = match refusal(self, &parts.headers) {
            Some(refused) => refused,
            None => {
                let body = (request.body().len() <= MAX_BODY_BYTES).then_some(request.body());
                answer(self, method, &parts, body).await
            }
        };
        if request.method() == Method::HEAD {
            *answered.body_mut() = Bytes::new();
        }
        let id = request_id_of(request.headers());
        Some(stamp_request_id(answered, &id))
    }
}
