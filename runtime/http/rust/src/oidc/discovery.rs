//! The issuer's discovery document (OpenID Connect Discovery 1.0): fetched
//! when it is first asked for, kept for an hour, and read strictly.

use http::Uri;
use serde_json::Value;
use std::future::{poll_fn, Future};
use std::sync::{Mutex, MutexGuard};
use std::task::{Poll, Waker};

/// A document older than this is fetched again, at most once a minute while
/// the fetch fails.
const MAX_AGE_SECS: u64 = 60 * 60;
const MIN_INTERVAL_SECS: u64 = 60;
/// A document older than this is used no longer, whatever the fetch answers.
const STALE_LIMIT_SECS: u64 = 24 * 60 * 60;

/// The issuer's endpoints: the discovery document's, or the fixed paths
/// under the issuer URL.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OidcEndpoints {
    pub authorization_endpoint: String,
    pub token_endpoint: String,
    /// `None` when the discovery document names none; logout then revokes
    /// nothing.
    pub revocation_endpoint: Option<String>,
    pub jwks_uri: String,
}

/// The scheme and host of an absolute http(s) URL with no user information
/// and no fragment.
fn http_url(value: &str) -> Option<Uri> {
    if value.contains('#') {
        return None;
    }
    let uri: Uri = value.parse().ok()?;
    let web = matches!(uri.scheme_str(), Some("https" | "http"));
    let host = uri.host().is_some_and(|host| !host.is_empty());
    let user = uri.authority().is_some_and(|a| a.as_str().contains('@'));
    (web && host && !user).then_some(uri)
}

/// The origin of an https or http URL as a browser writes it: in lowercase,
/// without the port the scheme has anyway. `None` for any other URL.
pub(super) fn web_origin(uri: &Uri) -> Option<String> {
    let scheme = uri.scheme_str()?;
    let default_port = match scheme {
        "https" => 443,
        "http" => 80,
        _ => return None,
    };
    let host = uri.host().filter(|host| !host.is_empty())?;
    let port = uri
        .port_u16()
        .filter(|port| *port != default_port)
        .map_or_else(String::new, |port| format!(":{port}"));
    Some(format!("{scheme}://{}{port}", host.to_ascii_lowercase()))
}

/// Whether the URL is http to this machine, the one plain http an issuer or a
/// redirect URI may use where https is asked for.
fn is_loopback_http(uri: &Uri) -> bool {
    uri.scheme_str() == Some("http")
        && matches!(uri.host(), Some("localhost" | "127.0.0.1" | "[::1]"))
}

/// The URL `value` is, when it is https, or http on a loopback host. `name`
/// is what the error calls it.
pub(super) fn secure_url(value: &str, name: &str) -> Result<Uri, String> {
    http_url(value)
        .filter(|uri| uri.scheme_str() == Some("https") || is_loopback_http(uri))
        .ok_or_else(|| {
            format!("oidc: {name} must be an https URL, or http on localhost, 127.0.0.1 or [::1]")
        })
}

/// Reads a document fetched for `issuer`: an error for one that is not that
/// issuer's, or that names an endpoint it may not.
fn parse(issuer: &str, http_allowed: bool, body: &[u8]) -> Result<OidcEndpoints, String> {
    let doc: Value = serde_json::from_slice(body).map_err(|e| format!("parse discovery: {e}"))?;
    if doc.get("issuer").and_then(Value::as_str) != Some(issuer) {
        return Err("the discovery document is of another issuer".to_string());
    }
    let endpoint = |name: &str| {
        doc.get(name)
            .and_then(Value::as_str)
            .filter(|value| {
                http_url(value).is_some_and(|uri| http_allowed || uri.scheme_str() == Some("https"))
            })
            .map(ToString::to_string)
            .ok_or_else(|| format!("the discovery document's {name} is not an https URL"))
    };
    Ok(OidcEndpoints {
        authorization_endpoint: endpoint("authorization_endpoint")?,
        token_endpoint: endpoint("token_endpoint")?,
        revocation_endpoint: match doc.get("revocation_endpoint") {
            Some(_) => Some(endpoint("revocation_endpoint")?),
            None => None,
        },
        jwks_uri: endpoint("jwks_uri")?,
    })
}

#[derive(Default)]
struct State {
    cached: Option<(OidcEndpoints, u64)>,
    attempted_at: Option<u64>,
    /// The fetches finished, by which a caller that waited for one knows it
    /// has its answer.
    finished: u64,
    fetching: bool,
    waiting: Vec<Waker>,
}

impl State {
    fn usable(&self, now: u64) -> Option<OidcEndpoints> {
        let (endpoints, fetched_at) = self.cached.as_ref()?;
        (now.saturating_sub(*fetched_at) < STALE_LIMIT_SECS).then(|| endpoints.clone())
    }

    fn needs_fetch(&self, now: u64) -> bool {
        let since = |at: u64| now.saturating_sub(at);
        match &self.cached {
            Some((_, at)) if since(*at) < MAX_AGE_SECS => false,
            Some((_, at)) if since(*at) < STALE_LIMIT_SECS => self
                .attempted_at
                .is_none_or(|attempted| since(attempted) >= MIN_INTERVAL_SECS),
            _ => true,
        }
    }
}

/// An issuer's document. Callers at once share one fetch. While a fetch
/// fails, the document already read serves for a day.
pub(super) struct Discovery {
    issuer: String,
    http_allowed: bool,
    state: Mutex<State>,
}

/// The one fetch in progress; dropped, cancelled or not, it lets the next
/// caller go on.
struct Turn<'a>(&'a Discovery);

impl Drop for Turn<'_> {
    fn drop(&mut self) {
        let waiting = {
            let mut state = self.0.state();
            state.fetching = false;
            std::mem::take(&mut state.waiting)
        };
        for waker in waiting {
            waker.wake();
        }
    }
}

impl Discovery {
    pub(super) fn new(issuer: String) -> Result<Self, String> {
        let uri = secure_url(&issuer, "the issuer_url of a discovery document")?;
        Ok(Self {
            issuer,
            http_allowed: is_loopback_http(&uri),
            state: Mutex::default(),
        })
    }

    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    async fn turn(&self) -> Turn<'_> {
        poll_fn(|cx| {
            let mut state = self.state();
            if state.fetching {
                state.waiting.push(cx.waker().clone());
                return Poll::Pending;
            }
            state.fetching = true;
            Poll::Ready(())
        })
        .await;
        Turn(self)
    }

    /// The endpoints, `None` when the document cannot be read and there is
    /// none, or only one too old, from before.
    pub(super) async fn endpoints<F, Fut>(&self, now: u64, fetch: F) -> Option<OidcEndpoints>
    where
        F: FnOnce(String) -> Fut,
        Fut: Future<Output = Result<Vec<u8>, String>>,
    {
        let finished = {
            let state = self.state();
            if !state.needs_fetch(now) {
                return state.usable(now);
            }
            state.finished
        };
        let _turn = self.turn().await;
        {
            let mut state = self.state();
            if state.finished != finished {
                return state.usable(now);
            }
            state.attempted_at = Some(now);
        }
        let fetched = fetch(format!("{}/.well-known/openid-configuration", self.issuer))
            .await
            .and_then(|body| parse(&self.issuer, self.http_allowed, &body));
        let mut state = self.state();
        state.finished += 1;
        if let Ok(endpoints) = fetched {
            state.cached = Some((endpoints, now));
        }
        state.usable(now)
    }
}
