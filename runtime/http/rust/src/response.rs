//! What a generated router answers: the success envelope `{data, meta:
//! {requestId}}` and, for a refusal, an RFC 9457 problem
//! (`application/problem+json`), the shapes the Go and TypeScript servers
//! write and every SDK reads.

use crate::ApiError;
#[cfg(feature = "server")]
use axum::response::Response;
#[cfg(feature = "server")]
use axum::Json;
use bytes::Bytes;
use http::header::{CACHE_CONTROL, CONTENT_TYPE};
use http::{HeaderMap, HeaderValue, StatusCode};
use serde_json::{json, Map, Value};

/// The request header that carries a request id, and the response header
/// the router echoes it in.
pub const REQUEST_ID_HEADER: &str = "x-request-id";

/// The media type of a problem body.
pub const PROBLEM_CONTENT_TYPE: &str = "application/problem+json";

#[cfg(feature = "server")]
pub fn json_response(status: StatusCode, body: Value) -> (StatusCode, Json<Value>) {
    (status, Json(body))
}

/// A whole JSON response of `status` holding `body`.
pub fn json_bytes_response(status: StatusCode, body: Value) -> http::Response<Bytes> {
    let bytes = serde_json::to_vec(&body).unwrap_or_else(|_| b"{}".to_vec());
    let mut response = http::Response::new(Bytes::from(bytes));
    *response.status_mut() = status;
    response
        .headers_mut()
        .insert(CONTENT_TYPE, HeaderValue::from_static("application/json"));
    response
}

/// The status's reason phrase, as Go's `http.StatusText` and the
/// TypeScript runtime spell it: the problem's `title`.
pub fn status_title(status: StatusCode) -> &'static str {
    match status.as_u16() {
        400 => "Bad Request",
        401 => "Unauthorized",
        403 => "Forbidden",
        404 => "Not Found",
        405 => "Method Not Allowed",
        409 => "Conflict",
        413 => "Request Entity Too Large",
        415 => "Unsupported Media Type",
        422 => "Unprocessable Entity",
        429 => "Too Many Requests",
        500 => "Internal Server Error",
        501 => "Not Implemented",
        502 => "Bad Gateway",
        503 => "Service Unavailable",
        504 => "Gateway Timeout",
        _ => status.canonical_reason().unwrap_or("Error"),
    }
}

/// The `code` of a refusal the router makes without an `ApiError` of its
/// own, such as axum's 405 for a method a path does not serve.
pub fn status_code_name(status: StatusCode) -> &'static str {
    match status.as_u16() {
        400 => "bad_request",
        401 => "unauthorized",
        403 => "forbidden",
        404 => "not_found",
        405 => "method_not_allowed",
        409 => "conflict",
        413 => "payload_too_large",
        415 => "unsupported_media_type",
        422 => "unprocessable_entity",
        429 => "too_many_requests",
        501 => "not_implemented",
        503 => "service_unavailable",
        504 => "gateway_timeout",
        _ if status.is_server_error() => "internal_error",
        _ => "bad_request",
    }
}

fn is_safe_not_implemented_stub(msg: &str) -> bool {
    let prefix = msg
        .strip_suffix(" is not implemented")
        .or_else(|| msg.strip_suffix(" has no manual route handler"));
    matches!(
        prefix,
        Some(name)
            if !name.is_empty()
                && name
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'.')
    )
}

/// The problem body of err: `type`, `title`, `status`, `detail`, `code`,
/// `requestId` when known, and `details` and `errors` when err has them.
/// Built by hand, so its shape does not change when serde_json's
/// `arbitrary_precision` or `preserve_order` feature is on.
///
/// Closed error boundary: for server errors (`status >= 500`), `details` and
/// `errors` are always omitted on the wire and `detail` is scrubbed to
/// `"An unexpected error occurred"` (preserving only the safe static
/// `"Gateway Timeout"` detail on 504, the static service-auth 503 detail, and
/// generated `not_implemented` identifier stubs without details/errors) so
/// internal errors cannot leak to callers.
pub fn problem_body(err: &ApiError, request_id: Option<&str>) -> Value {
    let is_server_error = err.status.as_u16() >= 500;
    let mut problem = Map::new();
    problem.insert("type".to_owned(), Value::from("about:blank"));
    problem.insert("title".to_owned(), Value::from(status_title(err.status)));
    problem.insert("status".to_owned(), Value::from(err.status.as_u16()));
    let detail = if !is_server_error {
        err.message.clone()
    } else if err.status == StatusCode::GATEWAY_TIMEOUT {
        "Gateway Timeout".to_owned()
    } else if (err.status == StatusCode::NOT_IMPLEMENTED
        && err.details.is_none()
        && err.errors.is_none()
        && is_safe_not_implemented_stub(&err.message))
        || (err.status == StatusCode::SERVICE_UNAVAILABLE
            && err.details.is_none()
            && err.errors.is_none()
            && err.message == "Service credential could not be checked")
    {
        err.message.clone()
    } else {
        "An unexpected error occurred".to_owned()
    };
    problem.insert("detail".to_owned(), Value::from(detail));
    problem.insert("code".to_owned(), Value::from(err.code.clone()));
    if let Some(request_id) = request_id {
        problem.insert("requestId".to_owned(), Value::from(request_id));
    }
    if !is_server_error {
        if let Some(details) = &err.details {
            problem.insert("details".to_owned(), Value::clone(details));
        }
        if let Some(errors) = &err.errors {
            problem.insert("errors".to_owned(), Value::clone(errors));
        }
    }
    Value::Object(problem)
}

/// The whole response of a refusal: err's problem, `application/problem+json`,
/// not to be cached, with the headers err carries.
pub fn error_bytes_response(err: ApiError) -> http::Response<Bytes> {
    crate::conformance::record_error(err.status.as_u16(), &err.code);
    let mut response = http::Response::new(Bytes::from(problem_body(&err, None).to_string()));
    *response.status_mut() = err.status;
    let headers = response.headers_mut();
    if let Some(carried) = err.headers {
        for (name, value) in carried.iter() {
            headers.append(name, value.clone());
        }
    }
    headers.insert(CONTENT_TYPE, HeaderValue::from_static(PROBLEM_CONTENT_TYPE));
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    response
}

/// The response of a refusal: err's problem, `application/problem+json`,
/// not to be cached, with the headers err carries. The router's request-id
/// middleware ([`crate::request_ids`]) adds the request's id to the body and
/// the `x-request-id` header.
#[cfg(feature = "server")]
pub fn error_response(err: ApiError) -> Response {
    error_bytes_response(err).map(axum::body::Body::from)
}

/// Turns a pre-built RFC 9457 problem JSON object (such as one from
/// `GateOutcome::problem`) into a whole `application/problem+json` response,
/// stamping `requestId` when known.
pub fn problem_bytes_response(
    mut problem: Value,
    request_id: Option<&str>,
) -> http::Response<Bytes> {
    let status = problem
        .get("status")
        .and_then(Value::as_u64)
        .and_then(|code| u16::try_from(code).ok())
        .and_then(|code| StatusCode::from_u16(code).ok())
        .unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
    if let Some(obj) = problem.as_object_mut() {
        if status.as_u16() >= 500 {
            let preserve_service_auth = status == StatusCode::SERVICE_UNAVAILABLE
                && obj.get("detail").and_then(Value::as_str)
                    == Some("Service credential could not be checked");
            let preserve_not_implemented = status == StatusCode::NOT_IMPLEMENTED
                && !obj.contains_key("details")
                && !obj.contains_key("errors")
                && obj
                    .get("detail")
                    .and_then(Value::as_str)
                    .is_some_and(is_safe_not_implemented_stub);
            if status == StatusCode::GATEWAY_TIMEOUT {
                obj.insert("detail".to_owned(), Value::from("Gateway Timeout"));
            } else if !preserve_service_auth && !preserve_not_implemented {
                obj.insert(
                    "detail".to_owned(),
                    Value::from("An unexpected error occurred"),
                );
            }
            obj.remove("details");
            obj.remove("errors");
        }
        if let Some(id) = request_id {
            obj.entry("requestId".to_owned())
                .or_insert_with(|| Value::from(id));
        }
    }
    let mut response = http::Response::new(Bytes::from(problem.to_string()));
    *response.status_mut() = status;
    let headers = response.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static(PROBLEM_CONTENT_TYPE));
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    response
}

/// Turns a pre-built RFC 9457 problem JSON object (such as one from
/// `GateOutcome::problem`) into an `application/problem+json` response,
/// stamping `requestId` when known.
#[cfg(feature = "server")]
pub fn problem_response(problem: Value, request_id: Option<&str>) -> Response {
    problem_bytes_response(problem, request_id).map(axum::body::Body::from)
}

/// Wraps a success payload in the success envelope `{data, meta:
/// {requestId}}`. The Go and Rust SDKs reject responses that don't carry
/// this shape, so every generated success path runs through this helper.
///
/// `request_id` is the request's id ([`crate::request_id_of`]); without one
/// a fresh UUID is generated so traces still correlate.
pub fn wrap_envelope(data: Value, request_id: Option<&str>) -> Value {
    let request_id = match request_id {
        Some(id) if !id.trim().is_empty() => id.to_string(),
        _ => uuid::Uuid::new_v4().to_string(),
    };
    json!({
        "data": data,
        "meta": {
            "requestId": request_id,
        },
    })
}

/// Extract the request id from a request's header map (case-insensitive).
/// Convenience for router templates that already hold the raw header map.
pub fn request_id_from_headers(headers: &HeaderMap) -> Option<String> {
    headers
        .get(REQUEST_ID_HEADER)
        .and_then(|v| v.to_str().ok())
        .map(|s| s.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_problem_carries_the_errors_members() {
        let err = ApiError::bad_request("Request body does not match the declared input")
            .with_details(json!({"location": "body"}))
            .with_errors(json!({"name": [{"validator": "required", "message": "required field"}]}));
        assert_eq!(
            problem_body(&err, Some("req-1")),
            json!({
                "type": "about:blank",
                "title": "Bad Request",
                "status": 400,
                "detail": "Request body does not match the declared input",
                "code": "bad_request",
                "requestId": "req-1",
                "details": {"location": "body"},
                "errors": {"name": [{"validator": "required", "message": "required field"}]}
            })
        );
        let plain = problem_body(&ApiError::payload_too_large("too big"), None);
        assert_eq!(plain["title"], "Request Entity Too Large");
        assert!(plain.get("requestId").is_none() && plain.get("errors").is_none());
    }

    #[test]
    fn a_refusal_is_problem_json_and_not_cached() {
        let response = error_bytes_response(ApiError::forbidden("Insufficient permissions"));
        assert_eq!(response.status(), StatusCode::FORBIDDEN);
        assert_eq!(response.headers()[CONTENT_TYPE], PROBLEM_CONTENT_TYPE);
        assert_eq!(response.headers()[CACHE_CONTROL], "no-store");
    }

    #[test]
    fn a_refusal_carries_its_headers_outside_the_body() {
        let set_cookie = http::header::SET_COOKIE;
        let err = ApiError::unauthorized("Authentication required")
            .with_header(
                set_cookie.clone(),
                HeaderValue::from_static("a=; Max-Age=0"),
            )
            .with_header(
                set_cookie.clone(),
                HeaderValue::from_static("b=; Max-Age=0"),
            );
        assert!(problem_body(&err, None).get("headers").is_none());
        let response = error_bytes_response(err);
        let cookies: Vec<_> = response.headers().get_all(set_cookie).iter().collect();
        assert_eq!(cookies, ["a=; Max-Age=0", "b=; Max-Age=0"]);
        assert_eq!(response.headers()[CONTENT_TYPE], PROBLEM_CONTENT_TYPE);
    }
}
