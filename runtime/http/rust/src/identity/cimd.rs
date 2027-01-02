//! Client ID Metadata Documents (#695): a client names itself by an `https`
//! URL, and the authorization server fetches the JSON document there, whose
//! `client_id` is that URL. The fetch is SSRF-guarded: `https` alone, to a
//! name that resolves to no private, loopback or link-local address, at most
//! 5 s and 16 KB, and at most 3 same-host `https` redirects.
//!
//! With the `http-client` feature, [`HttpClientMetadataFetcher`] fetches
//! documents over `reqwest`. Without `http-client`, [`default_metadata_fetcher`]
//! returns a fetcher that reports the missing feature, while callers can still
//! supply a custom [`ClientMetadataFetcher`] through [`super::OAuthOptions`].

use std::fmt;
use std::sync::Arc;

use async_trait::async_trait;
use serde_json::Value;

use super::cross_origin::{hostname_of, origin_parts};
use super::oauth_protocol::is_allowed_redirect;

/// The most bytes a metadata document holds, and how long its fetch may take.
pub const METADATA_DOCUMENT_MAX_BYTES: usize = 16 * 1024;
pub const METADATA_DOCUMENT_TIMEOUT_MS: u64 = 5000;
/// Default and maximum cache TTLs for fetched metadata documents, in seconds.
pub const METADATA_DOCUMENT_DEFAULT_TTL_SECONDS: u64 = 60 * 60;
pub const METADATA_DOCUMENT_MAX_TTL_SECONDS: u64 = 24 * 60 * 60;

#[cfg(feature = "http-client")]
const MAX_REDIRECTS: usize = 3;
const MAX_REDIRECT_URIS: usize = 10;
const MAX_CLIENT_NAME: usize = 100;

/// A metadata document, as the server keeps it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ClientMetadata {
    pub client_id: String,
    pub name: String,
    pub uri: Option<String>,
    pub redirect_uris: Vec<String>,
    /// How long the document may be kept, from its response's `Cache-Control`.
    pub ttl_seconds: u64,
}

/// A metadata document the server refuses, or could not fetch.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ClientMetadataError(pub String);

impl ClientMetadataError {
    pub fn new(message: impl Into<String>) -> Self {
        Self(format!("oauth: client metadata: {}", message.into()))
    }
}

impl fmt::Display for ClientMetadataError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for ClientMetadataError {}

/// Fetches the metadata document a `client_id` URL names.
#[async_trait]
pub trait ClientMetadataFetcher: Send + Sync {
    async fn fetch(&self, client_id: &str) -> Result<ClientMetadata, ClientMetadataError>;
}

/// The reason `client_id` is no metadata document's URL
/// (`draft-ietf-oauth-client-id-metadata-document` section 3): `https`, a
/// host, a non-root path, and no user, fragment or dot segment; `None` for
/// one that is valid.
pub fn metadata_document_url_problem(client_id: &str) -> Option<&'static str> {
    let u = origin_parts(client_id)?;
    if u.scheme != "https" || u.host.is_empty() || u.opaque {
        return Some("it is not an https URL");
    }
    if u.user {
        return Some("it has a user");
    }
    if u.has_fragment || client_id.contains('#') {
        return Some("it has a fragment");
    }
    if u.path_str.is_empty() || u.path_str == "/" {
        return Some("it has no path");
    }
    if u.path_str
        .split('/')
        .any(|segment| segment == "." || segment == "..")
    {
        return Some("it has a dot segment");
    }
    None
}

/// Whether `client_id` names a metadata document: an `https://` URL, which a
/// registered client's id (`dcr_...`) never is.
pub fn is_metadata_document_url(client_id: &str) -> bool {
    client_id.starts_with("https://")
}

fn private_ipv4(parts: [u8; 4]) -> bool {
    let [a, b, _, _] = parts;
    a == 0
        || a == 10
        || a == 127
        || (a == 100 && (64..=127).contains(&b))
        || (a == 169 && b == 254)
        || (a == 172 && (16..=31).contains(&b))
        || (a == 192 && b == 168)
        || (a == 192 && b == 0)
        || (a == 198 && (b == 18 || b == 19))
        || a >= 224
}

fn ipv4_of(address: &str) -> Option<[u8; 4]> {
    let mut parts = [0u8; 4];
    let mut count = 0;
    for seg in address.split('.') {
        if count >= 4 || seg.is_empty() || seg.len() > 3 || !seg.bytes().all(|c| c.is_ascii_digit())
        {
            return None;
        }
        parts[count] = seg.parse::<u8>().ok()?;
        count += 1;
    }
    (count == 4).then_some(parts)
}

fn parse_hex_group(s: &str) -> Option<u16> {
    if s.is_empty() || s.len() > 4 || !s.bytes().all(|c| c.is_ascii_hexdigit()) {
        return None;
    }
    u16::from_str_radix(s, 16).ok()
}

fn ipv6_groups(address: &str) -> Option<[u16; 8]> {
    let no_zone = address.split('%').next().unwrap_or(address);
    let lower = no_zone.to_ascii_lowercase();
    let expanded = if let Some(last_colon) = lower.rfind(':') {
        let tail = &lower[last_colon + 1..];
        if tail.contains('.') {
            let v4 = ipv4_of(tail)?;
            let hi = (u16::from(v4[0]) << 8) | u16::from(v4[1]);
            let lo = (u16::from(v4[2]) << 8) | u16::from(v4[3]);
            format!("{}{hi:x}:{lo:x}", &lower[..=last_colon])
        } else {
            lower
        }
    } else {
        lower
    };

    let halves: Vec<&str> = expanded.split("::").collect();
    if halves.len() > 2 {
        return None;
    }
    fn split_half(h: &str) -> Vec<&str> {
        if h.is_empty() {
            Vec::new()
        } else {
            h.split(':').collect()
        }
    }
    let head = split_half(halves[0]);
    let rest = if halves.len() == 2 {
        split_half(halves[1])
    } else {
        Vec::new()
    };
    let total = head.len() + rest.len();
    let missing = if halves.len() == 1 {
        if total != 8 {
            return None;
        }
        0
    } else {
        if total >= 8 {
            return None;
        }
        8 - total
    };
    let mut out = [0u16; 8];
    let mut idx = 0;
    for g in head {
        out[idx] = parse_hex_group(g)?;
        idx += 1;
    }
    idx += missing;
    for g in rest {
        out[idx] = parse_hex_group(g)?;
        idx += 1;
    }
    Some(out)
}

/// Whether `address` (IPv4 or IPv6 without brackets) is one the metadata fetch
/// must not reach: private, loopback, link-local, unique-local, unspecified,
/// multicast, documentation, or an IPv4 address of those embedded in IPv6
/// (`::ffff:0:0/96`, `::/96`, `64:ff9b::/96`). Text with colons that is not a
/// valid IPv6 address is refused too.
pub fn is_private_address(address: &str) -> bool {
    if let Some(v4) = ipv4_of(address) {
        return private_ipv4(v4);
    }
    if !address.contains(':') {
        return false;
    }
    let Some(g) = ipv6_groups(address) else {
        return true;
    };
    let embedded = || [(g[6] >> 8) as u8, g[6] as u8, (g[7] >> 8) as u8, g[7] as u8];
    if g[..5].iter().all(|x| *x == 0) && g[5] == 0xffff {
        return private_ipv4(embedded());
    }
    if g[..6].iter().all(|x| *x == 0) {
        return if g[6] == 0 && g[7] <= 1 {
            true
        } else {
            private_ipv4(embedded())
        };
    }
    if g[0] == 0x64 && g[1] == 0xff9b && g[2..6].iter().all(|x| *x == 0) {
        return private_ipv4(embedded());
    }
    let first = g[0];
    (first & 0xfe00) == 0xfc00
        || (first & 0xffc0) == 0xfe80
        || (first & 0xff00) == 0xff00
        || (first == 0x2001 && g[1] == 0x0db8)
}

/// How long a response says it may be kept, in seconds: `Cache-Control`'s
/// `max-age`, `0` for `no-store` or `no-cache`, the default without either,
/// and never past [`METADATA_DOCUMENT_MAX_TTL_SECONDS`].
pub fn cache_seconds_of(cache_control: Option<&str>) -> u64 {
    let Some(header) = cache_control.filter(|s| !s.is_empty()) else {
        return METADATA_DOCUMENT_DEFAULT_TTL_SECONDS;
    };
    let directives: Vec<String> = header
        .split(',')
        .map(|d| d.trim().to_ascii_lowercase())
        .collect();
    if directives
        .iter()
        .any(|d| d == "no-store" || d == "no-cache")
    {
        return 0;
    }
    for d in &directives {
        if let Some(secs) = d.strip_prefix("max-age=") {
            if !secs.is_empty() && secs.bytes().all(|c| c.is_ascii_digit()) {
                if let Ok(n) = secs.parse::<u64>() {
                    return n.min(METADATA_DOCUMENT_MAX_TTL_SECONDS);
                }
            }
        }
    }
    METADATA_DOCUMENT_DEFAULT_TTL_SECONDS
}

/// Validates and extracts a metadata document's JSON for `client_id`.
pub fn read_client_metadata(
    client_id: &str,
    json: &Value,
    ttl_seconds: u64,
) -> Result<ClientMetadata, ClientMetadataError> {
    let doc = json
        .as_object()
        .ok_or_else(|| ClientMetadataError::new("the document is not a JSON object"))?;
    if doc.get("client_id").and_then(Value::as_str) != Some(client_id) {
        return Err(ClientMetadataError::new(
            "its client_id is not the URL it was fetched from",
        ));
    }
    let redirects = doc
        .get("redirect_uris")
        .and_then(Value::as_array)
        .filter(|arr| !arr.is_empty() && arr.len() <= MAX_REDIRECT_URIS)
        .ok_or_else(|| {
            ClientMetadataError::new(format!(
                "its redirect_uris must list 1 to {MAX_REDIRECT_URIS} URLs"
            ))
        })?;
    let mut redirect_uris = Vec::with_capacity(redirects.len());
    for item in redirects {
        let Some(uri) = item.as_str().filter(|u| is_allowed_redirect(u)) else {
            return Err(ClientMetadataError::new(format!(
                "its redirect {item} is not https, or http on a loopback host"
            )));
        };
        redirect_uris.push(uri.to_owned());
    }
    if let Some(method) = doc.get("token_endpoint_auth_method") {
        if method.as_str() != Some("none") {
            return Err(ClientMetadataError::new(
                "its token_endpoint_auth_method is not none: the server admits public clients alone",
            ));
        }
    }
    let default_name = origin_parts(client_id)
        .map(|u| String::from_utf8_lossy(&u.host).into_owned())
        .unwrap_or_default();
    let name = match doc.get("client_name") {
        None => default_name,
        Some(v) => {
            let trimmed = v
                .as_str()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .ok_or_else(|| ClientMetadataError::new("its client_name is not a string"))?;
            trimmed.chars().take(MAX_CLIENT_NAME).collect()
        }
    };
    let uri = match doc.get("client_uri") {
        None => None,
        Some(v) => {
            let s = v
                .as_str()
                .filter(|s| s.starts_with("https://"))
                .ok_or_else(|| ClientMetadataError::new("its client_uri is not an https URL"))?;
            Some(s.to_owned())
        }
    };
    Ok(ClientMetadata {
        client_id: client_id.to_owned(),
        name,
        uri,
        redirect_uris,
        ttl_seconds,
    })
}

/// Checks a host literal and its resolved IP addresses against the SSRF rules.
pub fn check_host_addresses(host: &str, resolved: &[String]) -> Result<(), ClientMetadataError> {
    let hostname = hostname_of(host).to_ascii_lowercase();
    if hostname == "localhost" || hostname.ends_with(".localhost") {
        return Err(ClientMetadataError::new(format!(
            "{host} is the server's own machine"
        )));
    }
    if is_private_address(&hostname) {
        return Err(ClientMetadataError::new(format!(
            "{host} is a private address"
        )));
    }
    if ipv4_of(&hostname).is_some() || hostname.contains(':') {
        return Ok(());
    }
    if resolved.is_empty() {
        return Err(ClientMetadataError::new(format!("{host} does not resolve")));
    }
    for addr in resolved {
        if is_private_address(addr) {
            return Err(ClientMetadataError::new(format!(
                "{host} resolves to a private address"
            )));
        }
    }
    Ok(())
}

#[cfg(feature = "http-client")]
mod http_fetch {
    use std::net::ToSocketAddrs;
    use std::time::Duration;

    use async_trait::async_trait;
    use http::header::{ACCEPT, CACHE_CONTROL, LOCATION};
    use serde_json::Value;

    use super::{
        cache_seconds_of, check_host_addresses, ipv4_of, is_private_address,
        metadata_document_url_problem, read_client_metadata, ClientMetadata, ClientMetadataError,
        ClientMetadataFetcher, MAX_REDIRECTS, METADATA_DOCUMENT_MAX_BYTES,
        METADATA_DOCUMENT_TIMEOUT_MS,
    };
    use crate::identity::cross_origin::{hostname_of, origin_parts};

    const METADATA: crate::http_client::Policy = crate::http_client::Policy {
        timeout: Some(Duration::from_millis(METADATA_DOCUMENT_TIMEOUT_MS)),
        max_body: METADATA_DOCUMENT_MAX_BYTES,
    };

    /// SSRF-guarded HTTP fetcher for Client ID Metadata Documents (`http-client`
    /// feature).
    #[derive(Clone, Debug)]
    pub struct HttpClientMetadataFetcher {
        client: Result<reqwest::Client, String>,
    }

    impl HttpClientMetadataFetcher {
        pub fn new() -> Self {
            Self {
                client: crate::http_client::builder(METADATA)
                    .build()
                    .map_err(|err| format!("building the metadata HTTP client: {err}")),
            }
        }

        pub fn from_client(client: reqwest::Client) -> Self {
            Self { client: Ok(client) }
        }
    }

    impl Default for HttpClientMetadataFetcher {
        fn default() -> Self {
            Self::new()
        }
    }

    async fn check_host_dns(host: &str) -> Result<(), ClientMetadataError> {
        let hostname = hostname_of(host).to_ascii_lowercase();
        if hostname == "localhost" || hostname.ends_with(".localhost") {
            return Err(ClientMetadataError::new(format!(
                "{host} is the server's own machine"
            )));
        }
        if is_private_address(&hostname) {
            return Err(ClientMetadataError::new(format!(
                "{host} is a private address"
            )));
        }
        if ipv4_of(&hostname).is_some() || hostname.contains(':') {
            return Ok(());
        }
        let lookup = format!("{hostname}:443");
        let addrs: Vec<String> = tokio::task::spawn_blocking(move || {
            lookup
                .to_socket_addrs()
                .map(|iter| iter.map(|sa| sa.ip().to_string()).collect::<Vec<_>>())
        })
        .await
        .map_err(|err| ClientMetadataError::new(format!("{host} lookup failed: {err}")))?
        .map_err(|_| ClientMetadataError::new(format!("{host} does not resolve")))?;
        check_host_addresses(host, &addrs)
    }

    fn resolve_redirect(
        current: &str,
        location: &str,
        origin_host: &str,
    ) -> Result<String, ClientMetadataError> {
        let next = if location.starts_with("https://") || location.starts_with("http://") {
            location.to_owned()
        } else if location.starts_with("//") {
            format!("https:{location}")
        } else if location.starts_with('/') {
            format!("https://{origin_host}{location}")
        } else {
            let base = current
                .split_once('?')
                .map_or(current, |(before, _)| before);
            let dir = base.rfind('/').map_or(base, |idx| &base[..=idx]);
            format!("{dir}{location}")
        };
        let parts = origin_parts(&next).ok_or_else(|| {
            ClientMetadataError::new(format!("{current} redirects to an invalid URL"))
        })?;
        let next_host = String::from_utf8_lossy(&parts.host);
        if parts.scheme != "https" || next_host != origin_host {
            return Err(ClientMetadataError::new(format!(
                "{current} redirects to another host"
            )));
        }
        Ok(next)
    }

    async fn read_capped_body(
        response: reqwest::Response,
        url: &str,
    ) -> Result<Vec<u8>, ClientMetadataError> {
        METADATA.read(response).await.map_err(|err| match err {
            crate::http_client::ReadError::TooLarge => ClientMetadataError::new(format!(
                "the document is larger than {METADATA_DOCUMENT_MAX_BYTES} bytes"
            )),
            crate::http_client::ReadError::Read(err) => {
                ClientMetadataError::new(format!("fetching {url} failed: {err}"))
            }
        })
    }

    #[tokio::test]
    async fn metadata_keeps_its_smaller_response_limit() {
        let response = |size| reqwest::Response::from(http::Response::new(vec![0u8; size]));
        let url = "https://example.test/client.json";
        assert!(read_capped_body(response(METADATA_DOCUMENT_MAX_BYTES), url)
            .await
            .is_ok());
        let err = read_capped_body(response(METADATA_DOCUMENT_MAX_BYTES + 1), url)
            .await
            .unwrap_err();
        assert!(err.to_string().contains("larger than 16384 bytes"));
    }

    #[async_trait]
    impl ClientMetadataFetcher for HttpClientMetadataFetcher {
        async fn fetch(&self, client_id: &str) -> Result<ClientMetadata, ClientMetadataError> {
            if let Some(problem) = metadata_document_url_problem(client_id) {
                return Err(ClientMetadataError::new(format!(
                    "{client_id:?} is no metadata document's URL: {problem}"
                )));
            }
            let client = self
                .client
                .as_ref()
                .map_err(|err| ClientMetadataError::new(err.clone()))?;
            let origin_host = origin_parts(client_id)
                .map(|p| String::from_utf8_lossy(&p.host).into_owned())
                .unwrap_or_default();
            let mut url = client_id.to_owned();
            for hops in 0..=MAX_REDIRECTS {
                let host = origin_parts(&url)
                    .map(|p| String::from_utf8_lossy(&p.host).into_owned())
                    .unwrap_or_default();
                check_host_dns(&host).await?;
                let response = client
                    .get(&url)
                    .header(ACCEPT, "application/json")
                    .send()
                    .await
                    .map_err(|err| {
                        ClientMetadataError::new(format!("fetching {url} failed: {err}"))
                    })?;
                let status = response.status();
                if status.is_redirection() {
                    let location = response
                        .headers()
                        .get(LOCATION)
                        .and_then(|v| v.to_str().ok());
                    let Some(loc) = location.filter(|_| hops < MAX_REDIRECTS) else {
                        return Err(ClientMetadataError::new(format!(
                            "{url} redirects too often, or nowhere"
                        )));
                    };
                    url = resolve_redirect(&url, loc, &origin_host)?;
                    continue;
                }
                if status.as_u16() != 200 {
                    return Err(ClientMetadataError::new(format!(
                        "{url} answered {}",
                        status.as_u16()
                    )));
                }
                let cache_control = response
                    .headers()
                    .get(CACHE_CONTROL)
                    .and_then(|v| v.to_str().ok())
                    .map(str::to_owned);
                let body = read_capped_body(response, &url).await?;
                let json: Value = serde_json::from_slice(&body)
                    .map_err(|_| ClientMetadataError::new("the document is not JSON"))?;
                return read_client_metadata(
                    client_id,
                    &json,
                    cache_seconds_of(cache_control.as_deref()),
                );
            }
            Err(ClientMetadataError::new(format!(
                "{url} redirects too often, or nowhere"
            )))
        }
    }
}

#[cfg(feature = "http-client")]
pub use http_fetch::HttpClientMetadataFetcher;

/// Fallback metadata fetcher used when the `http-client` feature is disabled.
#[derive(Clone, Copy, Debug, Default)]
pub struct UnavailableClientMetadataFetcher;

#[async_trait]
impl ClientMetadataFetcher for UnavailableClientMetadataFetcher {
    async fn fetch(&self, _client_id: &str) -> Result<ClientMetadata, ClientMetadataError> {
        Err(ClientMetadataError::new(
            "client metadata fetching requires the http-client feature",
        ))
    }
}

/// The default metadata document fetcher: [`HttpClientMetadataFetcher`] when
/// the `http-client` feature is enabled, otherwise a fetcher that refuses
/// fetches cleanly unless the caller supplies a custom [`ClientMetadataFetcher`].
pub fn default_metadata_fetcher() -> Arc<dyn ClientMetadataFetcher> {
    #[cfg(feature = "http-client")]
    {
        Arc::new(HttpClientMetadataFetcher::new())
    }
    #[cfg(not(feature = "http-client"))]
    {
        Arc::new(UnavailableClientMetadataFetcher)
    }
}
