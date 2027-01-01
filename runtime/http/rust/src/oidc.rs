//! Standard OIDC / OAuth 2.1 JWT verifier (ES256 and RS256), AES-256-GCM
//! encrypted HTTP-only session cookie cipher, `Authenticator` implementation,
//! and optional Axum BFF auth routes (`/login`, `/callback`, `/refresh`,
//! `/logout`, `/me`). With the `identity` feature, [`OidcSignIn`] signs the
//! token's subjects in as users of the project's own (#1323). For a project
//! that keeps the built-in sessions, [`OidcSignInFlow`] signs a person in at
//! an issuer and starts one.
//!
//! Reuses `crate::jws` (`Jws`, `JwsAlgorithm`, `PublicKey`), `crate::jwt`
//! (`KeyFetcher`, with `HttpFetcher` + cluster CA support under `http-client`),
//! and `aws-lc-rs` (`AES_256_GCM`, `SHA256`, `SystemRandom`) with zero new Cargo
//! dependencies.

use crate::auth::{
    bearer_token, Authenticator, Credential, CredentialKind, Principal, PrincipalKind,
};
#[cfg(feature = "identity")]
use crate::identity::{
    DirectorySettings, ExternalCaller, ExternalSignIn, ExternalSubject, ExternalUsers, Transport,
};
use crate::jws::{self, Jws, JwsAlgorithm, PublicKey};
use crate::jwt::KeyFetcher;
use crate::ApiError;
use async_trait::async_trait;
use aws_lc_rs::aead::{self, LessSafeKey, Nonce, UnboundKey, AES_256_GCM};
use aws_lc_rs::digest;
use aws_lc_rs::rand::{SecureRandom, SystemRandom};
use base64::engine::general_purpose::STANDARD as BASE64_STD;
use base64::Engine;
#[cfg(feature = "identity")]
use http::header::AUTHORIZATION;
use http::header::COOKIE;
use http::request::Parts;
use http::{HeaderMap, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use std::collections::{BTreeSet, HashMap};
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

mod discovery;
#[cfg(all(test, feature = "server"))]
mod return_tests;
mod sign_in;

pub use discovery::OidcEndpoints;
use discovery::{web_origin, Discovery};
#[cfg(feature = "server")]
pub use sign_in::oidc_sign_in_router;
#[cfg(feature = "identity")]
pub use sign_in::IdentitySessions;
pub use sign_in::{
    google_oidc, GoogleOidc, OidcCallback, OidcSessions, OidcSignInConfig, OidcSignInFlow,
    OidcUserResolver, GOOGLE_ISSUER_URL,
};

const DEFAULT_LEEWAY_SECS: i64 = 60;
const JWKS_MAX_AGE_SECS: u64 = 60 * 60;
const JWKS_MIN_INTERVAL_SECS: u64 = 60;
const TX_COOKIE_TTL_SECS: i64 = 600;
const SESSION_COOKIE_MAX_AGE_SECS: i64 = 30 * 24 * 60 * 60;
const COOKIE_VERSION: &str = "v1";

pub const DEFAULT_SESSION_COOKIE_NAME: &str = "oidc_session";
pub const DEFAULT_AUTH_ROUTE_PREFIX: &str = "/auth";

/// The algorithm accepted when [`OidcConfig::algorithms`] is not set.
pub const DEFAULT_ALGORITHM: &str = "ES256";

/// Configuration for verifying OIDC JWTs and running BFF
/// Authorization Code + PKCE (`S256`) routes.
#[derive(Clone, Debug)]
pub struct OidcConfig {
    /// Expected `iss` claim and base URL (e.g. `https://auth.example.com/oauth`).
    pub issuer_url: String,
    /// OAuth 2.1 `client_id` (also verified against the `aud` claim).
    pub client_id: String,
    /// Optional confidential client secret used on `/token` and `/revoke`.
    pub client_secret: Option<String>,
    /// Registered callback URL for BFF `/login` and `/callback`.
    pub redirect_uri: Option<String>,
    /// Explicit JWKS URL override. Defaults to the discovery document's with
    /// `discovery`, else to `<issuer_url>/jwks`.
    pub jwks_url: Option<String>,
    /// The algorithms accepted on access and ID tokens, `ES256` and `RS256`.
    /// Defaults to `["ES256"]`. A token verifies only with a key of its
    /// algorithm's type.
    pub algorithms: Vec<String>,
    /// Reads the issuer's endpoints from
    /// `<issuer_url>/.well-known/openid-configuration` in place of the fixed
    /// paths under `issuer_url`. Defaults to false.
    pub discovery: bool,
    /// Other values of `iss` the issuer documents for its own tokens, taken
    /// as `issuer_url`. [`google_oidc`] sets it; no other issuer is known to
    /// need it.
    pub issuer_aliases: Vec<String>,
    /// Optional PEM CA file path trusted when fetching JWKS or calling token endpoints (Premises clusters).
    pub jwks_ca_file: Option<String>,
    /// OAuth scopes requested during login. Defaults to `["openid", "profile", "email"]`.
    pub scopes: Vec<String>,
    /// Allowed clock skew in seconds for `exp`, `nbf`, and `iat`. Defaults to 60.
    pub leeway_secs: i64,
    /// Optional allowlist of Workspace slugs or IDs accepted in `workspace_slug` / `workspace_id`.
    pub allowed_workspaces: Vec<String>,
    /// Whether verified `roles` claims are merged into `Principal.permissions`. Defaults to true.
    pub include_roles_in_permissions: bool,
    /// Optional prefix applied to role names merged into `Principal.permissions` (e.g. `"role:"`).
    pub role_permission_prefix: String,
    /// Secret used to derive the AES-256-GCM key for encrypted HTTP-only BFF cookies.
    pub session_secret: Option<String>,
    /// Name of the encrypted session cookie. Defaults to `"oidc_session"`.
    pub session_cookie_name: String,
    /// Explicit Secure flag override for session cookies. When `None`, defaults to `true`
    /// unless `redirect_uri` is `http://localhost` or `http://127.0.0.1`.
    pub cookie_secure: Option<bool>,
    /// Default path redirected to after `/callback` when no `return_to` query
    /// param was given. Like `return_to`, a path is one on the origin of
    /// `redirect_uri`.
    pub default_return_to: String,
}

impl Default for OidcConfig {
    fn default() -> Self {
        Self {
            issuer_url: String::new(),
            client_id: String::new(),
            client_secret: None,
            redirect_uri: None,
            jwks_url: None,
            algorithms: vec![DEFAULT_ALGORITHM.to_string()],
            discovery: false,
            issuer_aliases: Vec::new(),
            jwks_ca_file: None,
            scopes: vec![
                "openid".to_string(),
                "profile".to_string(),
                "email".to_string(),
            ],
            leeway_secs: DEFAULT_LEEWAY_SECS,
            allowed_workspaces: Vec::new(),
            include_roles_in_permissions: true,
            role_permission_prefix: String::new(),
            session_secret: None,
            session_cookie_name: DEFAULT_SESSION_COOKIE_NAME.to_string(),
            cookie_secure: None,
            default_return_to: "/".to_string(),
        }
    }
}

impl OidcConfig {
    /// Applies runtime overrides from standard `OIDC_*` environment variables
    /// (`OIDC_ISSUER_URL`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`,
    /// `OIDC_REDIRECT_URI`, `OIDC_JWKS_URL`, `OIDC_JWKS_CA_FILE`,
    /// `OIDC_SESSION_SECRET`, `OIDC_SCOPES`, `OIDC_ALLOWED_WORKSPACES`,
    /// `OIDC_ALGORITHMS`, and `OIDC_DISCOVERY`, which `true` turns on and any
    /// other value off).
    #[must_use]
    pub fn with_env_overrides(mut self) -> Self {
        if let Ok(v) = std::env::var("OIDC_ISSUER_URL") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.issuer_url = trimmed.to_string();
            }
        }
        if let Ok(v) = std::env::var("OIDC_CLIENT_ID") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.client_id = trimmed.to_string();
            }
        }
        if let Ok(v) = std::env::var("OIDC_CLIENT_SECRET") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.client_secret = Some(trimmed.to_string());
            }
        }
        if let Ok(v) = std::env::var("OIDC_REDIRECT_URI") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.redirect_uri = Some(trimmed.to_string());
            }
        }
        if let Ok(v) = std::env::var("OIDC_JWKS_URL") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.jwks_url = Some(trimmed.to_string());
            }
        }
        if let Ok(v) = std::env::var("OIDC_JWKS_CA_FILE") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.jwks_ca_file = Some(trimmed.to_string());
            }
        }
        if let Ok(v) = std::env::var("OIDC_SESSION_SECRET") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.session_secret = Some(trimmed.to_string());
            }
        }
        if let Ok(v) = std::env::var("OIDC_SCOPES") {
            let parsed: Vec<String> = v
                .split(|c: char| c.is_whitespace() || c == ',')
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .collect();
            if !parsed.is_empty() {
                self.scopes = parsed;
            }
        }
        if let Ok(v) = std::env::var("OIDC_ALLOWED_WORKSPACES") {
            let parsed: Vec<String> = v
                .split(',')
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .collect();
            if !parsed.is_empty() {
                self.allowed_workspaces = parsed;
            }
        }
        if let Ok(v) = std::env::var("OIDC_ALGORITHMS") {
            let parsed: Vec<String> = v
                .split(|c: char| c.is_whitespace() || c == ',')
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .collect();
            if !parsed.is_empty() {
                self.algorithms = parsed;
            }
        }
        if let Ok(v) = std::env::var("OIDC_DISCOVERY") {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                self.discovery = trimmed == "true";
            }
        }
        self
    }

    /// Effective normalized issuer URL without trailing slashes.
    pub fn effective_issuer_url(&self) -> String {
        self.issuer_url.trim().trim_end_matches('/').to_string()
    }

    /// Effective JWKS URL without a discovery document (`jwks_url` or
    /// `<issuer_url>/jwks`).
    pub fn effective_jwks_url(&self) -> String {
        self.explicit_jwks_url()
            .unwrap_or_else(|| format!("{}/jwks", self.effective_issuer_url()))
    }

    fn explicit_jwks_url(&self) -> Option<String> {
        self.jwks_url
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string)
    }

    /// The accepted algorithms, or why one of them is not supported.
    fn accepted_algorithms(&self) -> Result<Vec<JwsAlgorithm>, String> {
        if self.algorithms.is_empty() {
            return Err("oidc: algorithms must name at least one algorithm".to_string());
        }
        self.algorithms
            .iter()
            .map(|name| match name.as_str() {
                "ES256" => Ok(JwsAlgorithm::Es256),
                "RS256" => Ok(JwsAlgorithm::Rs256),
                other => Err(format!(
                    "oidc: algorithm {other:?} is not supported (ES256, RS256)"
                )),
            })
            .collect()
    }

    pub fn effective_cookie_secure(&self) -> bool {
        if let Some(flag) = self.cookie_secure {
            return flag;
        }
        !matches!(
            self.redirect_uri.as_deref(),
            Some(uri) if uri.starts_with("http://localhost") || uri.starts_with("http://127.0.0.1")
        )
    }
}

/// Verified claims decoded from an OIDC JWT.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OidcClaims {
    pub sub: String,
    pub iss: String,
    pub aud: Vec<String>,
    pub exp: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub iat: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub jti: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub grant: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub client_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace_slug: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub email: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub nonce: Option<String>,
    pub roles: Vec<String>,
    pub permissions: Vec<String>,
    pub scopes: Vec<String>,
    #[serde(skip)]
    pub raw: Map<String, Value>,
}

/// Encrypted session payload stored inside the HTTP-only BFF session cookie.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OidcSession {
    pub access_token: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub refresh_token: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub id_token: Option<String>,
    pub expires_at: i64,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct LoginTransaction {
    state: String,
    verifier: String,
    nonce: String,
    return_to: String,
    expires_at: i64,
    /// The issuer an [`OidcSignInFlow`] login was sent to.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    issuer: Option<String>,
}

/// AES-256-GCM authenticated cookie cipher using a 256-bit key derived via
/// SHA-256 from `secret`. Uses the wire format `v1.<iv>.<ciphertext+tag>`,
/// identical to the TypeScript runtime's `OidcSessionCipher`.
pub struct OidcSessionCipher {
    key: LessSafeKey,
    rng: SystemRandom,
}

impl OidcSessionCipher {
    pub fn new(secret: &str) -> Result<Self, String> {
        if secret.len() < 16 {
            return Err("oidc: session_secret must be at least 16 characters".to_string());
        }
        let hash = digest::digest(&digest::SHA256, secret.as_bytes());
        let unbound = UnboundKey::new(&AES_256_GCM, hash.as_ref())
            .map_err(|_| "oidc: failed to initialize AES-256-GCM key".to_string())?;
        Ok(Self {
            key: LessSafeKey::new(unbound),
            rng: SystemRandom::new(),
        })
    }

    pub fn seal<T: Serialize>(&self, payload: &T) -> Result<String, String> {
        let mut iv = [0u8; 12];
        self.rng
            .fill(&mut iv)
            .map_err(|_| "oidc: failed to generate random nonce".to_string())?;
        let mut buf =
            serde_json::to_vec(payload).map_err(|e| format!("oidc: serialize cookie: {e}"))?;
        let nonce = Nonce::assume_unique_for_key(iv);
        self.key
            .seal_in_place_append_tag(nonce, aead::Aad::empty(), &mut buf)
            .map_err(|_| "oidc: encrypt cookie failed".to_string())?;
        Ok(format!(
            "{COOKIE_VERSION}.{}.{}",
            jws::encode(&iv),
            jws::encode(&buf)
        ))
    }

    pub fn open<T: for<'de> Deserialize<'de>>(&self, sealed: &str) -> Option<T> {
        let mut parts = sealed.split('.');
        let ver = parts.next()?;
        let iv_seg = parts.next()?;
        let ct_seg = parts.next()?;
        if ver != COOKIE_VERSION || parts.next().is_some() {
            return None;
        }
        let iv_bytes = jws::decode(iv_seg)?;
        let iv: [u8; 12] = iv_bytes.try_into().ok()?;
        let mut buf = jws::decode(ct_seg)?;
        if buf.len() < AES_256_GCM.tag_len() {
            return None;
        }
        let nonce = Nonce::assume_unique_for_key(iv);
        let plaintext = self
            .key
            .open_in_place(nonce, aead::Aad::empty(), &mut buf)
            .ok()?;
        serde_json::from_slice(plaintext).ok()
    }
}

/// Generates `byte_len` cryptographically secure random bytes as unpadded base64url.
pub fn random_base64url(byte_len: usize) -> Result<String, String> {
    let rng = SystemRandom::new();
    let mut buf = vec![0u8; byte_len];
    rng.fill(&mut buf)
        .map_err(|_| "oidc: failed to generate random bytes".to_string())?;
    Ok(jws::encode(&buf))
}

/// Computes an RFC 7636 PKCE `S256` code challenge for `verifier`.
pub fn pkce_challenge_s256(verifier: &str) -> String {
    let hash = digest::digest(&digest::SHA256, verifier.as_bytes());
    jws::encode(hash.as_ref())
}

/// A post-login redirect path on the origin of `redirect_uri`: one leading
/// slash, and no backslash or control character.
pub fn sanitize_return_to(raw: Option<&str>, fallback: &str) -> String {
    match raw {
        Some(v)
            if v.starts_with('/')
                && !v.starts_with("//")
                && !v.contains(|c: char| c == '\\' || c.is_ascii_control()) =>
        {
            v.to_string()
        }
        _ => fallback.to_string(),
    }
}

/// The `Location` that takes a browser at the callback to `target`. A path
/// becomes a full URL on `origin`, `redirect_uri`'s: the proxy in front of an
/// API on a site's origin takes a bare path for a route of the API's, and
/// puts the API's own path (`/api/<service>`) before it.
fn location_on(origin: &str, target: &str) -> String {
    if sanitize_return_to(Some(target), "").is_empty() {
        header_url(target)
    } else {
        header_url(&format!("{origin}{target}"))
    }
}

/// The URL with the characters that a header cannot hold percent-encoded.
fn header_url(url: &str) -> String {
    url.bytes().fold(String::new(), |mut out, byte| {
        if byte.is_ascii_graphic() {
            out.push(char::from(byte));
        } else {
            out.push_str(&format!("%{byte:02X}"));
        }
        out
    })
}

#[cfg(not(feature = "http-client"))]
struct MissingKeyFetcher;

#[cfg(not(feature = "http-client"))]
#[async_trait]
impl KeyFetcher for MissingKeyFetcher {
    async fn fetch(&self, url: &str, _bearer: Option<&str>) -> Result<Vec<u8>, String> {
        Err(format!(
            "GET {url}: no KeyFetcher configured (enable the http-client feature or pass with_key_fetcher)"
        ))
    }
}

fn default_key_fetcher() -> Arc<dyn KeyFetcher> {
    #[cfg(feature = "http-client")]
    {
        Arc::new(crate::HttpFetcher::new())
    }
    #[cfg(not(feature = "http-client"))]
    {
        Arc::new(MissingKeyFetcher)
    }
}

/// A key set's usable keys, by the one algorithm each verifies and its
/// `kid`, so a token's `alg` reaches no key of another type.
type KeySet = HashMap<(JwsAlgorithm, String), Arc<PublicKey>>;

#[derive(Default)]
struct JwksCache {
    keys: Option<KeySet>,
    fetched_at: u64,
    attempted_at: Option<u64>,
}

type Clock = Arc<dyn Fn() -> SystemTime + Send + Sync>;

fn unix_secs(clock: &Clock) -> i64 {
    clock()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| i64::try_from(d.as_secs()).unwrap_or(i64::MAX))
}

/// Reads a key set. A key of an algorithm that is not accepted, one whose
/// own `alg` or `use` says otherwise, and one [`PublicKey::from_jwk`] refuses
/// are left out.
fn parse_jwks(body: &[u8], algorithms: &[JwsAlgorithm]) -> Result<KeySet, String> {
    let doc: Value = serde_json::from_slice(body).map_err(|e| format!("parse JWKS JSON: {e}"))?;
    let keys = doc
        .get("keys")
        .and_then(Value::as_array)
        .ok_or_else(|| "JWKS missing keys array".to_string())?;
    let mut map = HashMap::new();
    for entry in keys {
        let Some(obj) = entry.as_object() else {
            continue;
        };
        let Some(kid) = obj
            .get("kid")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
        else {
            continue;
        };
        if obj.get("use").is_some_and(|value| value != "sig") {
            continue;
        }
        let Ok(key) = PublicKey::from_jwk(obj) else {
            continue;
        };
        let (algorithm, name) = match &key {
            PublicKey::P256(_) => (JwsAlgorithm::Es256, "ES256"),
            PublicKey::Rsa { .. } => (JwsAlgorithm::Rs256, "RS256"),
            PublicKey::Ed25519(_) => continue,
        };
        if algorithms.contains(&algorithm) && obj.get("alg").is_none_or(|value| value == name) {
            map.insert((algorithm, kid.to_string()), Arc::new(key));
        }
    }
    Ok(map)
}

/// Verifies access tokens (`typ: at+jwt`) and ID tokens (`typ: JWT`), signed
/// with one of the configured algorithms, locally against cached JWKS.
pub struct OidcVerifier {
    issuer_url: String,
    issuer_aliases: Vec<String>,
    /// The JWKS URL configured, or the fixed one; `None` when the discovery
    /// document gives it.
    jwks_url: Option<String>,
    algorithms: Vec<JwsAlgorithm>,
    discovery: Option<Discovery>,
    jwks_ca_file: Option<String>,
    client_id: String,
    leeway_secs: i64,
    allowed_workspaces: Vec<String>,
    include_roles_in_permissions: bool,
    role_permission_prefix: String,
    fetcher: Arc<dyn KeyFetcher>,
    clock: Clock,
    cache: Mutex<JwksCache>,
}

impl OidcVerifier {
    pub fn new(config: OidcConfig) -> Result<Self, String> {
        let issuer = config.effective_issuer_url();
        if issuer.is_empty() {
            return Err("oidc: issuer_url is required".to_string());
        }
        let client_id = config.client_id.trim().to_string();
        if client_id.is_empty() {
            return Err("oidc: client_id is required".to_string());
        }
        let algorithms = config.accepted_algorithms()?;
        let (jwks_url, discovery) = if config.discovery {
            (
                config.explicit_jwks_url(),
                Some(Discovery::new(issuer.clone())?),
            )
        } else {
            (Some(config.effective_jwks_url()), None)
        };
        Ok(Self {
            issuer_url: issuer,
            issuer_aliases: config.issuer_aliases,
            jwks_url,
            algorithms,
            discovery,
            jwks_ca_file: config.jwks_ca_file,
            client_id,
            leeway_secs: config.leeway_secs,
            allowed_workspaces: config.allowed_workspaces,
            include_roles_in_permissions: config.include_roles_in_permissions,
            role_permission_prefix: config.role_permission_prefix,
            fetcher: default_key_fetcher(),
            clock: Arc::new(SystemTime::now),
            cache: Mutex::new(JwksCache::default()),
        })
    }

    #[must_use]
    pub fn with_key_fetcher(mut self, fetcher: Arc<dyn KeyFetcher>) -> Self {
        self.fetcher = fetcher;
        self
    }

    #[must_use]
    pub fn with_clock(mut self, clock: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Self {
        self.clock = clock;
        self
    }

    pub fn issuer_url(&self) -> &str {
        &self.issuer_url
    }

    pub fn client_id(&self) -> &str {
        &self.client_id
    }

    /// The issuer's endpoints: the discovery document's, or the fixed paths
    /// under the issuer URL. With `discovery` it is a 503 while the document
    /// cannot be read.
    pub async fn endpoints(&self) -> Result<OidcEndpoints, ApiError> {
        let Some(discovery) = &self.discovery else {
            return Ok(self.fixed_endpoints());
        };
        let now = u64::try_from(unix_secs(&self.clock)).unwrap_or(0);
        let mut found = discovery
            .endpoints(now, |url| async move { self.fetch(&url).await })
            .await
            .ok_or_else(|| ApiError::service_unavailable(DISCOVERY_UNAVAILABLE))?;
        if let Some(url) = &self.jwks_url {
            found.jwks_uri.clone_from(url);
        }
        Ok(found)
    }

    fn fixed_endpoints(&self) -> OidcEndpoints {
        let issuer = &self.issuer_url;
        OidcEndpoints {
            authorization_endpoint: format!("{issuer}/authorize"),
            token_endpoint: format!("{issuer}/token"),
            revocation_endpoint: Some(format!("{issuer}/revoke")),
            jwks_uri: self
                .jwks_url
                .clone()
                .unwrap_or_else(|| format!("{issuer}/jwks")),
        }
    }

    /// GETs the JWKS or the discovery document, trusting `jwks_ca_file` when
    /// there is one.
    async fn fetch(&self, url: &str) -> Result<Vec<u8>, String> {
        match &self.jwks_ca_file {
            Some(path) => match std::fs::read(path) {
                Ok(ca) => self.fetcher.fetch_trusting(url, None, &ca).await,
                Err(e) => Err(format!("read jwks_ca_file {path}: {e}")),
            },
            None => self.fetcher.fetch(url, None).await,
        }
    }

    async fn fetch_keys(&self) -> Result<KeySet, String> {
        let url = match &self.jwks_url {
            Some(url) => url.clone(),
            None => self.endpoints().await.map_err(|err| err.message)?.jwks_uri,
        };
        parse_jwks(&self.fetch(&url).await?, &self.algorithms)
    }

    pub async fn verify_access_token(&self, token: &str) -> Result<OidcClaims, ApiError> {
        self.verify_token(token, &["at+jwt", "application/at+jwt"])
            .await
    }

    pub async fn verify_id_token(
        &self,
        token: &str,
        expected_nonce: Option<&str>,
    ) -> Result<OidcClaims, ApiError> {
        let claims = self.verify_token(token, &["JWT", "jwt", ""]).await?;
        if let Some(expected) = expected_nonce {
            if claims.nonce.as_deref() != Some(expected) {
                return Err(ApiError::unauthorized("ID token nonce mismatch"));
            }
        }
        Ok(claims)
    }

    /// Verifies the ID token a person signs in with, when it is the only
    /// token read: what [`OidcVerifier::verify_id_token`] checks, with the
    /// nonce and `iat` required, and `azp` this client when the token has one
    /// or has several audiences (OpenID Connect Core, section 3.1.3.7).
    pub async fn verify_sign_in_token(
        &self,
        token: &str,
        expected_nonce: &str,
    ) -> Result<OidcClaims, ApiError> {
        let claims = self.verify_token(token, &["JWT", "jwt", ""]).await?;
        if expected_nonce.is_empty() || claims.nonce.as_deref() != Some(expected_nonce) {
            return Err(ApiError::unauthorized("ID token nonce mismatch"));
        }
        if claims.iat.is_none() {
            return Err(ApiError::unauthorized("JWT missing iat"));
        }
        let ours = match claims.raw.get("azp") {
            Some(azp) => *azp == *self.client_id,
            None => claims.aud.len() == 1,
        };
        if !ours {
            return Err(ApiError::unauthorized("Invalid JWT authorized party"));
        }
        Ok(claims)
    }

    /// Converts verified access-token claims into a SuperSchematic [`Principal`].
    pub fn to_principal(&self, claims: &OidcClaims) -> Principal {
        let mut perms: BTreeSet<String> = claims.permissions.iter().cloned().collect();
        if self.include_roles_in_permissions {
            for role in &claims.roles {
                if self.role_permission_prefix.is_empty() {
                    perms.insert(role.clone());
                } else {
                    perms.insert(format!("{}{}", self.role_permission_prefix, role));
                }
            }
        }
        let mut principal = Principal {
            subject: claims.sub.clone(),
            permissions: perms.into_iter().collect(),
            claims: claims.raw.clone(),
            kind: PrincipalKind::User,
            ..Principal::default()
        };
        if let Some(grant) = &claims.grant {
            principal = principal.with_credential(Credential {
                kind: CredentialKind::OAuth,
                id: grant.clone(),
            });
        }
        principal
    }

    async fn resolve_key(
        &self,
        algorithm: JwsAlgorithm,
        kid: &str,
    ) -> Result<Option<Arc<PublicKey>>, ApiError> {
        let id = (algorithm, kid.to_string());
        let now = u64::try_from(unix_secs(&self.clock)).unwrap_or(0);
        let should_fetch = {
            let guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
            let stale =
                guard.keys.is_none() || now.saturating_sub(guard.fetched_at) >= JWKS_MAX_AGE_SECS;
            let missing = !stale
                && guard
                    .keys
                    .as_ref()
                    .is_some_and(|keys| !keys.contains_key(&id));
            let can_refetch = guard
                .attempted_at
                .is_none_or(|t| now.saturating_sub(t) >= JWKS_MIN_INTERVAL_SECS);
            stale || (missing && can_refetch)
        };

        if should_fetch {
            {
                let mut guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
                guard.attempted_at = Some(now);
            }
            match self.fetch_keys().await {
                Ok(parsed) => {
                    let mut guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
                    guard.keys = Some(parsed);
                    guard.fetched_at = now;
                }
                Err(_) => {
                    let guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
                    if guard.keys.is_none() {
                        return Err(ApiError::new(
                            StatusCode::SERVICE_UNAVAILABLE,
                            "service_unavailable",
                            "OIDC key set unavailable",
                        ));
                    }
                }
            }
        }

        let guard = self.cache.lock().unwrap_or_else(|e| e.into_inner());
        let Some(keys) = guard.keys.as_ref() else {
            return Err(ApiError::new(
                StatusCode::SERVICE_UNAVAILABLE,
                "service_unavailable",
                "OIDC key set unavailable",
            ));
        };
        Ok(keys.get(&id).cloned())
    }

    async fn verify_token(
        &self,
        token: &str,
        accepted_types: &[&str],
    ) -> Result<OidcClaims, ApiError> {
        let parsed = Jws::parse(token).ok_or_else(|| ApiError::unauthorized("Malformed JWT"))?;

        let algorithm = parsed
            .header
            .get("alg")
            .and_then(Value::as_str)
            .and_then(JwsAlgorithm::from_header)
            .filter(|algorithm| self.algorithms.contains(algorithm))
            .ok_or_else(|| ApiError::unauthorized("Unsupported JWT algorithm"))?;

        let typ = parsed
            .header
            .get("typ")
            .and_then(Value::as_str)
            .unwrap_or("");
        if !accepted_types.contains(&typ) {
            return Err(ApiError::unauthorized("Unexpected JWT type"));
        }

        let kid = parsed
            .header
            .get("kid")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| ApiError::unauthorized("JWT missing key ID"))?;

        let key = self
            .resolve_key(algorithm, kid)
            .await?
            .ok_or_else(|| ApiError::unauthorized("Unknown JWT signing key"))?;

        if !key.verify(
            algorithm,
            parsed.signing_input.as_bytes(),
            &parsed.signature,
        ) {
            return Err(ApiError::unauthorized("Invalid JWT signature"));
        }

        let iss = str_claim(&parsed.payload, "iss")
            .ok_or_else(|| ApiError::unauthorized("JWT missing issuer"))?;
        if iss != self.issuer_url && !self.issuer_aliases.contains(&iss) {
            return Err(ApiError::unauthorized("Invalid JWT issuer"));
        }

        let aud = aud_claim(&parsed.payload);
        if !aud.iter().any(|a| a == &self.client_id) {
            return Err(ApiError::unauthorized("Invalid JWT audience"));
        }

        let exp = int_claim(&parsed.payload, "exp")
            .ok_or_else(|| ApiError::unauthorized("JWT missing exp"))?;
        let now = unix_secs(&self.clock);
        if now > exp.saturating_add(self.leeway_secs) {
            return Err(ApiError::unauthorized("JWT expired"));
        }
        if let Some(nbf) = int_claim(&parsed.payload, "nbf") {
            if now.saturating_add(self.leeway_secs) < nbf {
                return Err(ApiError::unauthorized("JWT not yet valid"));
            }
        }
        if let Some(iat) = int_claim(&parsed.payload, "iat") {
            if now.saturating_add(self.leeway_secs) < iat {
                return Err(ApiError::unauthorized("JWT issued in the future"));
            }
        }

        let sub = str_claim(&parsed.payload, "sub")
            .ok_or_else(|| ApiError::unauthorized("JWT missing subject"))?;

        let workspace_id = str_claim(&parsed.payload, "workspace_id");
        let workspace_slug = str_claim(&parsed.payload, "workspace_slug")
            .or_else(|| str_claim(&parsed.payload, "tenant"));

        if !self.allowed_workspaces.is_empty() {
            let ok = workspace_slug
                .as_deref()
                .is_some_and(|s| self.allowed_workspaces.iter().any(|a| a == s))
                || workspace_id
                    .as_deref()
                    .is_some_and(|s| self.allowed_workspaces.iter().any(|a| a == s));
            if !ok {
                return Err(ApiError::forbidden(
                    "Workspace is not allowed for this application",
                ));
            }
        }

        let scopes = str_claim(&parsed.payload, "scope")
            .map(|s| s.split_whitespace().map(ToString::to_string).collect())
            .unwrap_or_default();

        Ok(OidcClaims {
            sub,
            iss: self.issuer_url.clone(),
            aud,
            exp,
            iat: int_claim(&parsed.payload, "iat"),
            jti: str_claim(&parsed.payload, "jti"),
            grant: str_claim(&parsed.payload, "grant"),
            client_id: str_claim(&parsed.payload, "client_id"),
            workspace_id,
            workspace_slug,
            email: str_claim(&parsed.payload, "email"),
            name: str_claim(&parsed.payload, "name"),
            nonce: str_claim(&parsed.payload, "nonce"),
            roles: str_list_claim(&parsed.payload, "roles"),
            permissions: str_list_claim(&parsed.payload, "permissions"),
            scopes,
            raw: parsed.payload,
        })
    }
}

const DISCOVERY_UNAVAILABLE: &str = "OIDC discovery document unavailable";

/// Whether an error is the 503 of a discovery document that cannot be read,
/// which says nothing about the caller's session.
#[cfg(feature = "server")]
fn is_discovery_outage(err: &ApiError) -> bool {
    err.status == StatusCode::SERVICE_UNAVAILABLE && err.message == DISCOVERY_UNAVAILABLE
}

fn str_claim(map: &Map<String, Value>, key: &str) -> Option<String> {
    map.get(key)
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string)
}

fn int_claim(map: &Map<String, Value>, key: &str) -> Option<i64> {
    map.get(key).and_then(|v| {
        v.as_i64()
            .or_else(|| v.as_f64().filter(|f| f.is_finite()).map(|f| f as i64))
    })
}

fn str_list_claim(map: &Map<String, Value>, key: &str) -> Vec<String> {
    map.get(key)
        .and_then(Value::as_array)
        .map(|arr| {
            arr.iter()
                .filter_map(Value::as_str)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .collect()
        })
        .unwrap_or_default()
}

fn aud_claim(map: &Map<String, Value>) -> Vec<String> {
    match map.get("aud") {
        Some(Value::String(s)) if !s.is_empty() => vec![s.clone()],
        Some(Value::Array(arr)) => arr
            .iter()
            .filter_map(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string)
            .collect(),
        _ => Vec::new(),
    }
}

fn read_cookie(headers: &HeaderMap, name: &str) -> Option<String> {
    for value in headers.get_all(COOKIE) {
        let Ok(raw) = value.to_str() else {
            continue;
        };
        for pair in raw.split(';') {
            let Some((k, v)) = pair.split_once('=') else {
                continue;
            };
            if k.trim() == name {
                return Some(v.trim().to_string());
            }
        }
    }
    None
}

/// SuperSchematic [`Authenticator`] backed by [`OidcVerifier`].
/// Reads `Authorization: Bearer <token>` first and, when `session_secret` is
/// configured, falls back to the encrypted HTTP-only BFF session cookie.
pub struct OidcAuthenticator {
    verifier: Arc<OidcVerifier>,
    cipher: Option<Arc<OidcSessionCipher>>,
    session_cookie_name: String,
}

impl OidcAuthenticator {
    pub fn new(verifier: Arc<OidcVerifier>) -> Self {
        Self {
            verifier,
            cipher: None,
            session_cookie_name: DEFAULT_SESSION_COOKIE_NAME.to_string(),
        }
    }

    pub fn with_session_cookie(
        mut self,
        cipher: Arc<OidcSessionCipher>,
        cookie_name: impl Into<String>,
    ) -> Self {
        self.cipher = Some(cipher);
        self.session_cookie_name = cookie_name.into();
        self
    }

    /// Extracts the raw access token from the request's Bearer header or
    /// encrypted session cookie for downstream delegated API calls (e.g.
    /// forwarding delegated calls to an upstream API).
    pub fn extract_access_token(&self, headers: &HeaderMap) -> Option<String> {
        if let Some(tok) = bearer_token(headers) {
            return Some(tok.to_string());
        }
        let cipher = self.cipher.as_ref()?;
        let raw = read_cookie(headers, &self.session_cookie_name)?;
        let session: OidcSession = cipher.open(&raw)?;
        Some(session.access_token)
    }
}

#[async_trait]
impl Authenticator for OidcAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(token) = self.extract_access_token(&request.headers) else {
            return Ok(None);
        };
        let claims = self.verifier.verify_access_token(&token).await?;
        Ok(Some(self.verifier.to_principal(&claims)))
    }
}

/// What a token calls the person: its name, or the given and family names
/// it has.
#[cfg(feature = "identity")]
fn person_name(claims: &OidcClaims) -> Option<String> {
    let name = claims.name.clone().unwrap_or_else(|| {
        ["given_name", "family_name"]
            .into_iter()
            .filter_map(|key| str_claim(&claims.raw, key))
            .collect::<Vec<_>>()
            .join(" ")
    });
    (!name.trim().is_empty()).then_some(name)
}

/// The caller verified access token claims are about, as the identity
/// service takes one. An access token without an `email` claim takes the
/// address, and whether it is verified, from the ID token of the same
/// sign-in; only one about the same subject counts. A token whose subject
/// is the client it was issued to is the client's own (RFC 9068, section
/// 2.2), not a person's.
#[cfg(feature = "identity")]
fn external_caller(
    verifier: &OidcVerifier,
    claims: &OidcClaims,
    transport: Transport,
    id_claims: Option<&OidcClaims>,
) -> ExternalCaller {
    let profile = id_claims.filter(|id| id.sub == claims.sub);
    let addressed = if claims.email.is_some() {
        Some(claims)
    } else {
        profile
    };
    let subject = Some(claims.sub.as_str());
    ExternalCaller {
        external: ExternalSubject {
            issuer: claims.iss.clone(),
            subject: claims.sub.clone(),
        },
        email: addressed.and_then(|c| c.email.clone()),
        // The boolean alone: some issuers write the string "true" for an
        // address they were only told.
        email_verified: addressed
            .is_some_and(|c| c.raw.get("email_verified") == Some(&Value::Bool(true))),
        name: person_name(claims).or_else(|| profile.and_then(person_name)),
        issued_at: claims.iat,
        permissions: verifier.to_principal(claims).permissions,
        claims: claims.raw.clone(),
        grant: claims.grant.clone(),
        client: subject == claims.client_id.as_deref()
            || subject == claims.raw.get("azp").and_then(Value::as_str),
        transport,
    }
}

/// The ID token's claims, or `None` for one that does not verify now: past
/// its expiry it says nothing about the caller.
#[cfg(feature = "identity")]
async fn id_token_claims(verifier: &OidcVerifier, id_token: Option<&str>) -> Option<OidcClaims> {
    verifier.verify_id_token(id_token?, None).await.ok()
}

/// What an identity service signs its users in with when they are the
/// issuer's (#1323): [`crate::identity::Service::with_external_sign_in`].
/// It reads what [`OidcAuthenticator`] reads, `Authorization: Bearer
/// <token>` and, with a `session_secret`, the encrypted HTTP-only BFF
/// session cookie, and the service finds or creates the user the token is
/// about.
#[cfg(feature = "identity")]
pub struct OidcSignIn {
    verifier: Arc<OidcVerifier>,
    cipher: Option<OidcSessionCipher>,
    session_cookie_name: String,
    link_by_email: bool,
    directory: Option<DirectorySettings>,
}

#[cfg(feature = "identity")]
impl OidcSignIn {
    pub fn new(config: &OidcConfig, verifier: Arc<OidcVerifier>) -> Result<Self, String> {
        Ok(Self {
            verifier,
            cipher: config
                .session_secret
                .as_deref()
                .map(OidcSessionCipher::new)
                .transpose()?,
            session_cookie_name: config.session_cookie_name.clone(),
            link_by_email: false,
            directory: None,
        })
    }

    /// Whether a first sign-in whose email address is the login of a user
    /// of the project's already signs in as that user, when the token's
    /// `email_verified` is `true`. Without it, such a sign-in is refused.
    #[must_use]
    pub fn with_link_by_email(mut self, link_by_email: bool) -> Self {
        self.link_by_email = link_by_email;
        self
    }

    /// Makes the issuer's directory the one creator of the project's users:
    /// a sign-in with no row is refused. `secret` is the bearer secret of
    /// the SCIM routes ([`crate::identity::ScimServer`]), without which, or
    /// with one of spaces alone, there are none.
    pub fn with_directory(mut self, secret: Option<String>) -> Result<Self, String> {
        let secret = secret.as_deref().map(str::trim).filter(|s| !s.is_empty());
        self.directory = Some(DirectorySettings::new(self.verifier.issuer_url(), secret)?);
        Ok(self)
    }
}

#[cfg(feature = "identity")]
#[async_trait]
impl ExternalSignIn for OidcSignIn {
    fn link_by_email(&self) -> bool {
        self.link_by_email
    }

    fn directory(&self) -> Option<&DirectorySettings> {
        self.directory.as_ref()
    }

    async fn authenticate(&self, headers: &HeaderMap) -> Result<Option<ExternalCaller>, ApiError> {
        if headers.contains_key(AUTHORIZATION) {
            let one = headers.get_all(AUTHORIZATION).iter().count() == 1;
            let token = bearer_token(headers)
                .filter(|_| one)
                .ok_or_else(|| ApiError::unauthorized("Malformed Authorization header"))?;
            let claims = self.verifier.verify_access_token(token).await?;
            return Ok(Some(external_caller(
                &self.verifier,
                &claims,
                Transport::Bearer,
                None,
            )));
        }
        let session = self.cipher.as_ref().and_then(|cipher| {
            cipher.open::<OidcSession>(&read_cookie(headers, &self.session_cookie_name)?)
        });
        let Some(session) = session.filter(|session| !session.access_token.is_empty()) else {
            return Ok(None);
        };
        let claims = self
            .verifier
            .verify_access_token(&session.access_token)
            .await?;
        let id_claims = if claims.email.is_none() {
            id_token_claims(&self.verifier, session.id_token.as_deref()).await
        } else {
            None
        };
        Ok(Some(external_caller(
            &self.verifier,
            &claims,
            Transport::Cookie,
            id_claims.as_ref(),
        )))
    }
}

/// Token endpoint response from `/token`.
#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct TokenResponse {
    pub access_token: String,
    #[serde(default)]
    pub refresh_token: Option<String>,
    #[serde(default)]
    pub id_token: Option<String>,
    #[serde(default)]
    pub expires_in: Option<i64>,
}

/// Abstraction over HTTP POSTs to `/token` and `/revoke` so BFF flows are
/// testable without network I/O and work with `reqwest` when `http-client` is enabled.
#[async_trait]
pub trait OidcTokenClient: Send + Sync + 'static {
    async fn exchange_token(
        &self,
        token_url: &str,
        basic_auth: Option<&str>,
        form: &[(String, String)],
    ) -> Result<TokenResponse, String>;

    async fn revoke_token(
        &self,
        revoke_url: &str,
        basic_auth: Option<&str>,
        form: &[(String, String)],
    ) -> Result<(), String>;
}

#[cfg(feature = "http-client")]
pub struct ReqwestOidcTokenClient {
    client: reqwest::Client,
}

#[cfg(feature = "http-client")]
impl ReqwestOidcTokenClient {
    pub fn new(ca_file: Option<&str>) -> Result<Self, String> {
        let mut builder = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(10))
            .redirect(reqwest::redirect::Policy::none());
        if let Some(path) = ca_file {
            let pem = std::fs::read(path).map_err(|e| format!("read jwks_ca_file {path}: {e}"))?;
            let cert = reqwest::Certificate::from_pem(&pem)
                .map_err(|e| format!("parse jwks_ca_file {path}: {e}"))?;
            builder = builder.add_root_certificate(cert);
        }
        let client = builder
            .build()
            .map_err(|e| format!("build OIDC HTTP client: {e}"))?;
        Ok(Self { client })
    }
}

#[cfg(feature = "http-client")]
#[async_trait]
impl OidcTokenClient for ReqwestOidcTokenClient {
    async fn exchange_token(
        &self,
        token_url: &str,
        basic_auth: Option<&str>,
        form: &[(String, String)],
    ) -> Result<TokenResponse, String> {
        let encoded = encode_form(form);
        let mut req = self
            .client
            .post(token_url)
            .header("content-type", "application/x-www-form-urlencoded")
            .header("accept", "application/json")
            .body(encoded);
        if let Some(auth) = basic_auth {
            req = req.header("authorization", auth);
        }
        let resp = req
            .send()
            .await
            .map_err(|e| format!("POST {token_url}: {e}"))?;
        let status = resp.status();
        let bytes = resp
            .bytes()
            .await
            .map_err(|e| format!("read {token_url} body: {e}"))?;
        if !status.is_success() {
            return Err(format!("POST {token_url} returned {status}"));
        }
        serde_json::from_slice(&bytes).map_err(|e| format!("decode token response: {e}"))
    }

    async fn revoke_token(
        &self,
        revoke_url: &str,
        basic_auth: Option<&str>,
        form: &[(String, String)],
    ) -> Result<(), String> {
        let encoded = encode_form(form);
        let mut req = self
            .client
            .post(revoke_url)
            .header("content-type", "application/x-www-form-urlencoded")
            .body(encoded);
        if let Some(auth) = basic_auth {
            req = req.header("authorization", auth);
        }
        let _ = req.send().await;
        Ok(())
    }
}

fn percent_encode(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for byte in input.bytes() {
        match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => {
                out.push(byte as char);
            }
            _ => {
                out.push('%');
                out.push_str(&format!("{byte:02X}"));
            }
        }
    }
    out
}

fn encode_form(pairs: &[(String, String)]) -> String {
    pairs
        .iter()
        .map(|(k, v)| format!("{}={}", percent_encode(k), percent_encode(v)))
        .collect::<Vec<_>>()
        .join("&")
}

/// The `Authorization` of a confidential client at the token and revocation
/// endpoints.
fn basic_auth(client_id: &str, secret: &str) -> String {
    let raw = format!("{}:{}", percent_encode(client_id), percent_encode(secret));
    format!("Basic {}", BASE64_STD.encode(raw.as_bytes()))
}

fn http_only_cookie(name: &str, value: &str, max_age: i64, secure: bool) -> String {
    let secure = if secure { "; Secure" } else { "" };
    format!("{name}={value}; Path=/; HttpOnly; SameSite=Lax; Max-Age={max_age}{secure}")
}

/// A login to send to the issuer: its transaction, which the callback reads
/// from its cookie, and the URL of the issuer's sign-in page.
fn new_login(
    config: &OidcConfig,
    client_id: &str,
    authorization_endpoint: &str,
    return_to: Option<&str>,
    now: i64,
) -> Result<(LoginTransaction, String), String> {
    let tx = LoginTransaction {
        state: random_base64url(24)?,
        verifier: random_base64url(32)?,
        nonce: random_base64url(24)?,
        return_to: sanitize_return_to(return_to, &config.default_return_to),
        expires_at: now.saturating_add(TX_COOKIE_TTL_SECS),
        issuer: None,
    };
    let scopes = if config.scopes.is_empty() {
        "openid profile email".to_string()
    } else {
        config.scopes.join(" ")
    };
    let redirect_uri = config.redirect_uri.as_deref().unwrap_or("");
    let query = encode_form(&[
        ("response_type".to_string(), "code".to_string()),
        ("client_id".to_string(), client_id.to_string()),
        ("redirect_uri".to_string(), redirect_uri.to_string()),
        ("scope".to_string(), scopes),
        (
            "code_challenge".to_string(),
            pkce_challenge_s256(&tx.verifier),
        ),
        ("code_challenge_method".to_string(), "S256".to_string()),
        ("state".to_string(), tx.state.clone()),
        ("nonce".to_string(), tx.nonce.clone()),
    ]);
    // An endpoint may have a query of its own (RFC 6749, section 3.1).
    let separator = if authorization_endpoint.contains('?') {
        '&'
    } else {
        '?'
    };
    Ok((tx, format!("{authorization_endpoint}{separator}{query}")))
}

/// Stateful BFF OIDC handler backing `/login`, `/callback`, `/refresh`,
/// `/logout`, and `/me`.
pub struct OidcBff {
    config: OidcConfig,
    /// The origin of the config's `redirect_uri`.
    origin: String,
    verifier: Arc<OidcVerifier>,
    cipher: Arc<OidcSessionCipher>,
    token_client: Arc<dyn OidcTokenClient>,
    clock: Clock,
    #[cfg(feature = "identity")]
    users: Option<Arc<ExternalUsers>>,
}

/// Whether claims came from the `Authorization` header or the session
/// cookie, with the cookie's ID token, which only a project's users
/// (`identity`) are looked up by.
#[cfg_attr(not(feature = "identity"), allow(dead_code))]
enum ClaimsFrom {
    Bearer,
    Cookie(Option<String>),
}

impl OidcBff {
    pub fn new(
        config: OidcConfig,
        verifier: Arc<OidcVerifier>,
        token_client: Arc<dyn OidcTokenClient>,
    ) -> Result<Self, String> {
        let secret = config
            .session_secret
            .as_deref()
            .ok_or_else(|| "oidc: session_secret is required for BFF routes".to_string())?;
        let redirect_uri = config
            .redirect_uri
            .as_deref()
            .map(str::trim)
            .filter(|uri| !uri.is_empty())
            .ok_or_else(|| "oidc: redirect_uri is required for BFF routes".to_string())?;
        let origin = redirect_uri
            .parse()
            .ok()
            .and_then(|uri| web_origin(&uri))
            .ok_or_else(|| "oidc: redirect_uri must be an https or http URL".to_string())?;
        let cipher = Arc::new(OidcSessionCipher::new(secret)?);
        Ok(Self {
            config,
            origin,
            verifier,
            cipher,
            token_client,
            clock: Arc::new(SystemTime::now),
            #[cfg(feature = "identity")]
            users: None,
        })
    }

    /// Signs the callback's user in as a row of the project's `User` table
    /// (#1323), with the identity service's
    /// [`crate::identity::Service::external_users`]. The callback then finds
    /// or creates the user before it answers the cookie, `/me` and
    /// `/refresh` answer their id, and each answers 403 for one the service
    /// refuses. Without it, the user's first request to the API does what
    /// the callback would.
    #[cfg(feature = "identity")]
    #[must_use]
    pub fn with_users(mut self, users: Arc<ExternalUsers>) -> Self {
        self.users = Some(users);
        self
    }

    /// The id of the project's user the claims are about, `None` without
    /// [`OidcBff::with_users`], and 403 `access_denied` for one the service
    /// refuses.
    async fn local_user(
        &self,
        claims: &OidcClaims,
        from: &ClaimsFrom,
    ) -> Result<Option<String>, ApiError> {
        #[cfg(feature = "identity")]
        if let Some(users) = &self.users {
            let (transport, id_token) = match from {
                ClaimsFrom::Bearer => (Transport::Bearer, None),
                ClaimsFrom::Cookie(id_token) => (Transport::Cookie, id_token.as_deref()),
            };
            let id_claims = if claims.email.is_none() {
                id_token_claims(&self.verifier, id_token).await
            } else {
                None
            };
            let caller = external_caller(&self.verifier, claims, transport, id_claims.as_ref());
            return match users.resolve(&caller).await {
                Ok(user) => Ok(Some(user.id)),
                Err(err) if err.status == StatusCode::FORBIDDEN => Err(ApiError::new(
                    StatusCode::FORBIDDEN,
                    "access_denied",
                    err.message,
                )),
                Err(err) => Err(err),
            };
        }
        let _ = (claims, from);
        Ok(None)
    }

    #[must_use]
    pub fn with_clock(mut self, clock: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Self {
        self.clock = clock;
        self
    }

    pub fn cipher(&self) -> Arc<OidcSessionCipher> {
        Arc::clone(&self.cipher)
    }

    pub fn verifier(&self) -> Arc<OidcVerifier> {
        Arc::clone(&self.verifier)
    }

    /// Returns a matching [`OidcAuthenticator`] that shares the same verifier
    /// and encrypted session cookie cipher.
    pub fn authenticator(&self) -> Arc<OidcAuthenticator> {
        Arc::new(
            OidcAuthenticator::new(Arc::clone(&self.verifier)).with_session_cookie(
                Arc::clone(&self.cipher),
                self.config.session_cookie_name.clone(),
            ),
        )
    }

    fn tx_cookie_name(&self) -> String {
        format!("{}_tx", self.config.session_cookie_name)
    }

    fn basic_auth_header(&self) -> Option<String> {
        let secret = self.config.client_secret.as_deref()?;
        Some(basic_auth(self.verifier.client_id(), secret))
    }

    fn format_cookie(&self, name: &str, value: &str, max_age: i64) -> String {
        http_only_cookie(name, value, max_age, self.config.effective_cookie_secure())
    }

    fn clear_cookie(&self, name: &str) -> String {
        self.format_cookie(name, "", 0)
    }

    /// Starts an Authorization Code + PKCE (`S256`) + OIDC `nonce` login flow,
    /// returning `(authorize_redirect_url, set_cookie_header)`. It fetches
    /// nothing, so a config with `discovery` needs [`OidcBff::begin_login`].
    pub fn start_login(&self, return_to: Option<&str>) -> Result<(String, String), String> {
        if self.config.discovery {
            return Err("oidc: with discovery, a login starts with begin_login".to_string());
        }
        self.login_at(&self.verifier.fixed_endpoints(), return_to)
    }

    /// [`OidcBff::start_login`] at the endpoint the issuer's discovery
    /// document names, when the config asks for it: a 503 while the document
    /// cannot be read.
    pub async fn begin_login(&self, return_to: Option<&str>) -> Result<(String, String), ApiError> {
        let endpoints = self.verifier.endpoints().await?;
        self.login_at(&endpoints, return_to)
            .map_err(|msg| ApiError::new(StatusCode::INTERNAL_SERVER_ERROR, "internal", msg))
    }

    fn login_at(
        &self,
        endpoints: &OidcEndpoints,
        return_to: Option<&str>,
    ) -> Result<(String, String), String> {
        let (tx, url) = new_login(
            &self.config,
            self.verifier.client_id(),
            &endpoints.authorization_endpoint,
            return_to,
            unix_secs(&self.clock),
        )?;
        let sealed = self.cipher.seal(&tx)?;
        let cookie = self.format_cookie(&self.tx_cookie_name(), &sealed, TX_COOKIE_TTL_SECS);
        Ok((url, cookie))
    }

    /// Completes the OAuth callback: verifies `state`, exchanges `code` + PKCE
    /// verifier, validates the access token and ID token `nonce`, and
    /// returns `(location, set_session_cookie_header, clear_tx_cookie_header)`:
    /// `location` is the URL of the login's `return_to` on the origin of
    /// `redirect_uri`, as the `Location` header holds it.
    /// A user the project refuses ([`OidcBff::with_users`]) is 403
    /// `access_denied`.
    pub async fn finish_callback(
        &self,
        headers: &HeaderMap,
        code: &str,
        state: &str,
    ) -> Result<(String, String, String), ApiError> {
        let clear_tx = self.clear_cookie(&self.tx_cookie_name());
        let raw_tx = read_cookie(headers, &self.tx_cookie_name())
            .ok_or_else(|| ApiError::bad_request("Missing authorization transaction cookie"))?;
        let tx: LoginTransaction = self
            .cipher
            .open(&raw_tx)
            .ok_or_else(|| ApiError::bad_request("Invalid authorization transaction cookie"))?;
        if tx.state != state || unix_secs(&self.clock) > tx.expires_at {
            return Err(ApiError::bad_request(
                "Invalid or expired authorization state",
            ));
        }
        let token_url = self.verifier.endpoints().await?.token_endpoint;

        let mut form = vec![
            ("grant_type".to_string(), "authorization_code".to_string()),
            ("code".to_string(), code.to_string()),
            (
                "redirect_uri".to_string(),
                self.config.redirect_uri.clone().unwrap_or_default(),
            ),
            ("code_verifier".to_string(), tx.verifier),
        ];
        let basic = self.basic_auth_header();
        if basic.is_none() {
            form.push((
                "client_id".to_string(),
                self.verifier.client_id().to_string(),
            ));
        }
        let tok = self
            .token_client
            .exchange_token(&token_url, basic.as_deref(), &form)
            .await
            .map_err(|_| ApiError::unauthorized("Token exchange failed"))?;

        let claims = self.verifier.verify_access_token(&tok.access_token).await?;
        if let Some(id_token) = tok.id_token.as_deref() {
            self.verifier
                .verify_id_token(id_token, Some(&tx.nonce))
                .await?;
        }
        self.local_user(&claims, &ClaimsFrom::Cookie(tok.id_token.clone()))
            .await?;

        let session = OidcSession {
            access_token: tok.access_token,
            refresh_token: tok.refresh_token,
            id_token: tok.id_token,
            expires_at: claims.exp,
        };
        let sealed = self.cipher.seal(&session).map_err(|_| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal",
                "Failed to seal session",
            )
        })?;
        let session_cookie = self.format_cookie(
            &self.config.session_cookie_name,
            &sealed,
            SESSION_COOKIE_MAX_AGE_SECS,
        );
        let return_to = sanitize_return_to(Some(&tx.return_to), &self.config.default_return_to);
        let location = location_on(&self.origin, &return_to);
        Ok((location, session_cookie, clear_tx))
    }

    /// Rotates the refresh token from the encrypted session cookie and returns
    /// `(verified_claims, new_set_session_cookie_header)`.
    pub async fn refresh_session(
        &self,
        headers: &HeaderMap,
    ) -> Result<(OidcClaims, String), ApiError> {
        let (claims, cookie, _) = self.rotate_session(headers).await?;
        Ok((claims, cookie))
    }

    /// [`OidcBff::refresh_session`], with the new session's ID token.
    async fn rotate_session(
        &self,
        headers: &HeaderMap,
    ) -> Result<(OidcClaims, String, Option<String>), ApiError> {
        let raw = read_cookie(headers, &self.config.session_cookie_name)
            .ok_or_else(|| ApiError::unauthorized("Authentication required"))?;
        let session: OidcSession = self
            .cipher
            .open(&raw)
            .ok_or_else(|| ApiError::unauthorized("Invalid session cookie"))?;
        let refresh_token = session
            .refresh_token
            .as_deref()
            .ok_or_else(|| ApiError::unauthorized("No refresh token available"))?;
        let mut form = vec![
            ("grant_type".to_string(), "refresh_token".to_string()),
            ("refresh_token".to_string(), refresh_token.to_string()),
        ];
        let basic = self.basic_auth_header();
        if basic.is_none() {
            form.push((
                "client_id".to_string(),
                self.verifier.client_id().to_string(),
            ));
        }
        let token_url = self.verifier.endpoints().await?.token_endpoint;
        let tok = self
            .token_client
            .exchange_token(&token_url, basic.as_deref(), &form)
            .await
            .map_err(|_| ApiError::unauthorized("Token refresh failed"))?;
        let claims = self.verifier.verify_access_token(&tok.access_token).await?;
        let next = OidcSession {
            access_token: tok.access_token,
            refresh_token: tok.refresh_token.or(session.refresh_token),
            id_token: tok.id_token.or(session.id_token),
            expires_at: claims.exp,
        };
        let sealed = self.cipher.seal(&next).map_err(|_| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal",
                "Failed to seal session",
            )
        })?;
        let cookie = self.format_cookie(
            &self.config.session_cookie_name,
            &sealed,
            SESSION_COOKIE_MAX_AGE_SECS,
        );
        Ok((claims, cookie, next.id_token))
    }

    /// Revokes the session's refresh token (best-effort) and returns the
    /// `Set-Cookie` header that clears the session cookie.
    pub async fn logout(&self, headers: &HeaderMap) -> String {
        if let Some(raw) = read_cookie(headers, &self.config.session_cookie_name) {
            if let Some(session) = self.cipher.open::<OidcSession>(&raw) {
                let endpoints = self.verifier.endpoints().await.ok();
                let revoke_url = endpoints.and_then(|found| found.revocation_endpoint);
                if let (Some(rt), Some(revoke_url)) = (session.refresh_token, revoke_url) {
                    let mut form = vec![
                        ("token".to_string(), rt),
                        ("token_type_hint".to_string(), "refresh_token".to_string()),
                    ];
                    let basic = self.basic_auth_header();
                    if basic.is_none() {
                        form.push((
                            "client_id".to_string(),
                            self.verifier.client_id().to_string(),
                        ));
                    }
                    let _ = self
                        .token_client
                        .revoke_token(&revoke_url, basic.as_deref(), &form)
                        .await;
                }
            }
        }
        self.clear_cookie(&self.config.session_cookie_name)
    }

    /// Reads the current user's verified claims from Bearer auth or the
    /// encrypted session cookie (auto-refreshing if expired).
    pub async fn current_user(
        &self,
        headers: &HeaderMap,
    ) -> Result<(OidcClaims, Option<String>), ApiError> {
        let (claims, cookie, _) = self.current_claims(headers).await?;
        Ok((claims, cookie))
    }

    /// [`OidcBff::current_user`], with where the claims came from.
    async fn current_claims(
        &self,
        headers: &HeaderMap,
    ) -> Result<(OidcClaims, Option<String>, ClaimsFrom), ApiError> {
        if let Some(tok) = bearer_token(headers) {
            let claims = self.verifier.verify_access_token(tok).await?;
            return Ok((claims, None, ClaimsFrom::Bearer));
        }
        let raw = read_cookie(headers, &self.config.session_cookie_name)
            .ok_or_else(|| ApiError::unauthorized("Authentication required"))?;
        let session: OidcSession = self
            .cipher
            .open(&raw)
            .ok_or_else(|| ApiError::unauthorized("Invalid session cookie"))?;
        match self
            .verifier
            .verify_access_token(&session.access_token)
            .await
        {
            Ok(claims) => Ok((claims, None, ClaimsFrom::Cookie(session.id_token))),
            Err(_) if session.refresh_token.is_some() => {
                let (claims, cookie, id_token) = self.rotate_session(headers).await?;
                Ok((claims, Some(cookie), ClaimsFrom::Cookie(id_token)))
            }
            Err(err) => Err(err),
        }
    }
}

/// Mounts the Axum BFF routes (`/login`, `/callback`, `/refresh`, `/logout`, `/me`).
#[cfg(feature = "server")]
pub fn oidc_router(bff: Arc<OidcBff>) -> axum::Router {
    use axum::extract::{Query, State};
    use axum::http::header::{LOCATION, SET_COOKIE};
    use axum::response::{IntoResponse, Response};
    use axum::routing::{get, post};
    use axum::{Json, Router};

    #[derive(Deserialize)]
    struct LoginQuery {
        return_to: Option<String>,
        #[serde(rename = "returnTo")]
        return_to_camel: Option<String>,
    }

    #[derive(Deserialize)]
    struct CallbackQuery {
        code: Option<String>,
        state: Option<String>,
        error: Option<String>,
        error_description: Option<String>,
    }

    /// The answer of `/me` and `/refresh`: the claims' profile, with the id
    /// of the project's user they are about, or why the project refuses them.
    async fn profile(bff: &OidcBff, claims: &OidcClaims, from: &ClaimsFrom) -> Response {
        match bff.local_user(claims, from).await {
            Ok(id) => {
                let mut body = user_json(claims);
                if let Some(id) = id {
                    body["user"]["id"] = Value::from(id);
                }
                (StatusCode::OK, Json(body)).into_response()
            }
            Err(err) => (
                err.status,
                Json(serde_json::json!({
                    "authenticated": false,
                    "error": err.code,
                    "error_description": err.message,
                })),
            )
                .into_response(),
        }
    }

    fn user_json(claims: &OidcClaims) -> Value {
        serde_json::json!({
            "authenticated": true,
            "user": {
                "sub": claims.sub,
                "email": claims.email,
                "name": claims.name,
                "workspaceId": claims.workspace_id,
                "workspaceSlug": claims.workspace_slug,
                "roles": claims.roles,
                "permissions": claims.permissions,
                "scopes": claims.scopes,
            }
        })
    }

    fn error_json(err: &ApiError) -> Response {
        (
            err.status,
            Json(serde_json::json!({ "error": err.code, "error_description": err.message })),
        )
            .into_response()
    }

    async fn login_handler(
        State(bff): State<Arc<OidcBff>>,
        Query(q): Query<LoginQuery>,
    ) -> Response {
        let target = q.return_to.as_deref().or(q.return_to_camel.as_deref());
        match bff.begin_login(target).await {
            Ok((url, cookie)) => {
                let mut res = (StatusCode::FOUND, ()).into_response();
                if let Ok(loc) = http::HeaderValue::from_str(&url) {
                    res.headers_mut().insert(LOCATION, loc);
                }
                if let Ok(sc) = http::HeaderValue::from_str(&cookie) {
                    res.headers_mut().append(SET_COOKIE, sc);
                }
                res
            }
            Err(err) => error_json(&err),
        }
    }

    async fn callback_handler(
        State(bff): State<Arc<OidcBff>>,
        headers: HeaderMap,
        Query(q): Query<CallbackQuery>,
    ) -> Response {
        if let Some(err) = q.error {
            let desc = q.error_description.unwrap_or_else(|| err.clone());
            let mut res = (
                StatusCode::BAD_REQUEST,
                Json(serde_json::json!({ "error": err, "error_description": desc })),
            )
                .into_response();
            if let Ok(sc) = http::HeaderValue::from_str(&bff.clear_cookie(&bff.tx_cookie_name())) {
                res.headers_mut().append(SET_COOKIE, sc);
            }
            return res;
        }
        let (Some(code), Some(state)) = (q.code.as_deref(), q.state.as_deref()) else {
            return (
                StatusCode::BAD_REQUEST,
                Json(serde_json::json!({ "error": "invalid_request" })),
            )
                .into_response();
        };
        match bff.finish_callback(&headers, code, state).await {
            Ok((location, session_cookie, clear_tx)) => {
                let mut res = (StatusCode::FOUND, ()).into_response();
                if let Ok(loc) = http::HeaderValue::from_str(&location) {
                    res.headers_mut().insert(LOCATION, loc);
                }
                if let Ok(sc) = http::HeaderValue::from_str(&clear_tx) {
                    res.headers_mut().append(SET_COOKIE, sc);
                }
                if let Ok(sc) = http::HeaderValue::from_str(&session_cookie) {
                    res.headers_mut().append(SET_COOKIE, sc);
                }
                res
            }
            Err(err) => error_json(&err),
        }
    }

    async fn refresh_handler(State(bff): State<Arc<OidcBff>>, headers: HeaderMap) -> Response {
        match bff.rotate_session(&headers).await {
            Ok((claims, cookie, id_token)) => {
                let mut res = profile(&bff, &claims, &ClaimsFrom::Cookie(id_token)).await;
                if let Ok(sc) = http::HeaderValue::from_str(&cookie) {
                    res.headers_mut().append(SET_COOKIE, sc);
                }
                res
            }
            Err(err) if is_discovery_outage(&err) => error_json(&err),
            Err(err) => {
                let mut res =
                    (err.status, Json(serde_json::json!({ "error": err.code }))).into_response();
                if let Ok(sc) =
                    http::HeaderValue::from_str(&bff.clear_cookie(&bff.config.session_cookie_name))
                {
                    res.headers_mut().append(SET_COOKIE, sc);
                }
                res
            }
        }
    }

    async fn logout_handler(State(bff): State<Arc<OidcBff>>, headers: HeaderMap) -> Response {
        let clear = bff.logout(&headers).await;
        let mut res = (StatusCode::OK, Json(serde_json::json!({ "ok": true }))).into_response();
        if let Ok(sc) = http::HeaderValue::from_str(&clear) {
            res.headers_mut().append(SET_COOKIE, sc);
        }
        res
    }

    async fn me_handler(State(bff): State<Arc<OidcBff>>, headers: HeaderMap) -> Response {
        match bff.current_claims(&headers).await {
            Ok((claims, maybe_cookie, from)) => {
                let mut res = profile(&bff, &claims, &from).await;
                if let Some(cookie) = maybe_cookie {
                    if let Ok(sc) = http::HeaderValue::from_str(&cookie) {
                        res.headers_mut().append(SET_COOKIE, sc);
                    }
                }
                res
            }
            Err(err) if is_discovery_outage(&err) => error_json(&err),
            Err(_) => (
                StatusCode::UNAUTHORIZED,
                Json(serde_json::json!({ "authenticated": false })),
            )
                .into_response(),
        }
    }

    Router::new()
        .route("/login", get(login_handler))
        .route("/callback", get(callback_handler))
        .route("/refresh", post(refresh_handler))
        .route("/logout", post(logout_handler))
        .route("/me", get(me_handler))
        .with_state(bff)
}

#[cfg(test)]
mod tests {
    use super::*;
    use aws_lc_rs::signature::{EcdsaKeyPair, KeyPair, ECDSA_P256_SHA256_FIXED_SIGNING};
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::time::Duration;

    const TEST_ISSUER: &str = "https://auth.example.com/oauth";
    const TEST_CLIENT_ID: &str = "pa_prospect_tracker";
    const TEST_SECRET: &str = "super-secret-session-key-at-least-32-chars";

    struct TestSigningKey {
        kid: String,
        pair: EcdsaKeyPair,
        jwk_json: Value,
    }

    impl TestSigningKey {
        fn generate(kid: &str) -> Self {
            let rng = SystemRandom::new();
            let pkcs8 = EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &rng)
                .expect("generate P-256 key");
            let pair = EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, pkcs8.as_ref())
                .expect("load P-256 key");
            let pub_bytes = pair.public_key().as_ref();
            assert_eq!(pub_bytes.len(), 65);
            assert_eq!(pub_bytes[0], 0x04);
            let x = jws::encode(&pub_bytes[1..33]);
            let y = jws::encode(&pub_bytes[33..65]);
            let jwk_json = serde_json::json!({
                "kty": "EC",
                "crv": "P-256",
                "kid": kid,
                "use": "sig",
                "alg": "ES256",
                "x": x,
                "y": y,
            });
            Self {
                kid: kid.to_string(),
                pair,
                jwk_json,
            }
        }

        fn sign(&self, typ: &str, payload: Value) -> String {
            let header = serde_json::json!({
                "alg": "ES256",
                "typ": typ,
                "kid": self.kid,
            });
            let h = jws::encode(&serde_json::to_vec(&header).unwrap());
            let p = jws::encode(&serde_json::to_vec(&payload).unwrap());
            let input = format!("{h}.{p}");
            let rng = SystemRandom::new();
            let sig = self.pair.sign(&rng, input.as_bytes()).expect("sign JWT");
            format!("{input}.{}", jws::encode(sig.as_ref()))
        }
    }

    struct StaticKeyFetcher {
        jwks: Mutex<Vec<Value>>,
        fetches: AtomicUsize,
    }

    #[async_trait]
    impl KeyFetcher for StaticKeyFetcher {
        async fn fetch(&self, _url: &str, _bearer: Option<&str>) -> Result<Vec<u8>, String> {
            self.fetches.fetch_add(1, Ordering::SeqCst);
            let keys = self.jwks.lock().unwrap().clone();
            Ok(serde_json::to_vec(&serde_json::json!({ "keys": keys })).unwrap())
        }
    }

    #[tokio::test]
    async fn verifies_es256_access_token_and_maps_principal() {
        let key = TestSigningKey::generate("kid-1");
        let fetcher = Arc::new(StaticKeyFetcher {
            jwks: Mutex::new(vec![key.jwk_json.clone()]),
            fetches: AtomicUsize::new(0),
        });
        let now = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let cfg = OidcConfig {
            issuer_url: TEST_ISSUER.to_string(),
            client_id: TEST_CLIENT_ID.to_string(),
            allowed_workspaces: vec!["acme".to_string()],
            role_permission_prefix: "role:".to_string(),
            ..OidcConfig::default()
        };
        let verifier = Arc::new(
            OidcVerifier::new(cfg)
                .unwrap()
                .with_key_fetcher(fetcher)
                .with_clock(Arc::new(move || now)),
        );
        let token = key.sign(
            "at+jwt",
            serde_json::json!({
                "iss": TEST_ISSUER,
                "sub": "user-123",
                "aud": TEST_CLIENT_ID,
                "iat": 1_700_000_000,
                "exp": 1_700_000_600,
                "workspace_id": "ws-1",
                "workspace_slug": "acme",
                "roles": ["Workspace Admin", "Sales"],
                "permissions": ["tenant.data.catalog"],
                "scope": "openid profile email perceptions:read",
                "grant": "grant-999",
                "client_id": TEST_CLIENT_ID,
            }),
        );

        let auth = OidcAuthenticator::new(Arc::clone(&verifier));
        let req = http::Request::builder()
            .header("authorization", format!("Bearer {token}"))
            .body(())
            .unwrap();
        let (parts, ()) = req.into_parts();
        let principal = auth.authenticate(&parts).await.unwrap().expect("principal");
        assert_eq!(principal.subject, "user-123");
        assert_eq!(principal.kind, PrincipalKind::User);
        assert!(principal
            .permissions
            .contains(&"tenant.data.catalog".to_string()));
        assert!(principal
            .permissions
            .contains(&"role:Workspace Admin".to_string()));
        assert!(principal.permissions.contains(&"role:Sales".to_string()));
        assert_eq!(
            principal.credential,
            Some(Credential {
                kind: CredentialKind::OAuth,
                id: "grant-999".to_string(),
            })
        );
    }

    #[tokio::test]
    async fn rejects_wrong_typ_aud_issuer_expired_and_disallowed_workspace() {
        let key = TestSigningKey::generate("kid-1");
        let fetcher = Arc::new(StaticKeyFetcher {
            jwks: Mutex::new(vec![key.jwk_json.clone()]),
            fetches: AtomicUsize::new(0),
        });
        let now = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let cfg = OidcConfig {
            issuer_url: TEST_ISSUER.to_string(),
            client_id: TEST_CLIENT_ID.to_string(),
            allowed_workspaces: vec!["acme".to_string()],
            leeway_secs: 10,
            ..OidcConfig::default()
        };
        let verifier = OidcVerifier::new(cfg)
            .unwrap()
            .with_key_fetcher(fetcher)
            .with_clock(Arc::new(move || now));

        let wrong_typ = key.sign(
            "JWT",
            serde_json::json!({
                "iss": TEST_ISSUER, "sub": "u1", "aud": TEST_CLIENT_ID, "exp": 1_700_000_600, "workspace_slug": "acme"
            }),
        );
        assert_eq!(
            verifier
                .verify_access_token(&wrong_typ)
                .await
                .unwrap_err()
                .status,
            StatusCode::UNAUTHORIZED
        );

        let wrong_aud = key.sign(
            "at+jwt",
            serde_json::json!({
                "iss": TEST_ISSUER, "sub": "u1", "aud": "https://other.example.com/api", "exp": 1_700_000_600, "workspace_slug": "acme"
            }),
        );
        assert_eq!(
            verifier
                .verify_access_token(&wrong_aud)
                .await
                .unwrap_err()
                .status,
            StatusCode::UNAUTHORIZED
        );

        let expired = key.sign(
            "at+jwt",
            serde_json::json!({
                "iss": TEST_ISSUER, "sub": "u1", "aud": TEST_CLIENT_ID, "exp": 1_699_999_800, "workspace_slug": "acme"
            }),
        );
        assert_eq!(
            verifier
                .verify_access_token(&expired)
                .await
                .unwrap_err()
                .status,
            StatusCode::UNAUTHORIZED
        );

        let wrong_ws = key.sign(
            "at+jwt",
            serde_json::json!({
                "iss": TEST_ISSUER, "sub": "u1", "aud": TEST_CLIENT_ID, "exp": 1_700_000_600, "workspace_slug": "other"
            }),
        );
        assert_eq!(
            verifier
                .verify_access_token(&wrong_ws)
                .await
                .unwrap_err()
                .status,
            StatusCode::FORBIDDEN
        );
    }

    #[test]
    fn session_cipher_seals_opens_and_rejects_tampering() {
        let cipher = OidcSessionCipher::new(TEST_SECRET).unwrap();
        let session = OidcSession {
            access_token: "eyJ.abc.def".to_string(),
            refresh_token: Some("prt_123".to_string()),
            id_token: None,
            expires_at: 1_700_000_600,
        };
        let sealed = cipher.seal(&session).unwrap();
        assert!(sealed.starts_with("v1."));
        assert_eq!(cipher.open::<OidcSession>(&sealed), Some(session));
        assert_eq!(cipher.open::<OidcSession>(&format!("{sealed}x")), None);

        let other = OidcSessionCipher::new("other-secret-at-least-32-characters-long").unwrap();
        assert_eq!(other.open::<OidcSession>(&sealed), None);
    }

    #[tokio::test]
    async fn bff_login_callback_me_refresh_and_logout_flow() {
        let key = Arc::new(TestSigningKey::generate("kid-bff"));
        let fetcher = Arc::new(StaticKeyFetcher {
            jwks: Mutex::new(vec![key.jwk_json.clone()]),
            fetches: AtomicUsize::new(0),
        });
        let now_secs = Arc::new(std::sync::atomic::AtomicU64::new(1_700_000_000));
        let now_clock = {
            let c = Arc::clone(&now_secs);
            Arc::new(move || SystemTime::UNIX_EPOCH + Duration::from_secs(c.load(Ordering::SeqCst)))
        };

        struct MockTokenClient {
            key: Arc<TestSigningKey>,
            expected_challenge: Mutex<String>,
            expected_nonce: Mutex<String>,
            revoked: Mutex<Vec<String>>,
            now_secs: Arc<std::sync::atomic::AtomicU64>,
        }

        #[async_trait]
        impl OidcTokenClient for MockTokenClient {
            async fn exchange_token(
                &self,
                _url: &str,
                basic_auth: Option<&str>,
                form: &[(String, String)],
            ) -> Result<TokenResponse, String> {
                assert!(basic_auth.unwrap_or("").starts_with("Basic "));
                let map: HashMap<_, _> = form.iter().cloned().collect();
                let now = self.now_secs.load(Ordering::SeqCst) as i64;
                match map.get("grant_type").map(String::as_str) {
                    Some("authorization_code") => {
                        let verifier = map.get("code_verifier").unwrap();
                        assert_eq!(
                            pkce_challenge_s256(verifier),
                            *self.expected_challenge.lock().unwrap()
                        );
                        let access = self.key.sign(
                            "at+jwt",
                            serde_json::json!({
                                "iss": TEST_ISSUER,
                                "sub": "user-42",
                                "aud": TEST_CLIENT_ID,
                                "iat": now,
                                "exp": now + 300,
                                "workspace_id": "ws-acme",
                                "workspace_slug": "acme",
                                "roles": ["Member"],
                                "permissions": ["tenant.data.catalog"],
                                "grant": "grant-42",
                            }),
                        );
                        let id = self.key.sign(
                            "JWT",
                            serde_json::json!({
                                "iss": TEST_ISSUER,
                                "sub": "user-42",
                                "aud": TEST_CLIENT_ID,
                                "iat": now,
                                "exp": now + 300,
                                "nonce": *self.expected_nonce.lock().unwrap(),
                            }),
                        );
                        Ok(TokenResponse {
                            access_token: access,
                            refresh_token: Some("prt_1".to_string()),
                            id_token: Some(id),
                            expires_in: Some(300),
                        })
                    }
                    Some("refresh_token") => {
                        assert_eq!(map.get("refresh_token").map(String::as_str), Some("prt_1"));
                        let access = self.key.sign(
                            "at+jwt",
                            serde_json::json!({
                                "iss": TEST_ISSUER,
                                "sub": "user-42",
                                "aud": TEST_CLIENT_ID,
                                "iat": now,
                                "exp": now + 600,
                                "workspace_id": "ws-acme",
                                "workspace_slug": "acme",
                                "roles": ["Workspace Admin"],
                                "permissions": ["tenant.data.catalog"],
                                "grant": "grant-42",
                            }),
                        );
                        Ok(TokenResponse {
                            access_token: access,
                            refresh_token: Some("prt_2".to_string()),
                            id_token: None,
                            expires_in: Some(600),
                        })
                    }
                    other => Err(format!("unexpected grant_type: {other:?}")),
                }
            }

            async fn revoke_token(
                &self,
                _url: &str,
                _basic_auth: Option<&str>,
                form: &[(String, String)],
            ) -> Result<(), String> {
                if let Some((_, tok)) = form.iter().find(|(k, _)| k == "token") {
                    self.revoked.lock().unwrap().push(tok.clone());
                }
                Ok(())
            }
        }

        let token_client = Arc::new(MockTokenClient {
            key: Arc::clone(&key),
            expected_challenge: Mutex::new(String::new()),
            expected_nonce: Mutex::new(String::new()),
            revoked: Mutex::new(Vec::new()),
            now_secs: Arc::clone(&now_secs),
        });

        let cfg = OidcConfig {
            issuer_url: TEST_ISSUER.to_string(),
            client_id: TEST_CLIENT_ID.to_string(),
            client_secret: Some("pcs_secret_12345".to_string()),
            redirect_uri: Some("https://app.acme.internal/auth/callback".to_string()),
            session_secret: Some(TEST_SECRET.to_string()),
            ..OidcConfig::default()
        };
        let verifier = Arc::new(
            OidcVerifier::new(cfg.clone())
                .unwrap()
                .with_key_fetcher(fetcher)
                .with_clock(now_clock.clone()),
        );
        let bff = OidcBff::new(
            cfg,
            verifier,
            Arc::clone(&token_client) as Arc<dyn OidcTokenClient>,
        )
        .unwrap()
        .with_clock(now_clock);

        // 1. Login
        let (auth_url, tx_set_cookie) = bff.start_login(Some("/prospects")).unwrap();
        let query = auth_url.split_once('?').unwrap().1;
        let mut params = HashMap::new();
        for pair in query.split('&') {
            let (k, v) = pair.split_once('=').unwrap();
            params.insert(k.to_string(), v.to_string());
        }
        *token_client.expected_challenge.lock().unwrap() = params["code_challenge"].clone();
        *token_client.expected_nonce.lock().unwrap() = params["nonce"].clone();
        let state = params["state"].clone();

        // 2. Callback
        let mut cb_headers = HeaderMap::new();
        cb_headers.insert(
            COOKIE,
            http::HeaderValue::from_str(tx_set_cookie.split(';').next().unwrap()).unwrap(),
        );
        let (location, session_set_cookie, _) = bff
            .finish_callback(&cb_headers, "code-xyz", &state)
            .await
            .unwrap();
        assert_eq!(location, "https://app.acme.internal/prospects");

        // 3. Current user + Authenticator from cookie
        let mut ses_headers = HeaderMap::new();
        ses_headers.insert(
            COOKIE,
            http::HeaderValue::from_str(session_set_cookie.split(';').next().unwrap()).unwrap(),
        );
        let (claims, rotated) = bff.current_user(&ses_headers).await.unwrap();
        assert!(rotated.is_none());
        assert_eq!(claims.sub, "user-42");
        assert_eq!(claims.roles, vec!["Member".to_string()]);

        let auth = bff.authenticator();
        let req = http::Request::builder()
            .header(COOKIE, ses_headers.get(COOKIE).unwrap().clone())
            .body(())
            .unwrap();
        let (parts, ()) = req.into_parts();
        let principal = auth.authenticate(&parts).await.unwrap().unwrap();
        assert_eq!(principal.subject, "user-42");
        assert!(principal.permissions.contains(&"Member".to_string()));

        // 4. Advance clock past expiry: current_user auto-refreshes with prt_1 -> prt_2.
        now_secs.store(1_700_000_500, Ordering::SeqCst);
        let (refreshed, rotated_cookie) = bff.current_user(&ses_headers).await.unwrap();
        assert_eq!(refreshed.roles, vec!["Workspace Admin".to_string()]);
        let rotated_cookie = rotated_cookie.expect("rotated session cookie");

        // 5. Logout revokes prt_2.
        let mut ses2_headers = HeaderMap::new();
        ses2_headers.insert(
            COOKIE,
            http::HeaderValue::from_str(rotated_cookie.split(';').next().unwrap()).unwrap(),
        );
        let cleared = bff.logout(&ses2_headers).await;
        assert!(cleared.contains("Max-Age=0"));
        assert_eq!(
            *token_client.revoked.lock().unwrap(),
            vec!["prt_2".to_string()]
        );
    }

    #[cfg(feature = "server")]
    #[tokio::test]
    async fn axum_oidc_router_serves_login_and_me() {
        use axum::body::Body;
        use tower::ServiceExt;

        let key = Arc::new(TestSigningKey::generate("kid-axum"));
        let fetcher = Arc::new(StaticKeyFetcher {
            jwks: Mutex::new(vec![key.jwk_json.clone()]),
            fetches: AtomicUsize::new(0),
        });
        let now = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let cfg = OidcConfig {
            issuer_url: TEST_ISSUER.to_string(),
            client_id: TEST_CLIENT_ID.to_string(),
            redirect_uri: Some("https://app.acme.internal/auth/callback".to_string()),
            session_secret: Some(TEST_SECRET.to_string()),
            ..OidcConfig::default()
        };
        let verifier = Arc::new(
            OidcVerifier::new(cfg.clone())
                .unwrap()
                .with_key_fetcher(fetcher)
                .with_clock(Arc::new(move || now)),
        );

        struct UnusedClient;
        #[async_trait]
        impl OidcTokenClient for UnusedClient {
            async fn exchange_token(
                &self,
                _: &str,
                _: Option<&str>,
                _: &[(String, String)],
            ) -> Result<TokenResponse, String> {
                Err("unused".to_string())
            }
            async fn revoke_token(
                &self,
                _: &str,
                _: Option<&str>,
                _: &[(String, String)],
            ) -> Result<(), String> {
                Ok(())
            }
        }

        let bff = Arc::new(
            OidcBff::new(cfg, verifier, Arc::new(UnusedClient))
                .unwrap()
                .with_clock(Arc::new(move || now)),
        );
        let router = oidc_router(bff);

        let login_res = router
            .clone()
            .oneshot(
                http::Request::builder()
                    .uri("/login?return_to=/deals")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(login_res.status(), StatusCode::FOUND);
        assert!(login_res
            .headers()
            .get(http::header::LOCATION)
            .unwrap()
            .to_str()
            .unwrap()
            .starts_with("https://auth.example.com/oauth/authorize?"));

        let bearer = key.sign(
            "at+jwt",
            serde_json::json!({
                "iss": TEST_ISSUER,
                "sub": "user-77",
                "aud": TEST_CLIENT_ID,
                "iat": 1_700_000_000,
                "exp": 1_700_000_600,
                "workspace_slug": "acme",
                "roles": ["Sales"],
            }),
        );
        let me_res = router
            .oneshot(
                http::Request::builder()
                    .uri("/me")
                    .header("authorization", format!("Bearer {bearer}"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(me_res.status(), StatusCode::OK);
    }
}
