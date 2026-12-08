//! A `FileDownload` result (D81, D141). The implementation returns the file:
//! its bytes and, when it names them, the filename, the media type, an entity
//! tag, when it last changed, and extra headers. The route answers the body
//! with a `Content-Type` the schema lists and a `Content-Disposition`,
//! `attachment` or `inline`, with `filename`, an ASCII fallback, and
//! `filename*`, the name in UTF-8 (RFC 6266, RFC 8187).
//!
//! Every file answer says `X-Content-Type-Options: nosniff`. A sandboxed one
//! adds `Content-Security-Policy: sandbox`, with the tokens the schema lists,
//! and `Cross-Origin-Resource-Policy: same-origin`. A policy the
//! implementation names beside it, in the file's headers, keeps its other
//! directives, after the sandbox, and loses any sandbox directive of its
//! own ([`sandboxed_policy`]): the sandbox is the schema's alone.
//! `Cache-Control` is the schema's, `no-store` without one.
//!
//! With an entity tag or a last-modified time, a `GET` or `HEAD` whose
//! `If-None-Match` names the tag, or, when it sends no `If-None-Match`, whose
//! `If-Modified-Since` is not before the time, is answered 304 with no body
//! (RFC 9110, 13.1).
//!
//! Held to `runtime/http/testdata/content_disposition_parity.json` and
//! `runtime/http/testdata/file_answer_parity.json`.

#[cfg(feature = "server")]
use axum::response::Response;
use bytes::Bytes;
use http::header::{
    HeaderName, CACHE_CONTROL, CONTENT_DISPOSITION, CONTENT_LENGTH, CONTENT_SECURITY_POLICY,
    CONTENT_TYPE, ETAG, IF_MODIFIED_SINCE, IF_NONE_MATCH, LAST_MODIFIED, X_CONTENT_TYPE_OPTIONS,
};
use http::{HeaderMap, HeaderValue, Method, StatusCode};
use std::time::{SystemTime, UNIX_EPOCH};

use crate::civil;
use crate::response::{error_bytes_response, REQUEST_ID_HEADER};
use crate::ApiError;

const CROSS_ORIGIN_RESOURCE_POLICY: HeaderName =
    HeaderName::from_static("cross-origin-resource-policy");

const DAYS_OF_WEEK: [&str; 7] = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS: [&str; 12] = [
    "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
];
const LONG_DAYS: [&str; 7] = [
    "Sunday",
    "Monday",
    "Tuesday",
    "Wednesday",
    "Thursday",
    "Friday",
    "Saturday",
];

/// What an implementation returns for a `FileDownload` result (D81, D141).
#[derive(Debug, Clone)]
pub struct FileDownload {
    /// The file's bytes.
    pub body: Bytes,
    /// The filename `Content-Disposition` offers; the schema's filename when `None` or empty.
    pub filename: Option<String>,
    /// The body's media type, one the schema lists in `content_type` or `content_types` (D141);
    /// the schema's `content_type` when `None` or empty. One outside the list is a 500.
    pub content_type: Option<String>,
    /// The file's entity tag (D141): an opaque value, which the route quotes,
    /// or a tag as the header carries it, `"v3"` or `W/"v3"`.
    pub etag: Option<String>,
    /// When the file last changed (D141), sent as `Last-Modified` to the second.
    pub last_modified: Option<SystemTime>,
    /// Headers beside the ones the route writes, such as `Vary`. A `Cache-Control`
    /// here replaces the schema's, and a `Content-Security-Policy` here adds its
    /// directives to a sandboxed answer's, after the sandbox, which stays the
    /// schema's ([`sandboxed_policy`]).
    pub headers: HeaderMap,
}

impl FileDownload {
    /// Creates a `FileDownload` carrying `body` with default metadata.
    pub fn new(body: impl Into<Bytes>) -> Self {
        Self {
            body: body.into(),
            filename: None,
            content_type: None,
            etag: None,
            last_modified: None,
            headers: HeaderMap::new(),
        }
    }

    #[must_use]
    pub fn with_filename(mut self, filename: impl Into<String>) -> Self {
        self.filename = Some(filename.into());
        self
    }

    #[must_use]
    pub fn with_content_type(mut self, content_type: impl Into<String>) -> Self {
        self.content_type = Some(content_type.into());
        self
    }

    #[must_use]
    pub fn with_etag(mut self, etag: impl Into<String>) -> Self {
        self.etag = Some(etag.into());
        self
    }

    #[must_use]
    pub fn with_last_modified(mut self, last_modified: SystemTime) -> Self {
        self.last_modified = Some(last_modified);
        self
    }

    #[must_use]
    pub fn with_header(mut self, name: HeaderName, value: HeaderValue) -> Self {
        self.headers.insert(name, value);
        self
    }
}

/// What a `FileDownload<C>` result's schema says of its answer (D81, D141).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct FileSpec {
    /// The `Content-Type` the route answers with by default.
    pub content_type: &'static str,
    /// Additional media types the implementation may name in `content_type`'s place.
    pub content_types: &'static [&'static str],
    /// The filename `Content-Disposition` offers when the implementation names none.
    pub filename: Option<&'static str>,
    /// `Content-Disposition`'s type, `"inline"` or `"attachment"`; `None` is `"attachment"`.
    pub disposition: Option<&'static str>,
    /// The answer's `Cache-Control`, sent as written; `None` answers `"no-store"`.
    pub cache_control: Option<&'static str>,
    /// Whether the answer carries `Content-Security-Policy: sandbox` and
    /// `Cross-Origin-Resource-Policy: same-origin`.
    pub sandbox: bool,
    /// Sandbox allowance tokens (e.g. `"allow-scripts"`). Non-empty implies sandbox.
    pub sandbox_allow: &'static [&'static str],
}

impl FileSpec {
    /// The `Content-Security-Policy` of a sandboxed file answer; `None` for none.
    pub fn sandbox_policy(&self) -> Option<String> {
        if !self.sandbox && self.sandbox_allow.is_empty() {
            return None;
        }
        if self.sandbox_allow.is_empty() {
            return Some("sandbox".to_owned());
        }
        let mut policy = String::from("sandbox");
        for token in self.sandbox_allow {
            policy.push(' ');
            policy.push_str(token);
        }
        Some(policy)
    }
}

/// ASCII whitespace, which parts a directive's name from its value and
/// surrounds a directive.
const POLICY_SPACE: [char; 5] = ['\t', '\n', '\x0c', '\r', ' '];

/// The `Content-Security-Policy` of a sandboxed file answer whose
/// implementation names a policy too: `sandbox`, the schema's
/// ([`FileSpec::sandbox_policy`]), then the directives of `policies`, the
/// values of the implementation's header, as it wrote them. `sandbox
/// allow-scripts` and `default-src 'none'; frame-ancestors 'self'` answer
/// `sandbox allow-scripts; default-src 'none'; frame-ancestors 'self'`.
///
/// The sandbox stays the schema's: every `sandbox` directive of `policies`
/// is left out, whatever its case. A browser reads the first directive of a
/// name in a policy and the last sandbox of a list of policies, so one the
/// implementation wrote could otherwise stand in for the schema's. A value
/// with commas, and each value past the first, is a list of policies: the
/// sandbox joins the first that keeps a directive, and the others follow it
/// as policies of their own. Policies that keep no directive answer the
/// sandbox alone. Held to `runtime/http/testdata/file_answer_parity.json`.
pub fn sandboxed_policy<'a>(sandbox: &str, policies: impl IntoIterator<Item = &'a str>) -> String {
    let mut kept: Vec<String> = Vec::new();
    for serialized in policies.into_iter().flat_map(|value| value.split(',')) {
        let directives: Vec<&str> = serialized
            .split(';')
            .map(|directive| directive.trim_matches(POLICY_SPACE))
            .filter(|directive| {
                let name = directive.split(POLICY_SPACE).next().unwrap_or_default();
                !directive.is_empty() && !name.eq_ignore_ascii_case("sandbox")
            })
            .collect();
        if !directives.is_empty() {
            kept.push(directives.join("; "));
        }
    }
    match kept.first_mut() {
        None => sandbox.to_owned(),
        Some(first) => {
            first.insert_str(0, "; ");
            first.insert_str(0, sandbox);
            kept.join(", ")
        }
    }
}

/// The name a filename offers once its directories and control characters are
/// dropped: what follows the last `/` or `\`, without C0 controls or DEL.
pub fn download_filename(name: &str) -> String {
    let base = match name.rfind(['/', '\\']) {
        Some(index) => &name[index + 1..],
        None => name,
    };
    let cleaned: String = base
        .chars()
        .filter(|ch| !((*ch as u32) < 0x20 || (*ch as u32) == 0x7f))
        .collect();
    if cleaned == "." || cleaned == ".." {
        String::new()
    } else {
        cleaned
    }
}

/// RFC 8187's `attr-char`: what `filename*` carries without percent-encoding.
fn is_attr_char(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || b"!#$&+-.^_`|~".contains(&byte)
}

/// The `Content-Disposition` of a file named `name`: `attachment`, or with a
/// name, `attachment; filename="<ASCII>"; filename*=UTF-8''<encoded>`, where
/// the ASCII fallback has each character outside printable ASCII, and each of
/// `"`, `\` and `%`, replaced by `_`. `disposition` `"inline"` writes that
/// word in `attachment`'s place (D141).
pub fn content_disposition(name: Option<&str>, disposition: Option<&str>) -> String {
    let disp = match disposition {
        Some(value) if !value.is_empty() => value,
        _ => "attachment",
    };
    let filename = download_filename(name.unwrap_or(""));
    if filename.is_empty() {
        return disp.to_owned();
    }
    let mut fallback = String::with_capacity(filename.len());
    let mut encoded = String::with_capacity(filename.len());
    let mut utf8_buf = [0u8; 4];
    for ch in filename.chars() {
        let code = ch as u32;
        if (0x20..=0x7e).contains(&code) && !matches!(ch, '"' | '\\' | '%') {
            fallback.push(ch);
        } else {
            fallback.push('_');
        }
        for &byte in ch.encode_utf8(&mut utf8_buf).as_bytes() {
            if is_attr_char(byte) {
                encoded.push(byte as char);
            } else {
                use std::fmt::Write as _;
                let _ = write!(&mut encoded, "%{byte:02X}");
            }
        }
    }
    format!(r#"{disp}; filename="{fallback}"; filename*=UTF-8''{encoded}"#)
}

/// Printable ASCII excluding space (0x20) and double quote (0x22).
fn is_tag_char(byte: u8) -> bool {
    byte == 0x21 || (0x23..=0x7e).contains(&byte)
}

/// The `ETag` header of a tag an implementation names (D141): the tag itself
/// when it is written as the header carries one, `"v3"` or `W/"v3"`, and the
/// value in quotes otherwise. A value that holds a quote, a space or a
/// character outside printable ASCII is refused.
pub fn entity_tag(tag: &str) -> Result<String, String> {
    let quoted = tag.strip_prefix("W/").unwrap_or(tag);
    if quoted.len() >= 2 && quoted.starts_with('"') && quoted.ends_with('"') {
        let inner = &quoted[1..quoted.len() - 1];
        if inner.bytes().all(is_tag_char) {
            return Ok(tag.to_owned());
        }
    }
    if !tag.is_empty() && tag.bytes().all(is_tag_char) {
        return Ok(format!(r#""{tag}""#));
    }
    Err(format!(
        "a FileDownload etag is printable ASCII with no space and no quote, or a quoted tag, not {tag:?}"
    ))
}

/// Whether `If-None-Match` names `etag`, by weak comparison (RFC 9110, 8.8.3.2):
/// `*` names every tag, and a list names the tags it holds, a `W/` prefix on
/// either side ignored. A list that does not parse names nothing past the point
/// it stops parsing.
pub fn if_none_match_names(header: &str, etag: &str) -> bool {
    let opaque = etag.strip_prefix("W/").unwrap_or(etag);
    let mut rest = header.trim();
    if rest == "*" {
        return true;
    }
    while !rest.is_empty() {
        rest = rest.strip_prefix("W/").unwrap_or(rest);
        if !rest.starts_with('"') {
            return false;
        }
        let Some(end) = rest[1..].find('"') else {
            return false;
        };
        if &rest[..end + 2] == opaque {
            return true;
        }
        rest = rest[end + 2..].trim_start_matches([' ', '\t']);
        if rest.is_empty() {
            return false;
        }
        let Some(after_comma) = rest.strip_prefix(',') else {
            return false;
        };
        rest = after_comma.trim_start_matches([' ', '\t', ',']);
    }
    false
}

fn month_index(name: &str) -> Option<i64> {
    MONTHS
        .iter()
        .position(|&candidate| candidate == name)
        .map(|i| (i + 1) as i64)
}

fn parse_two_digits(s: &str) -> Option<i64> {
    let bytes = s.as_bytes();
    if bytes.len() == 2 && bytes[0].is_ascii_digit() && bytes[1].is_ascii_digit() {
        Some(i64::from(bytes[0] - b'0') * 10 + i64::from(bytes[1] - b'0'))
    } else {
        None
    }
}

fn parse_four_digits(s: &str) -> Option<i64> {
    let bytes = s.as_bytes();
    if bytes.len() == 4 && bytes.iter().all(u8::is_ascii_digit) {
        s.parse::<i64>().ok()
    } else {
        None
    }
}

fn parse_clock(s: &str) -> Option<(i64, i64, i64)> {
    let bytes = s.as_bytes();
    if bytes.len() != 8 || bytes[2] != b':' || bytes[5] != b':' {
        return None;
    }
    let hour = parse_two_digits(&s[0..2])?;
    let minute = parse_two_digits(&s[3..5])?;
    let second = parse_two_digits(&s[6..8])?;
    Some((hour, minute, second))
}

fn utc_seconds(
    year: i64,
    month: i64,
    day: i64,
    hour: i64,
    minute: i64,
    second: i64,
) -> Option<i64> {
    if !(1..=12).contains(&month)
        || !(1..=31).contains(&day)
        || hour > 23
        || minute > 59
        || second > 59
    {
        return None;
    }
    let days = civil::to_days(year, month, day);
    let (check_y, check_m, check_d) = civil::from_days(days);
    if check_y != year || check_m != month || check_d != day {
        return None;
    }
    Some(days * 86_400 + hour * 3600 + minute * 60 + second)
}

/// The time an HTTP date names, in seconds since the Unix epoch: the fixed
/// format (`Sun, 06 Nov 1994 08:49:37 GMT`), and the two obsolete formats
/// (`Sunday, 06-Nov-94 08:49:37 GMT`, year 1969..=2068, and
/// `Sun Nov  6 08:49:37 1994`) (RFC 9110, 5.6.7). The day of the week is not
/// checked against the date. Returns `None` for anything else.
pub fn parse_http_date(value: &str) -> Option<i64> {
    // 1. IMF-fixdate: "Sun, 06 Nov 1994 08:49:37 GMT" (29 bytes)
    if value.len() == 29 {
        let day_name = &value[0..3];
        if DAYS_OF_WEEK.contains(&day_name)
            && &value[3..5] == ", "
            && &value[7..8] == " "
            && &value[11..12] == " "
            && &value[16..17] == " "
            && &value[25..29] == " GMT"
        {
            let day = parse_two_digits(&value[5..7])?;
            let month = month_index(&value[8..11])?;
            let year = parse_four_digits(&value[12..16])?;
            let (hour, minute, second) = parse_clock(&value[17..25])?;
            return utc_seconds(year, month, day, hour, minute, second);
        }
    }

    // 2. RFC 850: "Sunday, 06-Nov-94 08:49:37 GMT"
    if let Some((day_name, rest)) = value.split_once(", ") {
        if LONG_DAYS.contains(&day_name)
            && rest.len() == 22
            && &rest[2..3] == "-"
            && &rest[6..7] == "-"
            && &rest[9..10] == " "
            && &rest[18..22] == " GMT"
        {
            let day = parse_two_digits(&rest[0..2])?;
            let month = month_index(&rest[3..6])?;
            let short_year = parse_two_digits(&rest[7..9])?;
            let year = if short_year >= 69 {
                1900 + short_year
            } else {
                2000 + short_year
            };
            let (hour, minute, second) = parse_clock(&rest[10..18])?;
            return utc_seconds(year, month, day, hour, minute, second);
        }
    }

    // 3. asctime: "Sun Nov  6 08:49:37 1994" (24 bytes)
    if value.len() == 24 {
        let day_name = &value[0..3];
        if DAYS_OF_WEEK.contains(&day_name)
            && &value[3..4] == " "
            && &value[7..8] == " "
            && &value[10..11] == " "
            && &value[19..20] == " "
        {
            let month = month_index(&value[4..7])?;
            let day_bytes = &value.as_bytes()[8..10];
            let day = if day_bytes[0] == b' ' && day_bytes[1].is_ascii_digit() {
                i64::from(day_bytes[1] - b'0')
            } else {
                parse_two_digits(&value[8..10])?
            };
            let (hour, minute, second) = parse_clock(&value[11..19])?;
            let year = parse_four_digits(&value[20..24])?;
            return utc_seconds(year, month, day, hour, minute, second);
        }
    }

    None
}

/// Formats seconds since the Unix epoch as an HTTP IMF-fixdate in GMT:
/// `Sun, 01 Mar 2026 00:00:00 GMT`.
pub fn format_http_date(seconds: i64) -> String {
    let days = seconds.div_euclid(86_400);
    let of_day = seconds.rem_euclid(86_400);
    let (year, month, day) = civil::from_days(days);
    // 1970-01-01 was Thursday (index 4 in Sun=0..Sat=6).
    let weekday = (days + 4).rem_euclid(7) as usize;
    let month_name = MONTHS[(month - 1) as usize];
    let hour = of_day / 3600;
    let minute = (of_day % 3600) / 60;
    let second = of_day % 60;
    format!(
        "{}, {:02} {} {:04} {:02}:{:02}:{:02} GMT",
        DAYS_OF_WEEK[weekday], day, month_name, year, hour, minute, second
    )
}

fn system_time_seconds(time: SystemTime) -> i64 {
    match time.duration_since(UNIX_EPOCH) {
        Ok(since) => i64::try_from(since.as_secs()).unwrap_or(i64::MAX),
        Err(before) => {
            let d = before.duration();
            let secs = i64::try_from(d.as_secs()).unwrap_or(i64::MAX);
            if d.subsec_nanos() > 0 {
                -secs - 1
            } else {
                -secs
            }
        }
    }
}

/// Whether a request's validators say its copy of the file is current (D141):
/// its `If-None-Match` names `etag`, or, when it sends no `If-None-Match`, its
/// `If-Modified-Since` is at or after `last_modified_secs`. Only `GET` or
/// `HEAD` is conditional.
pub fn not_modified(
    method: &Method,
    headers: &HeaderMap,
    etag: Option<&str>,
    last_modified_secs: Option<i64>,
) -> bool {
    if *method != Method::GET && *method != Method::HEAD {
        return false;
    }
    let mut inm_values = headers.get_all(IF_NONE_MATCH).iter().peekable();
    if inm_values.peek().is_some() {
        let Some(etag) = etag else {
            return false;
        };
        let joined: Vec<&str> = inm_values.filter_map(|v| v.to_str().ok()).collect();
        return if_none_match_names(&joined.join(", "), etag);
    }
    let Some(last_modified_secs) = last_modified_secs else {
        return false;
    };
    let Some(since_header) = headers.get(IF_MODIFIED_SINCE).and_then(|v| v.to_str().ok()) else {
        return false;
    };
    parse_http_date(since_header).is_some_and(|since| last_modified_secs <= since)
}

/// Answers a `FileDownload` result as a whole `http::Response<Bytes>` (D81,
/// D141): validates the implementation's media type and entity tag, writes the
/// file's headers and security headers, answers 304 when conditional validators
/// match, or 200 with the body otherwise.
pub fn download_bytes_response(
    result: Result<FileDownload, ApiError>,
    spec: &FileSpec,
    method: &Method,
    request_headers: &HeaderMap,
    request_id: Option<&str>,
) -> http::Response<Bytes> {
    let file = match result {
        Ok(file) => file,
        Err(err) => return error_bytes_response(err),
    };
    let content_type = match file.content_type.as_deref() {
        Some(ct) if !ct.is_empty() => {
            if ct != spec.content_type && !spec.content_types.contains(&ct) {
                return error_bytes_response(ApiError::internal("An unexpected error occurred"));
            }
            ct
        }
        _ => spec.content_type,
    };
    let etag = match file.etag.as_deref() {
        Some(raw) if !raw.is_empty() => match entity_tag(raw) {
            Ok(tag) => Some(tag),
            Err(_) => {
                return error_bytes_response(ApiError::internal("An unexpected error occurred"));
            }
        },
        _ => None,
    };
    let last_modified_secs = file.last_modified.map(system_time_seconds);

    let mut headers = HeaderMap::new();
    let default_cache = spec.cache_control.unwrap_or("no-store");
    if let Ok(value) = HeaderValue::from_str(default_cache) {
        headers.insert(CACHE_CONTROL, value);
    }
    for name in file.headers.keys() {
        headers.remove(name);
        for value in file.headers.get_all(name) {
            headers.append(name, value.clone());
        }
    }
    headers.insert(X_CONTENT_TYPE_OPTIONS, HeaderValue::from_static("nosniff"));
    if let Some(sandbox) = spec.sandbox_policy() {
        // The file's policy keeps its other directives; the sandbox is the
        // spec's. A value that is not text is left out with its sandbox.
        let policy = sandboxed_policy(
            &sandbox,
            headers
                .get_all(CONTENT_SECURITY_POLICY)
                .iter()
                .filter_map(|value| value.to_str().ok()),
        );
        let value = HeaderValue::from_str(&policy)
            .or_else(|_| HeaderValue::from_str(&sandbox))
            .unwrap_or_else(|_| HeaderValue::from_static("sandbox"));
        headers.insert(CONTENT_SECURITY_POLICY, value);
        headers.insert(
            CROSS_ORIGIN_RESOURCE_POLICY,
            HeaderValue::from_static("same-origin"),
        );
    }
    if let Some(ref tag) = etag {
        if let Ok(value) = HeaderValue::from_str(tag) {
            headers.insert(ETAG, value);
        }
    }
    if let Some(secs) = last_modified_secs {
        if let Ok(value) = HeaderValue::from_str(&format_http_date(secs)) {
            headers.insert(LAST_MODIFIED, value);
        }
    }
    if let Some(id) = request_id {
        if !id.is_empty() {
            if let Ok(value) = HeaderValue::from_str(id) {
                headers.insert(REQUEST_ID_HEADER, value);
            }
        }
    }
    if not_modified(method, request_headers, etag.as_deref(), last_modified_secs) {
        headers.remove(CONTENT_TYPE);
        headers.remove(CONTENT_LENGTH);
        headers.remove(CONTENT_DISPOSITION);
        let mut response = http::Response::new(Bytes::new());
        *response.status_mut() = StatusCode::NOT_MODIFIED;
        *response.headers_mut() = headers;
        return response;
    }

    let filename = file
        .filename
        .as_deref()
        .filter(|name| !name.is_empty())
        .or(spec.filename);
    if let Ok(value) = HeaderValue::from_str(content_type) {
        headers.insert(CONTENT_TYPE, value);
    }
    if let Ok(value) = HeaderValue::from_str(&content_disposition(filename, spec.disposition)) {
        headers.insert(CONTENT_DISPOSITION, value);
    }
    let mut response = http::Response::new(file.body);
    *response.status_mut() = StatusCode::OK;
    *response.headers_mut() = headers;
    response
}

/// Answers a `FileDownload` result as an axum `Response` (D81, D141).
#[cfg(feature = "server")]
pub fn download_response(
    result: Result<FileDownload, ApiError>,
    spec: &FileSpec,
    method: &Method,
    request_headers: &HeaderMap,
    request_id: Option<&str>,
) -> Response {
    download_bytes_response(result, spec, method, request_headers, request_id)
        .map(axum::body::Body::from)
}
