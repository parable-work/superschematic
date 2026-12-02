//! Reading a request as the generated handlers do: the body as JSON, which
//! the Go and TypeScript servers parse whatever its `Content-Type`, and the
//! query as its keys and values. A failure is an [`ApiError`], so the router
//! answers it as a problem rather than with axum's plain-text rejection.

use crate::params::QueryValues;
#[cfg(feature = "server")]
use crate::response::status_code_name;
use crate::ApiError;
#[cfg(feature = "server")]
use axum::extract::rejection::{BytesRejection, QueryRejection};
#[cfg(feature = "server")]
use axum::extract::Query;
#[cfg(feature = "server")]
use bytes::Bytes;
use serde_json::Value;

/// The request body bytes as JSON. An empty or whitespace-only body is `None`,
/// which an operation without a required input or argument takes; a body that
/// is not JSON is 400, "Request body is not valid JSON" as every generated
/// server says.
pub fn json_body_bytes(bytes: &[u8]) -> Result<Option<Value>, ApiError> {
    if bytes.iter().all(u8::is_ascii_whitespace) {
        return Ok(None);
    }
    serde_json::from_slice(bytes)
        .map(Some)
        .map_err(|_| ApiError::bad_request("Request body is not valid JSON"))
}

/// Parses a URI's query string into key-value pairs in order, matching
/// `application/x-www-form-urlencoded` (`+` as space, `%XX` UTF-8 escapes).
/// A query that does not decode as UTF-8 is 400.
pub fn query_values_from_uri(uri: &http::Uri) -> Result<QueryValues, ApiError> {
    let Some(raw) = uri.query() else {
        return Ok(QueryValues::new(Vec::new()));
    };
    if raw.is_empty() {
        return Ok(QueryValues::new(Vec::new()));
    }
    let mut pairs = Vec::new();
    for segment in raw.split('&') {
        if segment.is_empty() {
            continue;
        }
        let (key, value) = match segment.split_once('=') {
            Some((key, value)) => (key, value),
            None => (segment, ""),
        };
        let key = decode_form_component(key)?;
        let value = decode_form_component(value)?;
        pairs.push((key, value));
    }
    Ok(QueryValues::new(pairs))
}

fn decode_form_component(raw: &str) -> Result<String, ApiError> {
    let bytes = raw.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        match bytes[i] {
            b'+' => {
                out.push(b' ');
                i += 1;
            }
            b'%' => {
                let high = bytes.get(i + 1).copied().and_then(hex_nibble);
                let low = bytes.get(i + 2).copied().and_then(hex_nibble);
                match (high, low) {
                    (Some(high), Some(low)) => {
                        out.push((high << 4) | low);
                        i += 3;
                    }
                    _ => {
                        return Err(ApiError::bad_request(
                            "Failed to deserialize query string: invalid percent-encoding",
                        ));
                    }
                }
            }
            byte => {
                out.push(byte);
                i += 1;
            }
        }
    }
    String::from_utf8(out).map_err(|_| {
        ApiError::bad_request("Failed to deserialize query string: invalid UTF-8 in query")
    })
}

fn hex_nibble(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

/// The raw request body bytes, turning an axum rejection (over its size limit,
/// say) into an [`ApiError`] with its status.
#[cfg(feature = "server")]
pub fn raw_body_bytes(body: Result<Bytes, BytesRejection>) -> Result<Bytes, ApiError> {
    body.map_err(|rejection| {
        let status = rejection.status();
        ApiError::new(status, status_code_name(status), rejection.body_text())
    })
}

/// The request body as JSON. An empty body is `None`, which an operation
/// without a required input or argument takes; a body that is not JSON is
/// 400, "Request body is not valid JSON" as every generated server says,
/// and one axum could not read (over its size limit, say) is its status.
#[cfg(feature = "server")]
pub fn json_body(body: Result<Bytes, BytesRejection>) -> Result<Option<Value>, ApiError> {
    let bytes = raw_body_bytes(body)?;
    json_body_bytes(&bytes)
}

/// The query string's keys and values, every occurrence in order. A query
/// that does not decode is 400.
#[cfg(feature = "server")]
pub fn query_values(
    query: Result<Query<Vec<(String, String)>>, QueryRejection>,
) -> Result<QueryValues, ApiError> {
    match query {
        Ok(Query(pairs)) => Ok(QueryValues::new(pairs)),
        Err(rejection) => Err(ApiError::bad_request(rejection.body_text())),
    }
}

#[cfg(test)]
mod tests {
    use http::StatusCode;
    use serde_json::json;

    use super::*;

    #[test]
    fn a_body_is_json_or_nothing() {
        assert_eq!(json_body_bytes(b"").unwrap(), None);
        assert_eq!(json_body_bytes(b" \n").unwrap(), None);
        assert_eq!(
            json_body_bytes(br#"{"a":1}"#).unwrap(),
            Some(json!({"a": 1}))
        );
        assert_eq!(json_body_bytes(b"null").unwrap(), Some(Value::Null));
        let err = json_body_bytes(b"{nope").unwrap_err();
        assert_eq!(err.status, StatusCode::BAD_REQUEST);
        assert_eq!(err.code, "bad_request");
        assert_eq!(err.message, "Request body is not valid JSON");
    }

    #[test]
    fn query_values_from_uri_decodes_pairs_and_rejects_bad_utf8() {
        let uri: http::Uri = "/items?a=1&b=hello+world&a=2&tag=caf%C3%A9"
            .parse()
            .unwrap();
        let query = query_values_from_uri(&uri).unwrap();
        assert_eq!(query.all("a"), vec!["1", "2"]);
        let last = query.last_values();
        assert_eq!(last.get("b").map(String::as_str), Some("hello world"));
        assert_eq!(last.get("tag").map(String::as_str), Some("caf\u{e9}"));

        let bad: http::Uri = "/items?bad=%E9".parse().unwrap();
        assert_eq!(
            query_values_from_uri(&bad).unwrap_err().status,
            StatusCode::BAD_REQUEST
        );
    }
}
