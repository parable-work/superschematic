//! The pure parts of the OAuth 2.1 authorization server (#695), held to the
//! parity corpus (`runtime/http/testdata/oauth_parity.json`): PKCE (S256),
//! redirect URI matching (including RFC 8252 loopback port handling), public
//! base URL derivation, RFC 9728 / RFC 8414 discovery metadata, MCP 401
//! `WWW-Authenticate` challenges, scope parsing, and audience checks.

use std::collections::HashSet;

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use super::cross_origin::{hostname_of, is_loopback_host, origin_parts};

/// The MCP endpoint's path under an API's base (`mcp::MCP_PATH`), the
/// protected resource's path.
pub const OAUTH_RESOURCE_PATH: &str = "/api/mcp";

/// The well-known paths of the discovery documents, at an origin's root.
pub const PROTECTED_RESOURCE_METADATA_PATH: &str = "/.well-known/oauth-protected-resource";
pub const AUTHORIZATION_SERVER_METADATA_PATH: &str = "/.well-known/oauth-authorization-server";
pub const OPENID_CONFIGURATION_PATH: &str = "/.well-known/openid-configuration";

/// The OAuth 2.1 protocol endpoints, under the API's base.
pub const OAUTH_AUTHORIZE_PATH: &str = "/oauth/authorize";
pub const OAUTH_TOKEN_PATH: &str = "/oauth/token";
pub const OAUTH_REGISTER_PATH: &str = "/oauth/register";
pub const OAUTH_REVOKE_PATH: &str = "/oauth/revoke";
pub const OAUTH_CONSENT_PATH: &str = "/oauth/consent";

/// The scope a client asks for a refresh token's life with, beside the API's
/// permission names.
pub const OFFLINE_ACCESS_SCOPE: &str = "offline_access";

/// Whether `verifier` is a PKCE code verifier (RFC 7636 section 4.1): 43 to
/// 128 characters of ASCII letters, digits, `-`, `.`, `_` and `~`.
pub fn is_code_verifier(verifier: &str) -> bool {
    let len = verifier.len();
    (43..=128).contains(&len)
        && verifier
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'.' | b'_' | b'~'))
}

/// Whether `challenge` has an S256 challenge's shape: 43 characters of
/// base64url (an unpadded SHA-256).
pub fn is_code_challenge(challenge: &str) -> bool {
    challenge.len() == 43
        && challenge
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

/// The S256 challenge of `verifier`: unpadded base64url of its SHA-256.
pub fn code_challenge_of(verifier: &str) -> String {
    let digest = aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, verifier.as_bytes());
    URL_SAFE_NO_PAD.encode(digest.as_ref())
}

/// Whether `verifier` answers `challenge` under S256, the one method the
/// server takes.
pub fn verify_code_challenge(verifier: &str, challenge: &str) -> bool {
    is_code_verifier(verifier)
        && is_code_challenge(challenge)
        && code_challenge_of(verifier) == challenge
}

struct RedirectParts {
    scheme: String,
    hostname: String,
    rest: String,
}

fn redirect_parts(uri: &str) -> Option<RedirectParts> {
    let u = origin_parts(uri)?;
    if u.opaque || u.host.is_empty() || u.user || u.has_fragment || uri.contains('#') {
        return None;
    }
    if u.scheme != "https" && u.scheme != "http" {
        return None;
    }
    let host_text = String::from_utf8_lossy(&u.host);
    let hostname = hostname_of(&host_text).to_ascii_lowercase();
    let authority_len = u.scheme.len() + "://".len();
    let after_scheme = uri.get(authority_len..)?;
    let rest = match after_scheme.find(['/', '?']) {
        Some(idx) => &after_scheme[idx..],
        None => "",
    };
    Some(RedirectParts {
        scheme: u.scheme,
        hostname,
        rest: rest.to_owned(),
    })
}

/// Whether `uri` is a loopback redirect: `http` on `localhost`, `127.0.0.1`
/// or `[::1]` (RFC 8252 section 7.3).
pub fn is_loopback_redirect(uri: &str) -> bool {
    redirect_parts(uri).is_some_and(|p| p.scheme == "http" && is_loopback_host(&p.hostname))
}

/// Whether `uri` is one a client may register: an `https` URL, or an `http`
/// loopback URL, with no fragment or userinfo.
pub fn is_allowed_redirect(uri: &str) -> bool {
    redirect_parts(uri).is_some_and(|p| p.scheme == "https" || is_loopback_host(&p.hostname))
}

/// Whether `given` matches one of `registered`: exact string match, or for
/// an `http` loopback redirect, matching scheme, host, path and query with
/// the port ignored (RFC 8252 section 7.3).
pub fn redirect_matches(registered: &[String], given: &str) -> bool {
    if registered.iter().any(|r| r == given) {
        return true;
    }
    let Some(g) = redirect_parts(given) else {
        return false;
    };
    if g.scheme != "http" || !is_loopback_host(&g.hostname) {
        return false;
    }
    registered.iter().any(|candidate| {
        redirect_parts(candidate)
            .is_some_and(|r| r.scheme == "http" && r.hostname == g.hostname && r.rest == g.rest)
    })
}

/// The host (and optional port) a redirect sends the browser to, as the
/// consent page shows it; empty string for an unparseable URL.
pub fn redirect_host(uri: &str) -> String {
    origin_parts(uri)
        .map(|u| String::from_utf8_lossy(&u.host).into_owned())
        .unwrap_or_default()
}

fn is_url_path_char(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b"._~!$&'()*+,;=:@%/-".contains(&b)
}

pub(crate) fn clean_forwarded_prefix(prefix: Option<&str>) -> String {
    let trimmed = prefix.unwrap_or_default().trim();
    if !trimmed.starts_with('/') || !trimmed.bytes().skip(1).all(is_url_path_char) {
        return String::new();
    }
    trimmed.trim_end_matches('/').to_owned()
}

/// The URL an API is reached at from outside: `configured` when non-empty,
/// otherwise the request's scheme and `host` plus a valid `X-Forwarded-Prefix`,
/// without a trailing slash.
pub fn public_base_of(
    configured: &str,
    request_url: &str,
    host: &str,
    forwarded_prefix: Option<&str>,
) -> String {
    if !configured.is_empty() {
        return configured.to_owned();
    }
    let scheme = origin_parts(request_url)
        .filter(|p| !p.scheme.is_empty())
        .map_or_else(|| "http".to_owned(), |p| p.scheme);
    let path = clean_forwarded_prefix(forwarded_prefix);
    format!("{scheme}://{host}{path}")
}

/// The path of a URL without trailing slashes; empty string for the root.
pub fn path_of(url: &str) -> String {
    let Some(parts) = origin_parts(url) else {
        return String::new();
    };
    if parts.path_str == "/" {
        return String::new();
    }
    parts.path_str.trim_end_matches('/').to_owned()
}

/// The `<scheme>://<host>[:<port>]` origin of a URL, dropping default ports
/// (`:80` for `http`, `:443` for `https`).
pub fn origin_of(url: &str) -> String {
    let Some(parts) = origin_parts(url) else {
        return String::new();
    };
    let host_raw = String::from_utf8_lossy(&parts.host);
    let host = match parts.scheme.as_str() {
        "https" => host_raw.strip_suffix(":443").unwrap_or(&host_raw),
        "http" => host_raw.strip_suffix(":80").unwrap_or(&host_raw),
        _ => &host_raw,
    };
    format!("{}://{host}", parts.scheme)
}

/// What the discovery documents say of a server.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthMetadataOptions {
    /// The API's public base, `public_base_of`'s answer: the issuer.
    pub base: String,
    /// The API's permission names, which the scopes are, sorted, with
    /// `offline_access` after them.
    pub scopes: Vec<String>,
    /// Whether a client may name itself by a metadata document's URL.
    pub metadata_documents: bool,
    /// Whether a client may register dynamically.
    pub registration: bool,
}

/// The scopes a server takes: its permission names, each once in code-point
/// order, followed by `offline_access`.
pub fn scopes_of(permissions: &[String]) -> Vec<String> {
    let mut names: Vec<String> = permissions
        .iter()
        .filter(|p| p.as_str() != OFFLINE_ACCESS_SCOPE)
        .cloned()
        .collect();
    names.sort();
    names.dedup();
    names.push(OFFLINE_ACCESS_SCOPE.to_owned());
    names
}

/// The protected resource's URL: the API's MCP endpoint under its base.
pub fn resource_of(base: &str) -> String {
    format!("{base}{OAUTH_RESOURCE_PATH}")
}

/// The protected resource metadata (RFC 9728) of the API's MCP endpoint.
pub fn protected_resource_metadata(options: &OAuthMetadataOptions) -> Value {
    json!({
        "resource": resource_of(&options.base),
        "authorization_servers": [&options.base],
        "scopes_supported": scopes_of(&options.scopes),
        "bearer_methods_supported": ["header"],
    })
}

/// The authorization server metadata (RFC 8414) of the API.
pub fn authorization_server_metadata(options: &OAuthMetadataOptions) -> Value {
    let base = &options.base;
    let mut map = Map::new();
    map.insert("issuer".to_owned(), Value::String(base.clone()));
    map.insert(
        "authorization_endpoint".to_owned(),
        Value::String(format!("{base}{OAUTH_AUTHORIZE_PATH}")),
    );
    map.insert(
        "token_endpoint".to_owned(),
        Value::String(format!("{base}{OAUTH_TOKEN_PATH}")),
    );
    if options.registration {
        map.insert(
            "registration_endpoint".to_owned(),
            Value::String(format!("{base}{OAUTH_REGISTER_PATH}")),
        );
    }
    map.insert(
        "revocation_endpoint".to_owned(),
        Value::String(format!("{base}{OAUTH_REVOKE_PATH}")),
    );
    map.insert("response_types_supported".to_owned(), json!(["code"]));
    map.insert("response_modes_supported".to_owned(), json!(["query"]));
    map.insert(
        "grant_types_supported".to_owned(),
        json!(["authorization_code", "refresh_token"]),
    );
    map.insert(
        "code_challenge_methods_supported".to_owned(),
        json!(["S256"]),
    );
    map.insert(
        "token_endpoint_auth_methods_supported".to_owned(),
        json!(["none"]),
    );
    map.insert(
        "revocation_endpoint_auth_methods_supported".to_owned(),
        json!(["none"]),
    );
    map.insert(
        "client_id_metadata_document_supported".to_owned(),
        Value::Bool(options.metadata_documents),
    );
    map.insert(
        "authorization_response_iss_parameter_supported".to_owned(),
        Value::Bool(true),
    );
    map.insert(
        "scopes_supported".to_owned(),
        Value::Array(
            scopes_of(&options.scopes)
                .into_iter()
                .map(Value::String)
                .collect(),
        ),
    );
    Value::Object(map)
}

/// The well-known discovery paths for a base URL.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DiscoveryPaths {
    pub protected_resource: Vec<String>,
    pub authorization_server: Vec<String>,
}

fn unique_ordered(paths: Vec<String>) -> Vec<String> {
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for p in paths {
        if seen.insert(p.clone()) {
            out.push(p);
        }
    }
    out
}

/// The paths a discovery document answers at under an origin's root.
pub fn discovery_paths(base: &str) -> DiscoveryPaths {
    let issuer_path = path_of(base);
    let resource_path = path_of(&resource_of(base));
    DiscoveryPaths {
        protected_resource: unique_ordered(vec![
            PROTECTED_RESOURCE_METADATA_PATH.to_owned(),
            format!("{PROTECTED_RESOURCE_METADATA_PATH}{resource_path}"),
        ]),
        authorization_server: unique_ordered(vec![
            AUTHORIZATION_SERVER_METADATA_PATH.to_owned(),
            format!("{AUTHORIZATION_SERVER_METADATA_PATH}{issuer_path}"),
            OPENID_CONFIGURATION_PATH.to_owned(),
            format!("{OPENID_CONFIGURATION_PATH}{issuer_path}"),
            format!("{issuer_path}{OPENID_CONFIGURATION_PATH}"),
        ]),
    }
}

/// The `WWW-Authenticate` header value of the MCP endpoint's 401 response
/// (RFC 9728 section 5.1).
pub fn bearer_challenge(base: &str, invalid_token: bool) -> String {
    let metadata = format!(
        "{}{PROTECTED_RESOURCE_METADATA_PATH}{}",
        origin_of(base),
        path_of(&resource_of(base))
    );
    if invalid_token {
        format!("Bearer resource_metadata=\"{metadata}\", error=\"invalid_token\"")
    } else {
        format!("Bearer resource_metadata=\"{metadata}\"")
    }
}

/// The scope string's names (RFC 6749 section 3.3): split on spaces, each
/// once in order; `None` if it holds anything other than printable ASCII
/// excluding `"` and `\`.
pub fn scope_names(scope: &str) -> Option<Vec<String>> {
    if !scope
        .bytes()
        .all(|b| b == b' ' || b == 0x21 || (0x23..=0x5b).contains(&b) || (0x5d..=0x7e).contains(&b))
    {
        return None;
    }
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for part in scope.split(' ') {
        if !part.is_empty() && seen.insert(part) {
            out.push(part.to_owned());
        }
    }
    Some(out)
}

/// Percent-encodes `value` as `application/x-www-form-urlencoded` (WHATWG
/// `URLSearchParams` encoding: spaces as `+`, unreserved ASCII kept, other
/// bytes `%XX`).
pub(crate) fn form_encode(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for byte in value.bytes() {
        match byte {
            b' ' => out.push('+'),
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'*' | b'-' | b'.' | b'_' => {
                out.push(char::from(byte));
            }
            other => {
                use std::fmt::Write;
                let _ = write!(out, "%{other:02X}");
            }
        }
    }
    out
}

/// Decodes an `application/x-www-form-urlencoded` key or value (`+` -> space,
/// `%XX` -> byte, lossy UTF-8).
pub(crate) fn form_decode(input: &str) -> String {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        match bytes[i] {
            b'+' => {
                out.push(b' ');
                i += 1;
            }
            b'%' if i + 2 < bytes.len() => {
                let hi = char::from(bytes[i + 1]).to_digit(16);
                let lo = char::from(bytes[i + 2]).to_digit(16);
                if let (Some(h), Some(l)) = (hi, lo) {
                    out.push((h << 4 | l) as u8);
                    i += 3;
                } else {
                    out.push(b'%');
                    i += 1;
                }
            }
            other => {
                out.push(other);
                i += 1;
            }
        }
    }
    String::from_utf8_lossy(&out).into_owned()
}

/// Parses an `application/x-www-form-urlencoded` query or body string into
/// ordered `(name, value)` pairs.
pub fn parse_form_urlencoded(input: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    for pair in input.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (k, v) = match pair.split_once('=') {
            Some((k, v)) => (k, v),
            None => (pair, ""),
        };
        out.push((form_decode(k), form_decode(v)));
    }
    out
}

/// Appends query parameters to `uri` (preserving any existing query).
pub fn redirect_with(uri: &str, params: &[(&str, Option<&str>)]) -> String {
    let mut pairs = Vec::new();
    for (name, value) in params {
        if let Some(value) = value {
            pairs.push(format!("{}={}", form_encode(name), form_encode(value)));
        }
    }
    if pairs.is_empty() {
        return uri.to_owned();
    }
    let query = pairs.join("&");
    let (base, fragment) = match uri.split_once('#') {
        Some((b, f)) => (b, Some(f)),
        None => (uri, None),
    };
    let mut out = base.to_owned();
    // Ensure a bare origin without path gets `/` before `?`, matching `new URL`.
    if let Some(scheme_end) = out.find("://") {
        let after = &out[scheme_end + 3..];
        if !after.contains('/') && !after.contains('?') {
            out.push('/');
        }
    }
    if out.contains('?') {
        if !out.ends_with('?') && !out.ends_with('&') {
            out.push('&');
        }
    } else {
        out.push('?');
    }
    out.push_str(&query);
    if let Some(frag) = fragment {
        out.push('#');
        out.push_str(frag);
    }
    out
}

/// Whom an access token must be for (RFC 8707): the API's resource, its
/// public base's MCP endpoint.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthAudience {
    /// The config's `publicBaseUrl`, or empty string.
    pub configured: String,
    pub host: String,
    pub forwarded_prefix: Option<String>,
}

/// Whether a grant's `resource` matches `audience`.
pub fn audience_holds(resource: &str, audience: &OAuthAudience) -> bool {
    if !audience.configured.is_empty() {
        return resource == resource_of(&audience.configured);
    }
    let expected = format!(
        "//{}{}{OAUTH_RESOURCE_PATH}",
        audience.host,
        clean_forwarded_prefix(audience.forwarded_prefix.as_deref())
    );
    let stripped = resource
        .strip_prefix("https:")
        .or_else(|| resource.strip_prefix("http:"))
        .unwrap_or(resource);
    stripped == expected
}
