//! Signing a person in at an OpenID Connect issuer and starting a session of
//! the project's own identity service, for a project that keeps the default
//! auth provider: Authorization Code with PKCE `S256`, a state and a nonce,
//! of which the ID token alone is read.

use super::discovery::secure_url;
use super::{
    basic_auth, http_only_cookie, new_login, read_cookie, sanitize_return_to, str_claim, unix_secs,
    Clock, LoginTransaction, OidcClaims, OidcConfig, OidcSessionCipher, OidcTokenClient,
    OidcVerifier, TX_COOKIE_TTL_SECS,
};
#[cfg(feature = "identity")]
use crate::identity::{IssuedSession, Service, StoreError};
use crate::jwt::KeyFetcher;
use crate::ApiError;
use async_trait::async_trait;
use http::{HeaderMap, StatusCode};
use serde::Deserialize;
use serde_json::Value;
use std::collections::BTreeSet;
#[cfg(feature = "identity")]
use std::future::Future;
use std::sync::Arc;
use std::time::SystemTime;

pub const GOOGLE_ISSUER_URL: &str = "https://accounts.google.com";
const GOOGLE_HOST: &str = "accounts.google.com";

const NOT_HERE: &str = "The account may not sign in here";

/// What the sign-in routes need of the project's identity service.
/// [`IdentitySessions`] is one over the built-in user model.
#[async_trait]
pub trait OidcSessions: Send + Sync + 'static {
    /// The id of the user whose login is `login`, `None` when no user who
    /// may sign in has it. Read when the flow has no [`OidcUserResolver`].
    async fn find_user(&self, login: &str) -> Result<Option<String>, ApiError>;

    /// Starts a cookie session for the user and returns the `Set-Cookie`
    /// value of the service's session cookie. A user who is unknown, disabled
    /// or waiting for approval is refused with a 401, 403 or 404.
    async fn start_session(&self, user_id: &str) -> Result<String, ApiError>;
}

/// Decides which user of the project a verified ID token is about.
#[async_trait]
pub trait OidcUserResolver: Send + Sync + 'static {
    /// The user's id, or `None` to refuse them. It may create the user. The
    /// claims have an `email`, which the issuer verified.
    async fn resolve_user(&self, claims: &OidcClaims) -> Result<Option<String>, ApiError>;
}

/// [`OidcSessions`] over the built-in user model's service and the call that
/// issues a session:
///
/// ```text
/// IdentitySessions::new(service, |service, user| async move {
///     service.issue_session(&user, Transport::Cookie).await
/// })
/// ```
#[cfg(feature = "identity")]
pub struct IdentitySessions<F> {
    service: Arc<Service>,
    issue: F,
}

#[cfg(feature = "identity")]
impl<F, Fut> IdentitySessions<F>
where
    F: Fn(Arc<Service>, String) -> Fut + Send + Sync + 'static,
    Fut: Future<Output = Result<IssuedSession, ApiError>> + Send + 'static,
{
    pub fn new(service: Arc<Service>, issue: F) -> Self {
        Self { service, issue }
    }
}

#[cfg(feature = "identity")]
#[async_trait]
impl<F, Fut> OidcSessions for IdentitySessions<F>
where
    F: Fn(Arc<Service>, String) -> Fut + Send + Sync + 'static,
    Fut: Future<Output = Result<IssuedSession, ApiError>> + Send + 'static,
{
    async fn find_user(&self, login: &str) -> Result<Option<String>, ApiError> {
        match self.service.store().find_login(login).await {
            Ok(found) if found.user.disabled || found.user.pending => Ok(None),
            Ok(found) => Ok(Some(found.user.id)),
            Err(StoreError::NotFound | StoreError::InvalidLogin { .. }) => Ok(None),
            Err(StoreError::Busy(_)) => {
                Err(ApiError::service_unavailable("The user could not be read"))
            }
            Err(err) => Err(ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                err.to_string(),
            )),
        }
    }

    async fn start_session(&self, user_id: &str) -> Result<String, ApiError> {
        let issued = (self.issue)(Arc::clone(&self.service), user_id.to_string()).await?;
        let config = self.service.config();
        Ok(config.session_cookie(&issued.token, config.session_ttl()))
    }
}

/// An [`OidcSignInFlow`]'s issuer, and whose accounts it takes.
#[derive(Clone, Debug, Default)]
pub struct OidcSignInConfig {
    pub oidc: OidcConfig,
    /// The domains whose people may sign in. For Google the token's `hd`
    /// claim must be one, since the domain of an address does not say that
    /// its organization manages the account; for another issuer, the domain
    /// of the address must be. With `None`, any account the issuer signs in
    /// goes on to the resolver.
    pub allowed_domains: Option<Vec<String>>,
}

/// [`google_oidc`]'s options.
#[derive(Clone, Debug, Default)]
pub struct GoogleOidc {
    pub client_id: String,
    pub client_secret: String,
    pub redirect_uri: String,
    /// The Google Workspace domains whose people may sign in.
    pub allowed_domains: Option<Vec<String>>,
}

/// Google as an [`OidcSignInFlow`]'s issuer. Google writes its `iss` with the
/// scheme or without. Set `oidc.session_secret` on the result.
pub fn google_oidc(options: GoogleOidc) -> OidcSignInConfig {
    OidcSignInConfig {
        oidc: OidcConfig {
            issuer_url: GOOGLE_ISSUER_URL.to_string(),
            issuer_aliases: vec![GOOGLE_HOST.to_string()],
            discovery: true,
            algorithms: vec!["RS256".to_string()],
            scopes: ["openid", "email", "profile"].map(String::from).to_vec(),
            client_id: options.client_id,
            client_secret: Some(options.client_secret),
            redirect_uri: Some(options.redirect_uri),
            ..OidcConfig::default()
        },
        allowed_domains: options.allowed_domains,
    }
}

fn check_domains(domains: Option<Vec<String>>) -> Result<Option<BTreeSet<String>>, String> {
    let Some(domains) = domains else {
        return Ok(None);
    };
    if domains.is_empty() {
        return Err("oidc: allowed_domains must name a domain, or be None".to_string());
    }
    let checked = domains.iter().map(|domain| {
        let name = domain.trim().to_ascii_lowercase();
        let labels = name.contains('.') && name.split('.').all(|label| !label.is_empty());
        if labels && !name.contains(|c: char| c == '@' || c.is_whitespace()) {
            Ok(name)
        } else {
            Err(format!(
                "oidc: allowed_domains has {domain:?}, which is no domain"
            ))
        }
    });
    checked.collect::<Result<_, _>>().map(Some)
}

/// The domain of an email address, `None` for text that is not one.
fn address_domain(email: &str) -> Option<&str> {
    let (local, domain) = email.split_once('@')?;
    let spaced = email.contains(char::is_whitespace);
    (!local.is_empty() && !domain.is_empty() && !domain.contains('@') && !spaced).then_some(domain)
}

/// The path on this origin a sign-in ends at: [`sanitize_return_to`]'s, of
/// one with no control character.
fn sign_in_path(return_to: &str, fallback: &str) -> String {
    let path = Some(return_to).filter(|path| !path.contains(|c: char| c.is_ascii_control()));
    sanitize_return_to(path, fallback)
}

/// The query of the callback.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct OidcCallback {
    pub code: Option<String>,
    pub state: Option<String>,
    pub error: Option<String>,
}

fn refused(status: StatusCode, code: &str, message: &str) -> ApiError {
    ApiError::new(status, code, message)
}

fn denied(message: &str) -> ApiError {
    refused(StatusCode::FORBIDDEN, "access_denied", message)
}

fn unavailable() -> ApiError {
    ApiError::service_unavailable("The identity provider is unavailable")
}

/// Signs a person in at an issuer and starts a session of the project's own
/// identity service. The issuer's access token is neither read nor kept.
/// `oidc_sign_in_router` serves it as `GET /login` and `GET /callback`.
pub struct OidcSignInFlow {
    config: OidcConfig,
    domains: Option<BTreeSet<String>>,
    google: bool,
    cookie_secure: bool,
    verifier: OidcVerifier,
    cipher: OidcSessionCipher,
    sessions: Arc<dyn OidcSessions>,
    resolver: Option<Arc<dyn OidcUserResolver>>,
    token_client: Arc<dyn OidcTokenClient>,
    clock: Clock,
}

impl OidcSignInFlow {
    /// Without a resolver, the user is the one whose login is the token's
    /// address, and nobody is created. Google, where anyone can have an
    /// account, needs a resolver or `allowed_domains`.
    pub fn new(
        config: OidcSignInConfig,
        sessions: Arc<dyn OidcSessions>,
        resolver: Option<Arc<dyn OidcUserResolver>>,
        token_client: Arc<dyn OidcTokenClient>,
    ) -> Result<Self, String> {
        let OidcSignInConfig {
            oidc: config,
            allowed_domains,
        } = config;
        let secret = config
            .session_secret
            .as_deref()
            .ok_or("oidc: session_secret is required for the sign-in routes")?;
        let cipher = OidcSessionCipher::new(secret)?;
        let redirect_uri = config
            .redirect_uri
            .as_deref()
            .ok_or("oidc: redirect_uri is required for the sign-in routes")?;
        let redirect = secure_url(redirect_uri, "the redirect_uri of the sign-in routes")?;
        let verifier = OidcVerifier::new(config.clone())?;
        let issuer = secure_url(
            verifier.issuer_url(),
            "the issuer_url of the sign-in routes",
        )?;
        let google = issuer
            .host()
            .is_some_and(|host| host.eq_ignore_ascii_case(GOOGLE_HOST));
        let domains = check_domains(allowed_domains)?;
        if google && domains.is_none() && resolver.is_none() {
            return Err("oidc: anyone can have a Google account, so the sign-in routes need allowed_domains or a resolver".to_string());
        }
        Ok(Self {
            domains,
            google,
            cookie_secure: config
                .cookie_secure
                .unwrap_or(redirect.scheme_str() == Some("https")),
            verifier,
            cipher,
            sessions,
            resolver,
            token_client,
            clock: Arc::new(SystemTime::now),
            config,
        })
    }

    /// Fetches the discovery document and the JWKS with `fetcher`.
    #[must_use]
    pub fn with_key_fetcher(mut self, fetcher: Arc<dyn KeyFetcher>) -> Self {
        self.verifier = self.verifier.with_key_fetcher(fetcher);
        self
    }

    #[must_use]
    pub fn with_clock(mut self, clock: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Self {
        self.verifier = self.verifier.with_clock(Arc::clone(&clock));
        self.clock = clock;
        self
    }

    fn tx_cookie_name(&self) -> String {
        format!("{}_tx", self.config.session_cookie_name)
    }

    /// The `Set-Cookie` value that ends a login's transaction, which every
    /// answer of the callback carries.
    pub fn clear_transaction_cookie(&self) -> String {
        http_only_cookie(&self.tx_cookie_name(), "", 0, self.cookie_secure)
    }

    /// Starts a login: the URL of the issuer's sign-in page, and the
    /// `Set-Cookie` value of its transaction.
    pub async fn login(&self, return_to: Option<&str>) -> Result<(String, String), ApiError> {
        let endpoints = self.verifier.endpoints().await.map_err(|_| unavailable())?;
        let failed =
            |message| ApiError::new(StatusCode::INTERNAL_SERVER_ERROR, "internal_error", message);
        let (mut tx, url) = new_login(
            &self.config,
            self.verifier.client_id(),
            &endpoints.authorization_endpoint,
            return_to,
            unix_secs(&self.clock),
        )
        .map_err(failed)?;
        tx.issuer = Some(self.verifier.issuer_url().to_string());
        let sealed = self.cipher.seal(&tx).map_err(failed)?;
        let name = self.tx_cookie_name();
        let cookie = http_only_cookie(&name, &sealed, TX_COOKIE_TTL_SECS, self.cookie_secure);
        Ok((url, cookie))
    }

    /// Completes a login: the path to go on to, and the `Set-Cookie` value of
    /// the session. A state that is missing, stale or another login's is a
    /// 400, an answer of the issuer that does not verify a 401, and a person
    /// who may not sign in a 403 `access_denied`.
    pub async fn callback(
        &self,
        headers: &HeaderMap,
        query: &OidcCallback,
    ) -> Result<(String, String), ApiError> {
        let tx = self.transaction(headers, query.state.as_deref())?;
        let bad = |code, message| refused(StatusCode::BAD_REQUEST, code, message);
        if query.error.is_some() {
            return Err(bad(
                "authorization_failed",
                "The identity provider did not sign the account in",
            ));
        }
        let code = query
            .code
            .as_deref()
            .filter(|code| !code.is_empty())
            .ok_or_else(|| bad("invalid_request", "Missing authorization code"))?;
        let claims = self
            .id_token_claims(code, &tx)
            .await
            .map_err(|err| match err.status {
                StatusCode::SERVICE_UNAVAILABLE => unavailable(),
                StatusCode::FORBIDDEN => denied(&err.message),
                _ => refused(
                    StatusCode::UNAUTHORIZED,
                    "authentication_failed",
                    "The identity provider's answer did not verify",
                ),
            })?;
        let email = self.check_account(&claims)?;
        let cookie = self
            .start_session(&claims, email)
            .await
            .map_err(|err| match err.status {
                StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN | StatusCode::NOT_FOUND => {
                    denied(NOT_HERE)
                }
                _ => err,
            })?;
        let return_to = sign_in_path(&tx.return_to, &self.config.default_return_to);
        Ok((return_to, cookie))
    }

    /// The transaction the request's cookie seals, when `state` is its.
    fn transaction(
        &self,
        headers: &HeaderMap,
        state: Option<&str>,
    ) -> Result<LoginTransaction, ApiError> {
        let bad = |code, message| refused(StatusCode::BAD_REQUEST, code, message);
        let raw = read_cookie(headers, &self.tx_cookie_name());
        let (Some(state), Some(raw)) = (state, raw) else {
            return Err(bad("invalid_request", "Missing authorization state"));
        };
        self.cipher
            .open::<LoginTransaction>(&raw)
            .filter(|tx| {
                tx.state == state
                    && tx.issuer.as_deref() == Some(self.verifier.issuer_url())
                    && unix_secs(&self.clock) <= tx.expires_at
            })
            .ok_or_else(|| bad("invalid_state", "Invalid or expired authorization state"))
    }

    /// Exchanges the code and verifies the ID token it is answered with.
    async fn id_token_claims(
        &self,
        code: &str,
        tx: &LoginTransaction,
    ) -> Result<OidcClaims, ApiError> {
        let token_url = self.verifier.endpoints().await?.token_endpoint;
        let client_id = self.verifier.client_id();
        let field = |name: &str, value: &str| (name.to_string(), value.to_string());
        let mut form = vec![
            field("grant_type", "authorization_code"),
            field("code", code),
            field(
                "redirect_uri",
                self.config.redirect_uri.as_deref().unwrap_or_default(),
            ),
            field("code_verifier", &tx.verifier),
        ];
        let secret = self.config.client_secret.as_deref();
        let basic = secret.map(|secret| basic_auth(client_id, secret));
        if basic.is_none() {
            form.push(field("client_id", client_id));
        }
        let id_token = self
            .token_client
            .exchange_token(&token_url, basic.as_deref(), &form)
            .await
            .ok()
            .and_then(|answer| answer.id_token)
            .ok_or_else(|| ApiError::unauthorized("Token exchange failed"))?;
        self.verifier
            .verify_sign_in_token(&id_token, &tx.nonce)
            .await
    }

    /// The address of an account that may sign in, whoever its user is.
    fn check_account<'a>(&self, claims: &'a OidcClaims) -> Result<&'a str, ApiError> {
        let (email, address_domain) = claims
            .email
            .as_deref()
            .and_then(|email| Some((email, address_domain(email)?)))
            .ok_or_else(|| denied("The account has no email address"))?;
        // The boolean alone, as external_caller reads it.
        if claims.raw.get("email_verified") != Some(&Value::Bool(true)) {
            return Err(denied("The email address of the account is not verified"));
        }
        if let Some(domains) = &self.domains {
            let domain = if self.google {
                str_claim(&claims.raw, "hd")
            } else {
                Some(address_domain.to_string())
            };
            if !domain.is_some_and(|domain| domains.contains(&domain.to_ascii_lowercase())) {
                return Err(denied("The domain of the account is not allowed"));
            }
        }
        Ok(email)
    }

    async fn start_session(&self, claims: &OidcClaims, email: &str) -> Result<String, ApiError> {
        let user = match &self.resolver {
            Some(resolver) => resolver.resolve_user(claims).await?,
            None => self.sessions.find_user(email).await?,
        };
        let user = user
            .filter(|id| !id.is_empty())
            .ok_or_else(|| denied(NOT_HERE))?;
        self.sessions.start_session(&user).await
    }
}

/// Mounts the Axum routes of an [`OidcSignInFlow`]: `GET /login`, which
/// redirects to the issuer, and `GET /callback`, which sets the identity
/// service's session cookie and redirects to the login's `return_to`.
#[cfg(feature = "server")]
pub fn oidc_sign_in_router(flow: Arc<OidcSignInFlow>) -> axum::Router {
    use axum::extract::{Query, State};
    use axum::http::header::{CACHE_CONTROL, LOCATION, SET_COOKIE};
    use axum::http::HeaderValue;
    use axum::response::{IntoResponse, Response};
    use axum::routing::get;
    use axum::{Json, Router};

    #[derive(Deserialize)]
    struct LoginQuery {
        return_to: Option<String>,
        #[serde(rename = "returnTo")]
        return_to_camel: Option<String>,
    }

    /// The path or URL as a header holds it, its other characters encoded.
    fn location(target: &str) -> String {
        target.bytes().fold(String::new(), |mut out, byte| {
            if byte.is_ascii_graphic() {
                out.push(char::from(byte));
            } else {
                out.push_str(&format!("%{byte:02X}"));
            }
            out
        })
    }

    fn answer(result: Result<(String, Vec<String>), ApiError>, clear: Option<String>) -> Response {
        let (mut response, cookies) = match result {
            Ok((target, cookies)) => {
                let mut response = StatusCode::FOUND.into_response();
                if let Ok(value) = HeaderValue::from_str(&location(&target)) {
                    response.headers_mut().insert(LOCATION, value);
                }
                (response, cookies)
            }
            Err(err) => {
                let internal = err.status.is_server_error() && err.code != "service_unavailable";
                let message = if internal {
                    "An unexpected error occurred".to_string()
                } else {
                    err.message
                };
                let body = serde_json::json!({ "error": err.code, "error_description": message });
                ((err.status, Json(body)).into_response(), Vec::new())
            }
        };
        let headers = response.headers_mut();
        headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
        for cookie in clear.into_iter().chain(cookies) {
            if let Ok(value) = HeaderValue::from_str(&cookie) {
                headers.append(SET_COOKIE, value);
            }
        }
        response
    }

    async fn login(
        State(flow): State<Arc<OidcSignInFlow>>,
        Query(query): Query<LoginQuery>,
    ) -> Response {
        let target = query.return_to.or(query.return_to_camel);
        let result = flow.login(target.as_deref()).await;
        answer(result.map(|(url, cookie)| (url, vec![cookie])), None)
    }

    async fn callback(
        State(flow): State<Arc<OidcSignInFlow>>,
        headers: HeaderMap,
        Query(query): Query<OidcCallback>,
    ) -> Response {
        let result = flow.callback(&headers, &query).await;
        let clear = Some(flow.clear_transaction_cookie());
        answer(result.map(|(path, cookie)| (path, vec![cookie])), clear)
    }

    Router::new()
        .route("/login", get(login))
        .route("/callback", get(callback))
        .with_state(flow)
}

#[cfg(test)]
mod tests;
