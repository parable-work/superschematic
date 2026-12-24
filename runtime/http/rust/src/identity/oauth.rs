//! The API's own OAuth 2.1 authorization server (#695), for an API whose
//! `@userSessions({ oauth })` turns it on. Mirrors `oauth.ts` in the
//! TypeScript runtime: PKCE S256 alone, single-use 60 s codes whose replay
//! revokes the grant, rotating refresh tokens whose reuse revokes the grant,
//! CIMD and DCR public clients, RFC 8707 resource binding, and consent /
//! connected-app operations.

use std::collections::HashSet;
use std::fmt;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde::Serialize;
use serde_json::{json, Map, Value};

use crate::access::{AccessLogEntry, AccessLogKind};
use crate::auth::PrincipalKind;
use crate::ApiError;

use super::cimd::{default_metadata_fetcher, is_metadata_document_url, ClientMetadataFetcher};
use super::config::ConfigError;
use super::errors::{
    conflict, forbidden, internal, invalid_permissions, no_oauth, not_found, oauth_session_only,
    store_failure, unauthenticated,
};
use super::json as idjson;
use super::oauth_protocol::{
    audience_holds, authorization_server_metadata, is_allowed_redirect, is_code_challenge,
    is_loopback_redirect, origin_of, path_of, protected_resource_metadata, redirect_host,
    redirect_matches, redirect_with, resource_of, scope_names, scopes_of, verify_code_challenge,
    OAuthAudience, OAuthMetadataOptions, OAUTH_CONSENT_PATH, OFFLINE_ACCESS_SCOPE,
};
use super::oauth_store::{
    NewOAuthRequest, NewOAuthToken, OAuthApproval, OAuthClientKind, OAuthClientRow, OAuthStore,
    OAuthTokenKind, StoredOAuthClient, StoredOAuthGrant, StoredOAuthRequest,
};
use super::permissions::{
    effective_permissions, narrow_permissions, narrow_roles, uncovered, valid_permission,
};
use super::service::{
    IdentityPrincipal, Input, Service, PERMISSION_USERS_READ, PERMISSION_USERS_WRITE,
};
use super::store::StoreError;
use super::time::format_rfc3339;
use super::token::{
    hash_token, is_oauth_refresh_token, new_oauth_access_token, new_oauth_refresh_token, new_token,
    Transport,
};

/// How long a pending authorization request waits for the person, in seconds.
pub const OAUTH_REQUEST_TTL_SECONDS: u64 = 10 * 60;
/// How long an approved authorization code lives, in seconds.
pub const OAUTH_CODE_TTL_SECONDS: u64 = 60;
/// How long a registered client lives unused before a registration prunes it.
pub const OAUTH_CLIENT_UNUSED_SECONDS: u64 = 90 * 24 * 60 * 60;
/// Default access token lifetime: 1 hour.
pub const DEFAULT_OAUTH_ACCESS_TOKEN_TTL_SECONDS: i64 = 60 * 60;
/// Default refresh token lifetime: 30 days.
pub const DEFAULT_OAUTH_REFRESH_TOKEN_TTL_SECONDS: i64 = 30 * 24 * 60 * 60;
/// Default maximum grant lifetime: 365 days.
pub const DEFAULT_OAUTH_GRANT_MAX_TTL_SECONDS: i64 = 365 * 24 * 60 * 60;

const MAX_REGISTERED_REDIRECTS: usize = 10;
const MAX_CLIENT_NAME: usize = 100;
const PRUNE_INTERVAL: Duration = Duration::from_secs(60);
const PRUNE_AGE: Duration = Duration::from_secs(24 * 60 * 60);

/// Which public-client kinds the OAuth authorization server admits.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct OAuthClientsOptions {
    pub metadata_documents: bool,
    pub registration: bool,
}

impl Default for OAuthClientsOptions {
    fn default() -> Self {
        Self {
            metadata_documents: true,
            registration: true,
        }
    }
}

/// The schema's part of the OAuth authorization server, as
/// `@userSessions({ oauth })` declares it.
#[derive(Clone, Default)]
pub struct OAuthOptions {
    pub access_token_ttl_seconds: Option<i64>,
    pub refresh_token_ttl_seconds: Option<i64>,
    pub grant_max_ttl_seconds: Option<i64>,
    pub clients: OAuthClientsOptions,
    /// The project's own consent page, a path from the site's origin or a URL,
    /// which takes `?request=<id>`; the runtime's page when `None`.
    pub consent_path: Option<String>,
    /// The session set's path, under which the consent routes are (`auth` by
    /// default).
    pub sessions_path: Option<String>,
    /// Fetches a client's metadata document; [`default_metadata_fetcher`] when
    /// `None`.
    pub fetch_metadata: Option<Arc<dyn ClientMetadataFetcher>>,
}

impl fmt::Debug for OAuthOptions {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("OAuthOptions")
            .field("access_token_ttl_seconds", &self.access_token_ttl_seconds)
            .field("refresh_token_ttl_seconds", &self.refresh_token_ttl_seconds)
            .field("grant_max_ttl_seconds", &self.grant_max_ttl_seconds)
            .field("clients", &self.clients)
            .field("consent_path", &self.consent_path)
            .field("sessions_path", &self.sessions_path)
            .field(
                "fetch_metadata",
                &self.fetch_metadata.as_ref().map(|_| ".."),
            )
            .finish()
    }
}

impl OAuthOptions {
    #[must_use]
    pub fn with_access_token_ttl_seconds(mut self, seconds: i64) -> Self {
        self.access_token_ttl_seconds = Some(seconds);
        self
    }

    #[must_use]
    pub fn with_refresh_token_ttl_seconds(mut self, seconds: i64) -> Self {
        self.refresh_token_ttl_seconds = Some(seconds);
        self
    }

    #[must_use]
    pub fn with_grant_max_ttl_seconds(mut self, seconds: i64) -> Self {
        self.grant_max_ttl_seconds = Some(seconds);
        self
    }

    #[must_use]
    pub fn with_clients(mut self, metadata_documents: bool, registration: bool) -> Self {
        self.clients = OAuthClientsOptions {
            metadata_documents,
            registration,
        };
        self
    }

    #[must_use]
    pub fn with_consent_path(mut self, path: impl Into<String>) -> Self {
        self.consent_path = Some(path.into());
        self
    }

    #[must_use]
    pub fn with_sessions_path(mut self, path: impl Into<String>) -> Self {
        self.sessions_path = Some(path.into());
        self
    }

    #[must_use]
    pub fn with_fetch_metadata(mut self, fetcher: Arc<dyn ClientMetadataFetcher>) -> Self {
        self.fetch_metadata = Some(fetcher);
        self
    }
}

/// The contract's `OAuthClientInfo`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct OAuthClientInfo {
    pub id: String,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub uri: Option<String>,
    pub redirect_host: String,
    pub loopback_only: bool,
    pub kind: OAuthClientKind,
}

/// The contract's `OAuthRequest`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct OAuthRequestView {
    pub id: String,
    pub client: OAuthClientInfo,
    pub permissions: Vec<String>,
    pub held: Vec<String>,
    pub offline_access: bool,
    pub resource: String,
    pub expires_at: String,
    pub nonce: String,
}

/// The contract's `ApproveOAuthRequestInput`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ApproveOAuthRequestInput {
    pub nonce: String,
    pub permissions: Option<Vec<String>>,
}

/// The contract's `DenyOAuthRequestInput`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct DenyOAuthRequestInput {
    pub nonce: String,
}

impl Input for ApproveOAuthRequestInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let object = idjson::object(value, "the body")?;
        let values = idjson::members(object, &["nonce", "permissions"])?;
        let nonce = values[0]
            .map(|v| idjson::string(v, "nonce"))
            .transpose()?
            .unwrap_or_default();
        let permissions = values[1]
            .map(|v| idjson::strings(v, "permissions"))
            .transpose()?;
        Ok(Self { nonce, permissions })
    }
}

impl Input for DenyOAuthRequestInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let object = idjson::object(value, "the body")?;
        let values = idjson::members(object, &["nonce"])?;
        let nonce = values[0]
            .map(|v| idjson::string(v, "nonce"))
            .transpose()?
            .unwrap_or_default();
        Ok(Self { nonce })
    }
}

/// The contract's `OAuthDecision`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct OAuthDecision {
    pub redirect_to: String,
}

/// The contract's `ConnectedApp`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ConnectedApp {
    pub id: String,
    pub client: OAuthClientInfo,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub permissions: Option<Vec<String>>,
    pub created_at: String,
    pub expires_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_used_at: Option<String>,
}

/// What the authorize endpoint does: redirect the browser, or display an error
/// that must not be redirected to an untrusted `redirect_uri`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AuthorizeOutcome {
    Redirect {
        location: String,
    },
    Error {
        status: u16,
        error: String,
        description: String,
    },
}

/// An answer of the token, registration or revocation endpoint.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthAnswer {
    pub status: u16,
    pub body: Option<Value>,
}

/// An RFC 6749 section 5.2 error.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthError {
    pub status: u16,
    pub error: String,
    pub description: String,
}

impl OAuthError {
    pub fn new(status: u16, error: impl Into<String>, description: impl Into<String>) -> Self {
        Self {
            status,
            error: error.into(),
            description: description.into(),
        }
    }

    pub fn answer(&self) -> OAuthAnswer {
        OAuthAnswer {
            status: self.status,
            body: Some(json!({
                "error": self.error,
                "error_description": self.description,
            })),
        }
    }
}

impl fmt::Display for OAuthError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "oauth: {}: {}", self.error, self.description)
    }
}

impl std::error::Error for OAuthError {}

enum TokenError {
    OAuth(OAuthError),
    Api(ApiError),
}

struct ValidatedAuthorize<'a> {
    state: Option<&'a str>,
    challenge: &'a str,
    scope: Option<&'a str>,
    resource: String,
}

impl From<OAuthError> for TokenError {
    fn from(err: OAuthError) -> Self {
        Self::OAuth(err)
    }
}

impl From<ApiError> for TokenError {
    fn from(err: ApiError) -> Self {
        Self::Api(err)
    }
}

fn invalid_grant(description: impl Into<String>) -> OAuthError {
    OAuthError::new(400, "invalid_grant", description)
}

fn invalid_request(description: impl Into<String>) -> OAuthError {
    OAuthError::new(400, "invalid_request", description)
}

fn oauth_require_session(caller: &IdentityPrincipal) -> Result<(), ApiError> {
    if caller.id.is_empty() {
        return Err(unauthenticated());
    }
    if !caller.api_key_id.is_empty() || !caller.oauth_grant_id.is_empty() {
        return Err(oauth_session_only());
    }
    Ok(())
}

/// Returns `Ok(None)` when absent, `Ok(Some(v))` when present once, or
/// `Err(())` when duplicated.
fn single_param<'a>(params: &'a [(String, String)], name: &str) -> Result<Option<&'a str>, ()> {
    let mut found = None;
    for (k, v) in params {
        if k == name {
            if found.is_some() {
                return Err(());
            }
            found = Some(v.as_str());
        }
    }
    Ok(found)
}

fn all_params<'a>(params: &'a [(String, String)], name: &str) -> Vec<&'a str> {
    params
        .iter()
        .filter(|(k, _)| k == name)
        .map(|(_, v)| v.as_str())
        .collect()
}

fn token_single_param<'a>(
    params: &'a [(String, String)],
    name: &str,
) -> Result<Option<&'a str>, OAuthError> {
    single_param(params, name)
        .map_err(|()| invalid_request(format!("The request names {name} more than once.")))
}

/// The OAuth 2.1 authorization server attached to a [`Service`].
pub struct OAuthServer {
    access_token_ttl_seconds: u64,
    refresh_token_ttl_seconds: u64,
    grant_max_ttl_seconds: u64,
    metadata_documents: bool,
    registration: bool,
    consent_path: Option<String>,
    sign_in_path: Option<String>,
    sessions_path: String,
    fetch_metadata: Arc<dyn ClientMetadataFetcher>,
    pruned_at: Mutex<Option<SystemTime>>,
}

/// Whether `path` is a path on the API's own origin: one leading slash, not
/// two, then path characters, with no scheme, host, backslash, query or
/// fragment (`ir.ValidOAuthSignInPath`).
fn valid_sign_in_path(path: &str) -> bool {
    path.starts_with('/')
        && !path.starts_with("//")
        && path
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._~%!$&'()*+,;=:@/-".contains(&b))
}

/// How the runtime's consent page signs a person in for a service without
/// passwords ([`OAuthServer::consent_sign_in`]).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ConsentSignIn {
    /// The path on this origin that signs a person in, or `None` when the
    /// API names none.
    pub path: Option<String>,
    /// The consent page's path on this origin, up to the request's id.
    pub return_to: String,
}

impl fmt::Debug for OAuthServer {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("OAuthServer")
            .field("access_token_ttl_seconds", &self.access_token_ttl_seconds)
            .field("refresh_token_ttl_seconds", &self.refresh_token_ttl_seconds)
            .field("grant_max_ttl_seconds", &self.grant_max_ttl_seconds)
            .field("metadata_documents", &self.metadata_documents)
            .field("registration", &self.registration)
            .field("consent_path", &self.consent_path)
            .field("sign_in_path", &self.sign_in_path)
            .field("sessions_path", &self.sessions_path)
            .finish_non_exhaustive()
    }
}

impl OAuthServer {
    /// Builds and validates an OAuth authorization server from `options`.
    pub fn new(options: OAuthOptions) -> Result<Self, ConfigError> {
        let access = options
            .access_token_ttl_seconds
            .unwrap_or(DEFAULT_OAUTH_ACCESS_TOKEN_TTL_SECONDS);
        let refresh = options
            .refresh_token_ttl_seconds
            .unwrap_or(DEFAULT_OAUTH_REFRESH_TOKEN_TTL_SECONDS);
        let grant = options
            .grant_max_ttl_seconds
            .unwrap_or(DEFAULT_OAUTH_GRANT_MAX_TTL_SECONDS);
        for (name, value) in [
            ("accessTokenTtlSeconds", access),
            ("refreshTokenTtlSeconds", refresh),
            ("grantMaxTtlSeconds", grant),
        ] {
            if value < 1 {
                return Err(ConfigError(format!(
                    "oauth: {name} must be a positive whole number of seconds"
                )));
            }
        }
        if access >= refresh {
            return Err(ConfigError(
                "oauth: an access token's lifetime must be shorter than a refresh token's"
                    .to_owned(),
            ));
        }
        if refresh > grant {
            return Err(ConfigError(
                "oauth: a refresh token's lifetime must be no longer than a grant's".to_owned(),
            ));
        }
        if !options.clients.metadata_documents && !options.clients.registration {
            return Err(ConfigError(
                "oauth: clients turns off both kinds of client".to_owned(),
            ));
        }
        let sessions_path = options
            .sessions_path
            .as_deref()
            .unwrap_or("auth")
            .trim_matches('/')
            .to_owned();
        Ok(Self {
            access_token_ttl_seconds: u64::try_from(access).unwrap_or(1),
            refresh_token_ttl_seconds: u64::try_from(refresh).unwrap_or(1),
            grant_max_ttl_seconds: u64::try_from(grant).unwrap_or(1),
            metadata_documents: options.clients.metadata_documents,
            registration: options.clients.registration,
            consent_path: options.consent_path,
            sign_in_path: None,
            sessions_path,
            fetch_metadata: options
                .fetch_metadata
                .unwrap_or_else(default_metadata_fetcher),
            pruned_at: Mutex::new(None),
        })
    }

    /// The server with the path that signs a person in
    /// (`Service::with_oauth_sign_in_path`).
    pub(crate) fn with_sign_in_path(mut self, path: String) -> Result<Self, ConfigError> {
        if !valid_sign_in_path(&path) {
            return Err(ConfigError(format!(
                "oauth: signInPath {path:?} must be a path on the API's own origin: one leading /, then path characters"
            )));
        }
        self.sign_in_path = Some(path);
        Ok(self)
    }

    pub fn access_token_ttl_seconds(&self) -> u64 {
        self.access_token_ttl_seconds
    }

    pub fn refresh_token_ttl_seconds(&self) -> u64 {
        self.refresh_token_ttl_seconds
    }

    pub fn grant_max_ttl_seconds(&self) -> u64 {
        self.grant_max_ttl_seconds
    }

    pub fn metadata_documents(&self) -> bool {
        self.metadata_documents
    }

    pub fn registration(&self) -> bool {
        self.registration
    }

    pub fn consent_path(&self) -> Option<&str> {
        self.consent_path.as_deref()
    }

    /// The path that signs a person in for a service without passwords
    /// (`Service::with_oauth_sign_in_path`).
    pub fn sign_in_path(&self) -> Option<&str> {
        self.sign_in_path.as_deref()
    }

    pub fn sessions_path(&self) -> &str {
        &self.sessions_path
    }

    fn store(service: &Service) -> Result<&dyn OAuthStore, ApiError> {
        service.store().oauth().ok_or_else(no_oauth)
    }

    /// What the discovery documents say for the API's public base.
    pub fn metadata_options(&self, service: &Service, base: &str) -> OAuthMetadataOptions {
        OAuthMetadataOptions {
            base: base.to_owned(),
            scopes: service.route_permissions(),
            metadata_documents: self.metadata_documents,
            registration: self.registration,
        }
    }

    pub fn protected_resource_metadata(&self, service: &Service, base: &str) -> Value {
        protected_resource_metadata(&self.metadata_options(service, base))
    }

    pub fn authorization_server_metadata(&self, service: &Service, base: &str) -> Value {
        authorization_server_metadata(&self.metadata_options(service, base))
    }

    fn permission_names(&self, service: &Service) -> Vec<String> {
        scopes_of(&service.route_permissions())
            .into_iter()
            .filter(|s| s != OFFLINE_ACCESS_SCOPE)
            .collect()
    }

    fn client_info(client: &StoredOAuthClient, redirect: Option<&str>) -> OAuthClientInfo {
        let shown = redirect
            .or_else(|| client.redirect_uris.first().map(String::as_str))
            .unwrap_or_default();
        let loopback_only = match redirect {
            Some(uri) => is_loopback_redirect(uri),
            None => {
                !client.redirect_uris.is_empty()
                    && client
                        .redirect_uris
                        .iter()
                        .all(|uri| is_loopback_redirect(uri))
            }
        };
        OAuthClientInfo {
            id: client.client_id.clone(),
            name: client.name.clone(),
            uri: client.uri.clone(),
            redirect_host: redirect_host(shown),
            loopback_only,
            kind: client.kind,
        }
    }

    async fn resolve_client(
        &self,
        service: &Service,
        client_id: &str,
    ) -> Result<Option<StoredOAuthClient>, ApiError> {
        let store = Self::store(service)?;
        let cached = match store.find_client(client_id).await {
            Ok(client) => Some(client),
            Err(StoreError::NotFound) => None,
            Err(err) => return Err(store_failure(err)),
        };
        if !is_metadata_document_url(client_id) {
            return Ok(
                cached.filter(|c| c.kind == OAuthClientKind::Registered && self.registration)
            );
        }
        if !self.metadata_documents {
            return Ok(None);
        }
        let now = service.now_time();
        if let Some(ref c) = cached {
            if c.kind == OAuthClientKind::MetadataDocument
                && c.fresh_until.is_some_and(|fresh| now < fresh)
            {
                return Ok(cached);
            }
        }
        let metadata = match self.fetch_metadata.fetch(client_id).await {
            Ok(meta) => meta,
            Err(_) => return Ok(None),
        };
        let saved = store
            .save_metadata_client(&OAuthClientRow {
                client_id: client_id.to_owned(),
                kind: OAuthClientKind::MetadataDocument,
                name: metadata.name,
                uri: metadata.uri,
                redirect_uris: metadata.redirect_uris,
                at: now,
                fresh_until: Some(now + Duration::from_secs(metadata.ttl_seconds)),
            })
            .await
            .map_err(store_failure)?;
        Ok(Some(saved))
    }

    /// Starts an authorization request: validates parameters, stores the
    /// pending request, and returns either a redirect (to consent or with an
    /// error) or an HTML error outcome when `client_id` or `redirect_uri`
    /// cannot be trusted.
    pub async fn authorize(
        &self,
        service: &Service,
        params: &[(String, String)],
        base: &str,
    ) -> Result<AuthorizeOutcome, ApiError> {
        let client_id = match single_param(params, "client_id") {
            Ok(Some(id)) if !id.is_empty() => id,
            _ => {
                return Ok(AuthorizeOutcome::Error {
                    status: 400,
                    error: "invalid_request".to_owned(),
                    description: "The request names no client_id.".to_owned(),
                });
            }
        };
        let Some(client) = self.resolve_client(service, client_id).await? else {
            return Ok(AuthorizeOutcome::Error {
                status: 400,
                error: "invalid_client".to_owned(),
                description: "The client is not one this server admits: its metadata document could not be read, or it is not registered.".to_owned(),
            });
        };
        let redirect_uri = match single_param(params, "redirect_uri") {
            Ok(Some(uri)) if redirect_matches(&client.redirect_uris, uri) => uri,
            _ => {
                return Ok(AuthorizeOutcome::Error {
                    status: 400,
                    error: "invalid_request".to_owned(),
                    description: "The redirect_uri is not one of the client's.".to_owned(),
                });
            }
        };
        let valid = match self.validate_authorize_params(service, params, redirect_uri, base) {
            Ok(valid) => valid,
            Err(outcome) => return Ok(outcome),
        };
        let now = service.now_time();
        self.prune_ended(service, now).await?;
        let store = Self::store(service)?;
        store
            .touch_client(&client.id, now)
            .await
            .map_err(store_failure)?;
        let nonce = new_token().map_err(|err| internal(&err))?;
        let request = store
            .create_request(&NewOAuthRequest {
                client_id: client.id,
                redirect_uri: redirect_uri.to_owned(),
                code_challenge: valid.challenge.to_owned(),
                state: valid.state.map(str::to_owned),
                scope: valid.scope.map(str::to_owned),
                resource: valid.resource,
                nonce,
                created_at: now,
                expires_at: now + Duration::from_secs(OAUTH_REQUEST_TTL_SECONDS),
            })
            .await
            .map_err(store_failure)?;
        Ok(AuthorizeOutcome::Redirect {
            location: self.consent_url(base, &request.id),
        })
    }

    fn validate_authorize_params<'a>(
        &self,
        service: &Service,
        params: &'a [(String, String)],
        redirect_uri: &str,
        base: &str,
    ) -> Result<ValidatedAuthorize<'a>, AuthorizeOutcome> {
        let state_res = single_param(params, "state");
        let state = state_res.ok().flatten();
        let back = |error: &str, description: &str| AuthorizeOutcome::Redirect {
            location: redirect_with(
                redirect_uri,
                &[
                    ("error", Some(error)),
                    ("error_description", Some(description)),
                    ("state", state),
                    ("iss", Some(base)),
                ],
            ),
        };
        if state_res.is_err() {
            return Err(back(
                "invalid_request",
                "The request names state more than once.",
            ));
        }
        if single_param(params, "response_type") != Ok(Some("code")) {
            return Err(back(
                "unsupported_response_type",
                "The server answers response_type code alone.",
            ));
        }
        let challenge = match single_param(params, "code_challenge") {
            Ok(Some(c)) if is_code_challenge(c) => c,
            _ => {
                return Err(back(
                    "invalid_request",
                    "The request needs a PKCE code_challenge.",
                ));
            }
        };
        if single_param(params, "code_challenge_method") != Ok(Some("S256")) {
            return Err(back(
                "invalid_request",
                "The server takes code_challenge_method S256 alone.",
            ));
        }
        let resource = resource_of(base);
        let named = all_params(params, "resource");
        if named.len() > 1 || (named.len() == 1 && named[0] != resource) {
            return Err(back(
                "invalid_target",
                &format!("The server's resource is {resource}."),
            ));
        }
        let scope = match single_param(params, "scope") {
            Ok(s) => s,
            Err(()) => {
                return Err(back(
                    "invalid_scope",
                    "The request names scope more than once.",
                ));
            }
        };
        if let Some(s) = scope {
            let known: HashSet<String> = self
                .permission_names(service)
                .into_iter()
                .chain(std::iter::once(OFFLINE_ACCESS_SCOPE.to_owned()))
                .collect();
            let valid =
                scope_names(s).is_some_and(|names| names.iter().all(|name| known.contains(name)));
            if !valid {
                return Err(back(
                    "invalid_scope",
                    "The scope names a permission this API does not have.",
                ));
            }
        }
        Ok(ValidatedAuthorize {
            state,
            challenge,
            scope,
            resource,
        })
    }

    async fn prune_ended(&self, service: &Service, now: SystemTime) -> Result<(), ApiError> {
        let should_prune = {
            let mut guard = self
                .pruned_at
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            let due = guard.is_none_or(|prev| {
                now.duration_since(prev).unwrap_or(Duration::ZERO) >= PRUNE_INTERVAL
            });
            if due {
                *guard = Some(now);
            }
            due
        };
        if !should_prune {
            return Ok(());
        }
        let cutoff = now.checked_sub(PRUNE_AGE).unwrap_or(UNIX_EPOCH);
        Self::store(service)?
            .prune_ended(cutoff)
            .await
            .map_err(store_failure)
    }

    /// How the runtime's consent page, at `base`, signs in a browser with no
    /// session: `None` for its own form, which posts to `login`; otherwise
    /// at the sign-in path, or by itself when there is none, and then comes
    /// back to `return_to`, the page's path on this origin with an empty
    /// request.
    pub fn consent_sign_in(&self, service: &Service, base: &str) -> Option<ConsentSignIn> {
        if service.passwords() {
            return None;
        }
        // One leading slash, so the path is never read as another host's.
        let page = format!("{}{OAUTH_CONSENT_PATH}", path_of(base));
        Some(ConsentSignIn {
            path: self.sign_in_path.clone(),
            return_to: format!("/{}?request=", page.trim_start_matches('/')),
        })
    }

    /// Where the browser consents to `id`: the project's page or the runtime's.
    pub fn consent_url(&self, base: &str, id: &str) -> String {
        let target = match &self.consent_path {
            None => format!("{base}{OAUTH_CONSENT_PATH}"),
            Some(page) if page.starts_with("http://") || page.starts_with("https://") => {
                page.clone()
            }
            Some(page) => {
                let origin = origin_of(base);
                if page.starts_with('/') {
                    format!("{origin}{page}")
                } else {
                    format!("{origin}/{page}")
                }
            }
        };
        redirect_with(&target, &[("request", Some(id))])
    }

    fn asked_permissions(request: &StoredOAuthRequest) -> Option<Vec<String>> {
        let scope = request.scope.as_deref()?;
        Some(
            scope_names(scope)
                .unwrap_or_default()
                .into_iter()
                .filter(|name| name != OFFLINE_ACCESS_SCOPE)
                .collect(),
        )
    }

    async fn pending(&self, service: &Service, id: &str) -> Result<StoredOAuthRequest, ApiError> {
        let request = match Self::store(service)?.get_request(id).await {
            Ok(req) => req,
            Err(StoreError::NotFound) => return Err(not_found("OAuth request")),
            Err(err) => return Err(store_failure(err)),
        };
        if request.approved || service.now_time() >= request.expires_at {
            return Err(not_found("OAuth request"));
        }
        Ok(request)
    }

    /// What a pending request asks for, as the consent page shows it.
    pub async fn get_request(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<OAuthRequestView, ApiError> {
        oauth_require_session(caller)?;
        let request = self.pending(service, id).await?;
        let client = Self::store(service)?
            .get_client(&request.client_id)
            .await
            .map_err(store_failure)?;
        let asked =
            Self::asked_permissions(&request).unwrap_or_else(|| self.permission_names(service));
        let held = narrow_permissions(&caller.permissions, &asked);
        let offline_access = request.scope.as_deref().is_none_or(|scope| {
            scope_names(scope)
                .unwrap_or_default()
                .iter()
                .any(|s| s == OFFLINE_ACCESS_SCOPE)
        });
        Ok(OAuthRequestView {
            id: request.id,
            client: Self::client_info(&client, Some(&request.redirect_uri)),
            permissions: asked,
            held,
            offline_access,
            resource: request.resource,
            expires_at: format_rfc3339(request.expires_at),
            nonce: request.nonce,
        })
    }

    fn check_nonce(request: &StoredOAuthRequest, nonce: &str) -> Result<(), ApiError> {
        if nonce.is_empty() || nonce != request.nonce {
            return Err(conflict("The nonce is not the request's"));
        }
        Ok(())
    }

    fn resolve_approved_permissions(
        caller: &IdentityPrincipal,
        asked: Option<&[String]>,
        given: Option<&[String]>,
    ) -> Result<Option<Vec<String>>, ApiError> {
        let Some(given) = given else {
            return Ok(asked.map(|a| narrow_permissions(&caller.permissions, a)));
        };
        let refused: Vec<String> = given
            .iter()
            .filter(|p| !valid_permission(p))
            .cloned()
            .collect();
        if !refused.is_empty() {
            return Err(invalid_permissions(refused));
        }
        let not_asked: Vec<String> = match asked {
            None => Vec::new(),
            Some(asked_list) => given
                .iter()
                .filter(|p| !asked_list.iter().any(|a| a == *p))
                .cloned()
                .collect(),
        };
        let not_held = uncovered(&caller.permissions, given);
        if !not_asked.is_empty() || !not_held.is_empty() {
            let mut seen = HashSet::new();
            let mut bad = Vec::new();
            for p in not_asked.into_iter().chain(not_held) {
                if seen.insert(p.clone()) {
                    bad.push(p);
                }
            }
            return Err(ApiError::forbidden(
                "A grant gives only permissions its request asks for and its user holds",
            )
            .with_details(json!({ "permissions": bad })));
        }
        let mut seen = HashSet::new();
        let deduped = given
            .iter()
            .filter(|p| seen.insert(p.as_str()))
            .cloned()
            .collect();
        Ok(Some(deduped))
    }

    /// Approves a pending request, creating the grant and single-use code.
    pub async fn approve(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        id: &str,
        input: &ApproveOAuthRequestInput,
        base: &str,
    ) -> Result<OAuthDecision, ApiError> {
        oauth_require_session(caller)?;
        let request = self.pending(service, id).await?;
        Self::check_nonce(&request, &input.nonce)?;
        let asked = Self::asked_permissions(&request);
        let permissions = Self::resolve_approved_permissions(
            caller,
            asked.as_deref(),
            input.permissions.as_deref(),
        )?;
        let code = new_token().map_err(|err| internal(&err))?;
        let now = service.now_time();
        let grant = match Self::store(service)?
            .approve_request(
                id,
                &OAuthApproval {
                    user_id: caller.id.clone(),
                    permissions,
                    created_at: now,
                    grant_expires_at: now + Duration::from_secs(self.grant_max_ttl_seconds),
                    code_hash: hash_token(&code),
                    code_expires_at: now + Duration::from_secs(OAUTH_CODE_TTL_SECONDS),
                },
                now,
            )
            .await
        {
            Ok(grant) => grant,
            Err(StoreError::NotFound) => return Err(not_found("OAuth request")),
            Err(err) => return Err(store_failure(err)),
        };
        self.record_log(
            service,
            AccessLogKind::OAuthGrant,
            Some(caller.id.clone()),
            grant.id,
            "approveOAuthRequest",
        )
        .await?;
        Ok(OAuthDecision {
            redirect_to: redirect_with(
                &request.redirect_uri,
                &[
                    ("code", Some(&code)),
                    ("state", request.state.as_deref()),
                    ("iss", Some(base)),
                ],
            ),
        })
    }

    /// Denies a pending request and returns the client redirect with `access_denied`.
    pub async fn deny(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        id: &str,
        input: &DenyOAuthRequestInput,
        base: &str,
    ) -> Result<OAuthDecision, ApiError> {
        oauth_require_session(caller)?;
        let request = self.pending(service, id).await?;
        Self::check_nonce(&request, &input.nonce)?;
        match Self::store(service)?.delete_request(id).await {
            Ok(()) => {}
            Err(StoreError::NotFound) => return Err(not_found("OAuth request")),
            Err(err) => return Err(store_failure(err)),
        }
        Ok(OAuthDecision {
            redirect_to: redirect_with(
                &request.redirect_uri,
                &[
                    ("error", Some("access_denied")),
                    ("error_description", Some("The person denied the request.")),
                    ("state", request.state.as_deref()),
                    ("iss", Some(base)),
                ],
            ),
        })
    }

    fn scope_of(&self, service: &Service, grant: &StoredOAuthGrant) -> String {
        let mut names = grant
            .permissions
            .clone()
            .unwrap_or_else(|| self.permission_names(service));
        names.push(OFFLINE_ACCESS_SCOPE.to_owned());
        names.join(" ")
    }

    async fn issue_tokens(
        &self,
        service: &Service,
        grant: &StoredOAuthGrant,
    ) -> Result<OAuthAnswer, ApiError> {
        let now = service.now_time();
        let store = Self::store(service)?;
        store
            .touch_client(&grant.client_id, now)
            .await
            .map_err(store_failure)?;
        let access = new_oauth_access_token().map_err(|err| internal(&err))?;
        let refresh = new_oauth_refresh_token().map_err(|err| internal(&err))?;
        let refresh_ends =
            (now + Duration::from_secs(self.refresh_token_ttl_seconds)).min(grant.expires_at);
        let access_ends =
            (now + Duration::from_secs(self.access_token_ttl_seconds)).min(grant.expires_at);
        store
            .create_tokens(
                &grant.id,
                &[
                    NewOAuthToken {
                        kind: OAuthTokenKind::Access,
                        token_hash: hash_token(&access),
                        created_at: now,
                        expires_at: access_ends,
                    },
                    NewOAuthToken {
                        kind: OAuthTokenKind::Refresh,
                        token_hash: hash_token(&refresh),
                        created_at: now,
                        expires_at: refresh_ends,
                    },
                ],
            )
            .await
            .map_err(store_failure)?;
        let expires_in = access_ends
            .duration_since(now)
            .map_or(0, |d| d.as_secs())
            .max(1);
        Ok(OAuthAnswer {
            status: 200,
            body: Some(json!({
                "access_token": access,
                "token_type": "Bearer",
                "expires_in": expires_in,
                "refresh_token": refresh,
                "scope": self.scope_of(service, grant),
            })),
        })
    }

    async fn live_grant(
        &self,
        service: &Service,
        grant_id: Option<&str>,
    ) -> Result<StoredOAuthGrant, TokenError> {
        let Some(grant_id) = grant_id else {
            return Err(invalid_grant("The code has no grant.").into());
        };
        let grant = match Self::store(service)?.get_grant(grant_id).await {
            Ok(g) => g,
            Err(StoreError::NotFound) => return Err(invalid_grant("The grant is gone.").into()),
            Err(err) => return Err(store_failure(err).into()),
        };
        if grant.revoked_at.is_some() {
            return Err(invalid_grant("The grant is revoked.").into());
        }
        if service.now_time() >= grant.expires_at {
            return Err(invalid_grant("The grant has ended.").into());
        }
        Ok(grant)
    }

    /// The token endpoint: `authorization_code` (with PKCE S256) and
    /// `refresh_token` (with rotation and reuse revocation).
    pub async fn token(
        &self,
        service: &Service,
        params: &[(String, String)],
    ) -> Result<OAuthAnswer, ApiError> {
        match self.token_inner(service, params).await {
            Ok(answer) => Ok(answer),
            Err(TokenError::OAuth(err)) => Ok(err.answer()),
            Err(TokenError::Api(err)) => Err(err),
        }
    }

    async fn token_inner(
        &self,
        service: &Service,
        params: &[(String, String)],
    ) -> Result<OAuthAnswer, TokenError> {
        let grant_type = token_single_param(params, "grant_type")?;
        let client_id = token_single_param(params, "client_id")?;
        if params.iter().any(|(k, _)| k == "client_secret") {
            return Err(OAuthError::new(
                401,
                "invalid_client",
                "The server admits public clients alone, which hold no secret.",
            )
            .into());
        }
        match grant_type {
            Some("authorization_code") => {
                let code = token_single_param(params, "code")?;
                let verifier = token_single_param(params, "code_verifier")?;
                let redirect_uri = token_single_param(params, "redirect_uri")?;
                let resources = all_params(params, "resource");
                self.redeem(service, code, verifier, redirect_uri, client_id, &resources)
                    .await
            }
            Some("refresh_token") => {
                let refresh = token_single_param(params, "refresh_token")?;
                self.refresh(service, refresh, client_id).await
            }
            None => Err(invalid_request("The request names no grant_type.").into()),
            Some(_) => Err(OAuthError::new(
                400,
                "unsupported_grant_type",
                "The server takes authorization_code and refresh_token.",
            )
            .into()),
        }
    }

    async fn redeem(
        &self,
        service: &Service,
        code: Option<&str>,
        verifier: Option<&str>,
        redirect_uri: Option<&str>,
        client_id: Option<&str>,
        resources: &[&str],
    ) -> Result<OAuthAnswer, TokenError> {
        let (Some(code), Some(verifier), Some(redirect_uri), Some(client_id)) = (
            code.filter(|s| !s.is_empty()),
            verifier.filter(|s| !s.is_empty()),
            redirect_uri.filter(|s| !s.is_empty()),
            client_id.filter(|s| !s.is_empty()),
        ) else {
            return Err(invalid_request(
                "The request needs code, code_verifier, redirect_uri and client_id.",
            )
            .into());
        };
        let now = service.now_time();
        let code_hash = hash_token(code);
        let store = Self::store(service)?;
        let request = match store.find_code(&code_hash).await {
            Ok(req) => req,
            Err(StoreError::NotFound) => {
                return Err(invalid_grant("The code is not one this server made.").into())
            }
            Err(err) => return Err(store_failure(err).into()),
        };
        if request.used_at.is_some() {
            return Err(self.replay_code(service, &request, now).await?);
        }
        if now >= request.expires_at {
            return Err(invalid_grant("The code has ended.").into());
        }
        let client = store
            .get_client(&request.client_id)
            .await
            .map_err(store_failure)?;
        if client.client_id != client_id {
            return Err(invalid_grant("The code is another client's.").into());
        }
        if redirect_uri != request.redirect_uri {
            return Err(
                invalid_grant("The redirect_uri is not the authorization request's.").into(),
            );
        }
        if !verify_code_challenge(verifier, &request.code_challenge) {
            return Err(
                invalid_grant("The code_verifier does not answer the code_challenge.").into(),
            );
        }
        if resources.len() > 1 || (resources.len() == 1 && resources[0] != request.resource) {
            return Err(OAuthError::new(
                400,
                "invalid_target",
                format!("The code is for {}.", request.resource),
            )
            .into());
        }
        let redeemed = match store.redeem_code(&code_hash, now).await {
            Ok(r) => r,
            Err(StoreError::NotFound) => {
                return Err(invalid_grant("The code is not one this server made.").into())
            }
            Err(err) => return Err(store_failure(err).into()),
        };
        if redeemed.replay {
            return Err(self.replay_code(service, &request, now).await?);
        }
        let grant = self
            .live_grant(service, request.grant_id.as_deref())
            .await?;
        Ok(self.issue_tokens(service, &grant).await?)
    }

    async fn replay_code(
        &self,
        service: &Service,
        request: &StoredOAuthRequest,
        now: SystemTime,
    ) -> Result<TokenError, ApiError> {
        if let Some(grant_id) = &request.grant_id {
            self.revoke_grant_row(
                service,
                grant_id,
                request.user_id.as_deref(),
                now,
                "redeemCode",
            )
            .await?;
        }
        Ok(invalid_grant("The code was redeemed already; its grant is revoked.").into())
    }

    async fn refresh(
        &self,
        service: &Service,
        token: Option<&str>,
        client_id: Option<&str>,
    ) -> Result<OAuthAnswer, TokenError> {
        let (Some(token), Some(client_id)) = (
            token.filter(|s| !s.is_empty()),
            client_id.filter(|s| !s.is_empty()),
        ) else {
            return Err(invalid_request("The request needs refresh_token and client_id.").into());
        };
        if !is_oauth_refresh_token(token.as_bytes()) {
            return Err(invalid_grant("The refresh token is not one this server made.").into());
        }
        let now = service.now_time();
        let store = Self::store(service)?;
        let record = match store.find_token(&hash_token(token)).await {
            Ok(rec) => rec,
            Err(StoreError::NotFound) => {
                return Err(invalid_grant("The refresh token is not one this server made.").into())
            }
            Err(err) => return Err(store_failure(err).into()),
        };
        let row = &record.token;
        let grant = &record.grant;
        let user = &record.user;
        if row.kind != OAuthTokenKind::Refresh {
            return Err(invalid_grant("The token is not a refresh token.").into());
        }
        let client = store
            .get_client(&grant.client_id)
            .await
            .map_err(store_failure)?;
        if client.client_id != client_id {
            return Err(invalid_grant("The refresh token is another client's.").into());
        }
        if row.used_at.is_some() {
            self.revoke_grant_row(
                service,
                &grant.id,
                Some(grant.user_id.as_str()),
                now,
                "refreshToken",
            )
            .await?;
            return Err(
                invalid_grant("The refresh token was used already; its grant is revoked.").into(),
            );
        }
        if row.revoked_at.is_some() {
            return Err(invalid_grant("The refresh token is revoked.").into());
        }
        if now >= row.expires_at {
            return Err(invalid_grant("The refresh token has ended.").into());
        }
        if user.disabled || user.pending {
            return Err(invalid_grant("The grant's user cannot sign in.").into());
        }
        let live = self.live_grant(service, Some(grant.id.as_str())).await?;
        let marked = store
            .use_refresh_token(&row.id, now)
            .await
            .map_err(store_failure)?;
        if !marked {
            self.revoke_grant_row(
                service,
                &grant.id,
                Some(grant.user_id.as_str()),
                now,
                "refreshToken",
            )
            .await?;
            return Err(
                invalid_grant("The refresh token was used already; its grant is revoked.").into(),
            );
        }
        Ok(self.issue_tokens(service, &live).await?)
    }

    async fn revoke_grant_row(
        &self,
        service: &Service,
        grant_id: &str,
        user_id: Option<&str>,
        at: SystemTime,
        operation: &str,
    ) -> Result<(), ApiError> {
        Self::store(service)?
            .revoke_grant(grant_id, at, None)
            .await
            .map_err(store_failure)?;
        self.record_log(
            service,
            AccessLogKind::OAuthRevoke,
            user_id.map(str::to_owned),
            grant_id.to_owned(),
            operation,
        )
        .await
    }

    async fn record_log(
        &self,
        service: &Service,
        kind: AccessLogKind,
        principal: Option<String>,
        credential: String,
        operation: &str,
    ) -> Result<(), ApiError> {
        let Some(log) = service.access_log() else {
            return Ok(());
        };
        let principal_kind = principal.as_ref().map(|_| PrincipalKind::User);
        log.record(AccessLogEntry {
            kind,
            principal,
            principal_kind,
            acting_for: None,
            credential: Some(credential),
            operation: Some(operation.to_owned()),
            target_type: None,
            target_id: None,
            field: None,
        })
        .await
    }

    /// Revocation endpoint (RFC 7009).
    pub async fn revoke(
        &self,
        service: &Service,
        params: &[(String, String)],
    ) -> Result<OAuthAnswer, ApiError> {
        let token = params
            .iter()
            .find(|(k, _)| k == "token")
            .map(|(_, v)| v.as_str());
        let Some(token) = token.filter(|s| !s.is_empty()) else {
            return Ok(invalid_request("The request names no token.").answer());
        };
        let client_id = params
            .iter()
            .find(|(k, _)| k == "client_id")
            .map(|(_, v)| v.as_str());
        let store = Self::store(service)?;
        let record = match store.find_token(&hash_token(token)).await {
            Ok(rec) => rec,
            Err(StoreError::NotFound) => {
                return Ok(OAuthAnswer {
                    status: 200,
                    body: None,
                });
            }
            Err(err) => return Err(store_failure(err)),
        };
        if let Some(cid) = client_id {
            let client = store
                .get_client(&record.grant.client_id)
                .await
                .map_err(store_failure)?;
            if client.client_id != cid {
                return Ok(OAuthAnswer {
                    status: 200,
                    body: None,
                });
            }
        }
        let now = service.now_time();
        if record.token.kind == OAuthTokenKind::Refresh {
            self.revoke_grant_row(
                service,
                &record.grant.id,
                Some(record.grant.user_id.as_str()),
                now,
                "revokeToken",
            )
            .await?;
        } else {
            store
                .revoke_token(&record.token.id, now)
                .await
                .map_err(store_failure)?;
        }
        Ok(OAuthAnswer {
            status: 200,
            body: None,
        })
    }

    /// Dynamic Client Registration endpoint (RFC 7591).
    pub async fn register(&self, service: &Service, body: &Value) -> Result<OAuthAnswer, ApiError> {
        if !self.registration {
            return Ok(OAuthAnswer {
                status: 404,
                body: Some(json!({
                    "error": "invalid_request",
                    "error_description": "The server takes no registrations.",
                })),
            });
        }
        let (name, uri, redirect_uris) = match parse_registration_doc(body) {
            Ok(parsed) => parsed,
            Err(answer) => return Ok(answer),
        };
        let now = service.now_time();
        let store = Self::store(service)?;
        let unused_before = now
            .checked_sub(Duration::from_secs(OAUTH_CLIENT_UNUSED_SECONDS))
            .unwrap_or(UNIX_EPOCH);
        store
            .prune_registered_clients(unused_before, now)
            .await
            .map_err(store_failure)?;
        let secret = new_token().map_err(|err| internal(&err))?;
        let client = store
            .register_client(&OAuthClientRow {
                client_id: format!("dcr_{secret}"),
                kind: OAuthClientKind::Registered,
                name,
                uri,
                redirect_uris,
                at: now,
                fresh_until: None,
            })
            .await
            .map_err(store_failure)?;
        let issued_at = now.duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs());
        let mut resp = Map::new();
        resp.insert("client_id".to_owned(), Value::String(client.client_id));
        resp.insert("client_id_issued_at".to_owned(), json!(issued_at));
        resp.insert("client_name".to_owned(), Value::String(client.name));
        if let Some(u) = client.uri {
            resp.insert("client_uri".to_owned(), Value::String(u));
        }
        resp.insert("redirect_uris".to_owned(), json!(client.redirect_uris));
        resp.insert(
            "grant_types".to_owned(),
            json!(["authorization_code", "refresh_token"]),
        );
        resp.insert("response_types".to_owned(), json!(["code"]));
        resp.insert(
            "token_endpoint_auth_method".to_owned(),
            Value::String("none".to_owned()),
        );
        Ok(OAuthAnswer {
            status: 201,
            body: Some(Value::Object(resp)),
        })
    }

    /// Resolves an `oat_` access token to its [`IdentityPrincipal`].
    pub async fn authenticate(
        &self,
        service: &Service,
        token: &str,
        audience: Option<&OAuthAudience>,
    ) -> Result<IdentityPrincipal, ApiError> {
        self.authenticate_in_tenant(service, token, audience, None)
            .await
    }

    /// Resolves an `oat_` access token to its [`IdentityPrincipal`], checking
    /// tenant membership and loading tenant-scoped roles when `tenant` is set.
    pub async fn authenticate_in_tenant(
        &self,
        service: &Service,
        token: &str,
        audience: Option<&OAuthAudience>,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<IdentityPrincipal, ApiError> {
        let Some(store) = service.store().oauth() else {
            return Err(unauthenticated());
        };
        let record = match store.find_token(&hash_token(token)).await {
            Ok(rec) => rec,
            Err(StoreError::NotFound) => return Err(unauthenticated()),
            Err(err) => return Err(store_failure(err)),
        };
        let now = service.now_time();
        let row = &record.token;
        let grant = &record.grant;
        let user = &record.user;
        if row.kind != OAuthTokenKind::Access
            || row.revoked_at.is_some()
            || now >= row.expires_at
            || grant.revoked_at.is_some()
            || now >= grant.expires_at
            || user.disabled
            || user.pending
        {
            return Err(unauthenticated());
        }
        if let Some(aud) = audience {
            if !audience_holds(&grant.resource, aud) {
                return Err(unauthenticated());
            }
        }
        let interval = service.config().touch_interval();
        if grant
            .last_used_at
            .is_none_or(|used| now.duration_since(used).unwrap_or(Duration::ZERO) >= interval)
        {
            let stale_before = now.checked_sub(interval).unwrap_or(UNIX_EPOCH);
            store
                .touch_grant(&grant.id, now, stale_before)
                .await
                .map_err(store_failure)?;
        }
        let held = match tenant {
            Some(tc) => {
                if service.store().has_tenant_members() {
                    let is_member = service
                        .store()
                        .is_tenant_member(tc.tenant_id(), &user.id)
                        .await
                        .map_err(store_failure)?;
                    if !is_member {
                        return Err(forbidden("Not a member of this tenant"));
                    }
                }
                service
                    .store()
                    .user_roles_in_tenant(tc.tenant_id(), &user.id)
                    .await
                    .map_err(store_failure)?
            }
            None => service
                .store()
                .user_roles(&user.id)
                .await
                .map_err(store_failure)?,
        };
        let roles = match &grant.permissions {
            None => held,
            Some(named) => narrow_roles(&held, named),
        };
        let permissions = effective_permissions(roles.iter().map(|r| r.permissions.as_slice()));
        Ok(IdentityPrincipal {
            id: user.id.clone(),
            login: user.login.clone(),
            name: user.name.clone(),
            roles,
            permissions,
            session_id: String::new(),
            api_key_id: String::new(),
            oauth_grant_id: grant.id.clone(),
            transport: Transport::Bearer,
            signed_in_at: None,
            external: None,
        })
    }

    async fn connected_apps(
        &self,
        service: &Service,
        user_id: &str,
    ) -> Result<Vec<ConnectedApp>, ApiError> {
        let records = Self::store(service)?
            .list_grants(user_id, service.now_time())
            .await
            .map_err(store_failure)?;
        Ok(records
            .into_iter()
            .map(|rec| ConnectedApp {
                id: rec.grant.id,
                client: Self::client_info(&rec.client, None),
                permissions: rec.grant.permissions,
                created_at: format_rfc3339(rec.grant.created_at),
                expires_at: format_rfc3339(rec.grant.expires_at),
                last_used_at: rec.grant.last_used_at.map(format_rfc3339),
            })
            .collect())
    }

    /// The caller's live grants, newest first.
    pub async fn list_grants(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
    ) -> Result<Vec<ConnectedApp>, ApiError> {
        oauth_require_session(caller)?;
        self.connected_apps(service, &caller.id).await
    }

    /// Revokes a grant belonging to the caller.
    pub async fn revoke_grant(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        grant_id: &str,
    ) -> Result<(), ApiError> {
        oauth_require_session(caller)?;
        self.revoke_owned(service, caller, &caller.id, grant_id, "revokeOAuthGrant")
            .await
    }

    /// A user's live grants (`users.read`).
    pub async fn list_user_grants(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        user_id: &str,
    ) -> Result<Vec<ConnectedApp>, ApiError> {
        service.require_permission(caller, PERMISSION_USERS_READ)?;
        match service.store().get_user(user_id).await {
            Ok(_) => {}
            Err(StoreError::NotFound) => return Err(not_found("User")),
            Err(err) => return Err(store_failure(err)),
        }
        self.connected_apps(service, user_id).await
    }

    /// Revokes a user's grant (`users.write`).
    pub async fn revoke_user_grant(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        user_id: &str,
        grant_id: &str,
    ) -> Result<(), ApiError> {
        service.require_permission(caller, PERMISSION_USERS_WRITE)?;
        self.revoke_owned(service, caller, user_id, grant_id, "revokeUserOAuthGrant")
            .await
    }

    async fn revoke_owned(
        &self,
        service: &Service,
        caller: &IdentityPrincipal,
        user_id: &str,
        grant_id: &str,
        operation: &str,
    ) -> Result<(), ApiError> {
        match Self::store(service)?
            .revoke_grant(grant_id, service.now_time(), Some(user_id))
            .await
        {
            Ok(()) => {}
            Err(StoreError::NotFound) => return Err(not_found("OAuth grant")),
            Err(err) => return Err(store_failure(err)),
        }
        self.record_log(
            service,
            AccessLogKind::OAuthRevoke,
            Some(caller.id.clone()),
            grant_id.to_owned(),
            operation,
        )
        .await
    }
}

fn refuse_metadata(description: impl Into<String>) -> OAuthAnswer {
    OAuthAnswer {
        status: 400,
        body: Some(json!({
            "error": "invalid_client_metadata",
            "error_description": description.into(),
        })),
    }
}

fn refuse_redirect(description: impl Into<String>) -> OAuthAnswer {
    OAuthAnswer {
        status: 400,
        body: Some(json!({
            "error": "invalid_redirect_uri",
            "error_description": description.into(),
        })),
    }
}

fn string_list_within(value: Option<&Value>, allowed: &[&str]) -> bool {
    match value {
        None => true,
        Some(Value::Array(items)) => items
            .iter()
            .all(|item| item.as_str().is_some_and(|s| allowed.contains(&s))),
        Some(_) => false,
    }
}

fn parse_registration_doc(
    body: &Value,
) -> Result<(String, Option<String>, Vec<String>), OAuthAnswer> {
    let Some(doc) = body.as_object() else {
        return Err(refuse_metadata("The registration is not a JSON object."));
    };
    let Some(redirects_val) = doc.get("redirect_uris").and_then(Value::as_array) else {
        return Err(refuse_redirect(format!(
            "redirect_uris must list 1 to {MAX_REGISTERED_REDIRECTS} URLs."
        )));
    };
    if redirects_val.is_empty() || redirects_val.len() > MAX_REGISTERED_REDIRECTS {
        return Err(refuse_redirect(format!(
            "redirect_uris must list 1 to {MAX_REGISTERED_REDIRECTS} URLs."
        )));
    }
    let mut redirect_uris = Vec::with_capacity(redirects_val.len());
    for item in redirects_val {
        let Some(uri) = item.as_str().filter(|u| is_allowed_redirect(u)) else {
            return Err(refuse_redirect(format!(
                "{item} is not https, or http on a loopback host."
            )));
        };
        redirect_uris.push(uri.to_owned());
    }
    if let Some(auth_method) = doc.get("token_endpoint_auth_method") {
        if auth_method.as_str() != Some("none") {
            return Err(refuse_metadata(
                "token_endpoint_auth_method must be none: the server admits public clients alone.",
            ));
        }
    }
    if !string_list_within(
        doc.get("grant_types"),
        &["authorization_code", "refresh_token"],
    ) {
        return Err(refuse_metadata(
            "grant_types may name authorization_code and refresh_token alone.",
        ));
    }
    if !string_list_within(doc.get("response_types"), &["code"]) {
        return Err(refuse_metadata("response_types may name code alone."));
    }
    let name = match doc.get("client_name") {
        None => "Unnamed client".to_owned(),
        Some(v) => match v.as_str().map(str::trim).filter(|s| !s.is_empty()) {
            Some(trimmed) => trimmed.chars().take(MAX_CLIENT_NAME).collect(),
            None => return Err(refuse_metadata("client_name must be a string.")),
        },
    };
    let uri = match doc.get("client_uri") {
        None => None,
        Some(v) => match v.as_str().filter(|s| s.starts_with("https://")) {
            Some(u) => Some(u.to_owned()),
            None => return Err(refuse_metadata("client_uri must be an https URL.")),
        },
    };
    Ok((name, uri, redirect_uris))
}
