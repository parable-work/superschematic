//! The identity runtime over HTTP: the router's authenticator, an axum
//! handler for every operation of `ir/identity_routes.go`, and the layer
//! that answers the trusted origins' CORS.

use std::collections::HashMap;
#[cfg(feature = "server")]
use std::convert::Infallible;
#[cfg(feature = "server")]
use std::future::Future;
#[cfg(feature = "server")]
use std::pin::Pin;
use std::sync::Arc;
#[cfg(feature = "server")]
use std::task::{Context, Poll};

use async_trait::async_trait;
#[cfg(feature = "server")]
use axum::body::Body;
#[cfg(feature = "server")]
use axum::extract::{FromRequestParts, Path, Request};
#[cfg(feature = "server")]
use axum::response::Response;
#[cfg(feature = "server")]
use axum::routing::{on, MethodFilter, MethodRouter};
#[cfg(feature = "server")]
use axum::Router;
use bytes::Bytes;
use http::header::{
    ACCESS_CONTROL_ALLOW_CREDENTIALS, ACCESS_CONTROL_ALLOW_HEADERS, ACCESS_CONTROL_ALLOW_METHODS,
    ACCESS_CONTROL_ALLOW_ORIGIN, ACCESS_CONTROL_MAX_AGE, ACCESS_CONTROL_REQUEST_HEADERS,
    ACCESS_CONTROL_REQUEST_METHOD, ORIGIN, SET_COOKIE, VARY,
};
use http::request::Parts;
use http::{HeaderValue, Method, StatusCode};
use serde::Serialize;
use serde_json::Value;

use crate::operation::operation_bytes_response;
use crate::response::error_bytes_response;
use crate::{
    path_is_percent_encoded, query_values_from_uri, request_id_from_headers, ApiError,
    Authenticator, Principal,
};

use super::cross_origin::first;
use super::errors::unauthenticated;
use super::oauth::{ApproveOAuthRequestInput, DenyOAuthRequestInput};
use super::oauth_axum::oauth_base_of;
use super::scalars::parse_uuid;
use super::service::{
    ChangePasswordInput, ConfirmEmailInput, CreateApiKeyInput, CreateUserInput, IdentityPrincipal,
    Input, IssuedSession, LoginInput, NewUserInput, RegisterInput, Registered, RoleInput, Service,
    SetPasswordInput,
};
use super::token::Transport;

/// The largest body an identity route reads.
const MAX_BODY_BYTES: usize = 64 * 1024;

/// The operations of `@userSessions`, as `ir/identity_routes.go` names
/// them.
pub const OP_LOGIN: &str = "login";
pub const OP_LOGOUT: &str = "logout";
pub const OP_ME: &str = "me";
pub const OP_CAPABILITIES: &str = "capabilities";
pub const OP_CHANGE_PASSWORD: &str = "changePassword";
pub const OP_LIST_SESSIONS: &str = "listSessions";
pub const OP_REVOKE_SESSION: &str = "revokeSession";
pub const OP_REGISTER: &str = "register";
/// The API key operations of `@userSessions` (D114), each a caller's who
/// is signed in with a session: `POST <path>/keys`, `CreateApiKeyInput` to
/// `CreatedApiKey`; `GET <path>/keys`, to `ApiKey[]`; `POST
/// <path>/keys/{id}/rotate`, to `CreatedApiKey`; and `DELETE
/// <path>/keys/{id}`, to `true`.
pub const OP_CREATE_API_KEY: &str = "createApiKey";
pub const OP_LIST_API_KEYS: &str = "listApiKeys";
pub const OP_ROTATE_API_KEY: &str = "rotateApiKey";
pub const OP_REVOKE_API_KEY: &str = "revokeApiKey";
/// The operations of `@userAdministration`.
pub const OP_CREATE_USER: &str = "createUser";
pub const OP_LIST_USERS: &str = "listUsers";
pub const OP_GET_USER: &str = "getUser";
pub const OP_DISABLE_USER: &str = "disableUser";
pub const OP_ENABLE_USER: &str = "enableUser";
pub const OP_APPROVE_USER: &str = "approveUser";
pub const OP_SET_USER_PASSWORD: &str = "setUserPassword";
pub const OP_LIST_ROLES: &str = "listRoles";
pub const OP_CREATE_ROLE: &str = "createRole";
pub const OP_UPDATE_ROLE: &str = "updateRole";
pub const OP_DELETE_ROLE: &str = "deleteRole";
pub const OP_GRANT_ROLE: &str = "grantRole";
pub const OP_REVOKE_ROLE: &str = "revokeRole";
/// The API key operations of `@userAdministration` (D114): `GET
/// <path>/users/{id}/keys`, to `ApiKey[]` (`users.read`), and `DELETE
/// <path>/users/{id}/keys/{keyId}`, to `true` (`users.write`).
pub const OP_LIST_USER_API_KEYS: &str = "listUserApiKeys";
pub const OP_REVOKE_USER_API_KEY: &str = "revokeUserApiKey";
/// The reviewed role-proposal operations of `@userAdministration` (#625):
/// `GET <path>/role-proposals`, `POST <path>/role-proposals/{id}/approve`,
/// and `POST <path>/role-proposals/{id}/deny`.
pub const OP_LIST_ROLE_PROPOSALS: &str = "listRoleProposals";
pub const OP_APPROVE_ROLE_PROPOSAL: &str = "approveRoleProposal";
pub const OP_DENY_ROLE_PROPOSAL: &str = "denyRoleProposal";
/// The OAuth consent and connected-app operations of `@userSessions` (#695).
pub const OP_GET_OAUTH_REQUEST: &str = "getOAuthRequest";
pub const OP_APPROVE_OAUTH_REQUEST: &str = "approveOAuthRequest";
pub const OP_DENY_OAUTH_REQUEST: &str = "denyOAuthRequest";
pub const OP_LIST_OAUTH_GRANTS: &str = "listOAuthGrants";
pub const OP_REVOKE_OAUTH_GRANT: &str = "revokeOAuthGrant";
/// The OAuth grant administration operations of `@userAdministration` (#695).
pub const OP_LIST_USER_OAUTH_GRANTS: &str = "listUserOAuthGrants";
pub const OP_REVOKE_USER_OAUTH_GRANT: &str = "revokeUserOAuthGrant";
/// The email confirmation operations of `@userSessions` (#815): `POST
/// <path>/email/code`, to `true`, and `POST <path>/email/confirm`,
/// `ConfirmEmailInput` to `true`.
pub const OP_SEND_EMAIL_CONFIRMATION: &str = "sendEmailConfirmation";
pub const OP_CONFIRM_EMAIL: &str = "confirmEmail";

/// The default route prefixes of the two sets.
pub const DEFAULT_USER_SESSIONS_PATH: &str = "auth";
pub const DEFAULT_USER_ADMINISTRATION_PATH: &str = "auth/admin";

/// One of the user model's routes: its operation's name, the set it belongs
/// to, its method and its path under the set's path, with `{id}`,
/// `{roleId}`, `{keyId}` and `{grantId}` for its path parameters.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Operation {
    pub name: &'static str,
    /// The route is `@userAdministration`'s; otherwise `@userSessions`'.
    pub administration: bool,
    /// The route is one of the API key operations (D114), which its set
    /// has only when they are turned on for it ([`Service::with_api_keys`],
    /// [`Service::with_api_key_administration`]).
    pub api_keys: bool,
    /// The route is one of the reviewed role-proposal operations (#625),
    /// which the administration set has only when [`Service::with_role_review`]
    /// is set.
    pub role_review: bool,
    /// The route is one of the OAuth operations (#695), which its set has
    /// only when OAuth is turned on for it ([`Service::with_oauth`],
    /// [`Service::with_oauth_administration`]).
    pub oauth: bool,
    /// The route is one of the email confirmation operations (#815), which
    /// the session set has only when [`Service::with_email_confirmation`]
    /// turns them on.
    pub email_confirmation: bool,
    /// The operation takes a password, so its set does not have it on a
    /// service without them ([`Service::without_passwords`]).
    pub password: bool,
    pub method: &'static str,
    pub path: &'static str,
}

/// An operation that takes a password.
const fn password_op(
    name: &'static str,
    administration: bool,
    method: &'static str,
    path: &'static str,
) -> Operation {
    Operation {
        name,
        administration,
        api_keys: false,
        role_review: false,
        oauth: false,
        email_confirmation: false,
        password: true,
        method,
        path,
    }
}

const fn op(
    name: &'static str,
    administration: bool,
    method: &'static str,
    path: &'static str,
) -> Operation {
    Operation {
        name,
        administration,
        api_keys: false,
        role_review: false,
        oauth: false,
        email_confirmation: false,
        password: false,
        method,
        path,
    }
}

/// An API key operation.
const fn key_op(
    name: &'static str,
    administration: bool,
    method: &'static str,
    path: &'static str,
) -> Operation {
    Operation {
        name,
        administration,
        api_keys: true,
        role_review: false,
        oauth: false,
        email_confirmation: false,
        password: false,
        method,
        path,
    }
}

/// A reviewed role-proposal operation.
const fn review_op(name: &'static str, method: &'static str, path: &'static str) -> Operation {
    Operation {
        name,
        administration: true,
        api_keys: false,
        role_review: true,
        oauth: false,
        email_confirmation: false,
        password: false,
        method,
        path,
    }
}

/// An OAuth operation.
const fn oauth_op(
    name: &'static str,
    administration: bool,
    method: &'static str,
    path: &'static str,
) -> Operation {
    Operation {
        name,
        administration,
        api_keys: false,
        role_review: false,
        oauth: true,
        email_confirmation: false,
        password: false,
        method,
        path,
    }
}

/// An email confirmation operation (#815).
const fn email_op(name: &'static str, path: &'static str) -> Operation {
    Operation {
        name,
        administration: false,
        api_keys: false,
        role_review: false,
        oauth: false,
        email_confirmation: true,
        password: false,
        method: "POST",
        path,
    }
}

/// Every route of the user model, in `ir/identity_routes.go`'s order, each
/// set's API key and OAuth operations after its others.
pub const OPERATIONS: &[Operation] = &[
    password_op(OP_LOGIN, false, "POST", "login"),
    op(OP_LOGOUT, false, "POST", "logout"),
    op(OP_ME, false, "GET", "me"),
    op(OP_CAPABILITIES, false, "GET", "capabilities"),
    password_op(OP_CHANGE_PASSWORD, false, "POST", "password"),
    op(OP_LIST_SESSIONS, false, "GET", "sessions"),
    op(OP_REVOKE_SESSION, false, "DELETE", "sessions/{id}"),
    password_op(OP_REGISTER, false, "POST", "register"),
    key_op(OP_CREATE_API_KEY, false, "POST", "keys"),
    key_op(OP_LIST_API_KEYS, false, "GET", "keys"),
    key_op(OP_ROTATE_API_KEY, false, "POST", "keys/{id}/rotate"),
    key_op(OP_REVOKE_API_KEY, false, "DELETE", "keys/{id}"),
    op(OP_CREATE_USER, true, "POST", "users"),
    op(OP_LIST_USERS, true, "GET", "users"),
    op(OP_GET_USER, true, "GET", "users/{id}"),
    op(OP_DISABLE_USER, true, "POST", "users/{id}/disable"),
    op(OP_ENABLE_USER, true, "POST", "users/{id}/enable"),
    op(OP_APPROVE_USER, true, "POST", "users/{id}/approve"),
    password_op(OP_SET_USER_PASSWORD, true, "PUT", "users/{id}/password"),
    op(OP_LIST_ROLES, true, "GET", "roles"),
    op(OP_CREATE_ROLE, true, "POST", "roles"),
    op(OP_UPDATE_ROLE, true, "PUT", "roles/{id}"),
    op(OP_DELETE_ROLE, true, "DELETE", "roles/{id}"),
    op(OP_GRANT_ROLE, true, "PUT", "users/{id}/roles/{roleId}"),
    op(OP_REVOKE_ROLE, true, "DELETE", "users/{id}/roles/{roleId}"),
    key_op(OP_LIST_USER_API_KEYS, true, "GET", "users/{id}/keys"),
    key_op(
        OP_REVOKE_USER_API_KEY,
        true,
        "DELETE",
        "users/{id}/keys/{keyId}",
    ),
    review_op(OP_LIST_ROLE_PROPOSALS, "GET", "role-proposals"),
    review_op(
        OP_APPROVE_ROLE_PROPOSAL,
        "POST",
        "role-proposals/{id}/approve",
    ),
    review_op(OP_DENY_ROLE_PROPOSAL, "POST", "role-proposals/{id}/deny"),
    oauth_op(OP_GET_OAUTH_REQUEST, false, "GET", "oauth/requests/{id}"),
    oauth_op(
        OP_APPROVE_OAUTH_REQUEST,
        false,
        "POST",
        "oauth/requests/{id}/approve",
    ),
    oauth_op(
        OP_DENY_OAUTH_REQUEST,
        false,
        "POST",
        "oauth/requests/{id}/deny",
    ),
    oauth_op(OP_LIST_OAUTH_GRANTS, false, "GET", "oauth/grants"),
    oauth_op(OP_REVOKE_OAUTH_GRANT, false, "DELETE", "oauth/grants/{id}"),
    email_op(OP_SEND_EMAIL_CONFIRMATION, "email/code"),
    email_op(OP_CONFIRM_EMAIL, "email/confirm"),
    oauth_op(
        OP_LIST_USER_OAUTH_GRANTS,
        true,
        "GET",
        "users/{id}/oauth/grants",
    ),
    oauth_op(
        OP_REVOKE_USER_OAUTH_GRANT,
        true,
        "DELETE",
        "users/{id}/oauth/grants/{grantId}",
    ),
];

/// `@userSessions` on an operation set, as `ir.UserSessionsConfig` holds it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct UserSessions {
    /// The set's route prefix; [`DEFAULT_USER_SESSIONS_PATH`] when empty.
    pub path: String,
    /// `login: false`: without `login`, `logout`, `changePassword` and
    /// `register`.
    pub no_login: bool,
    /// `register: true`: also `register`.
    pub register: bool,
}

/// `@userAdministration` on an operation set.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct UserAdministration {
    /// The set's route prefix; [`DEFAULT_USER_ADMINISTRATION_PATH`] when
    /// empty.
    pub path: String,
}

/// The router's [`Authenticator`] over the identity service: the caller of
/// a request is its session's user, or its API key's, with the permissions
/// of the user's roles, narrowed to the ones an API key made with
/// permissions names, so `admit`, `RouteControls::authorize` and an
/// in-process caller's `OperationInfo::admit` work unchanged. A request with no credential has
/// no caller (401 from the router); one whose credential is refused is the
/// service's 401 `unauthorized`, whose problem clears a refused session
/// cookie, or 403 `cross_origin`.
#[derive(Clone)]
pub struct IdentityAuthenticator {
    service: Arc<Service>,
    outer: Option<Arc<dyn Authenticator>>,
}

impl std::fmt::Debug for IdentityAuthenticator {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("IdentityAuthenticator")
            .field("service", &self.service)
            .field("wrapped", &self.outer.is_some())
            .finish()
    }
}

impl IdentityAuthenticator {
    pub fn new(service: Arc<Service>) -> Self {
        IdentityAuthenticator {
            service,
            outer: None,
        }
    }

    /// Wraps `service` with an outer [`Authenticator`] chain (for example
    /// grant, team, access-log, or provider caller-key authenticators) while
    /// keeping `service` available for identity routes.
    pub fn wrap(service: Arc<Service>, outer: Arc<dyn Authenticator>) -> Self {
        IdentityAuthenticator {
            service,
            outer: Some(outer),
        }
    }

    pub fn service(&self) -> &Arc<Service> {
        &self.service
    }
}

#[async_trait]
impl Authenticator for IdentityAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        if let Some(outer) = &self.outer {
            return outer.authenticate(request).await;
        }
        Ok(self
            .service
            .authenticate(request)
            .await?
            .map(|caller| caller.to_principal()))
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        if let Some(outer) = &self.outer {
            return outer.permits(held, required);
        }
        self.service.permits(held, required)
    }

    fn has_own_matcher(&self) -> bool {
        if let Some(outer) = &self.outer {
            return outer.has_own_matcher();
        }
        self.service.has_own_permits()
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        if let Some(outer) = &self.outer {
            return outer.called(principal, operation, method).await;
        }
        Ok(())
    }
}

#[cfg(feature = "server")]
fn method_filter(method: &str) -> MethodFilter {
    match method {
        "GET" => MethodFilter::GET,
        "PUT" => MethodFilter::PUT,
        "DELETE" => MethodFilter::DELETE,
        _ => MethodFilter::POST,
    }
}

/// Whether `a` and `b` name the same session id, whether in base62 or
/// hyphenated UUID form.
fn same_session_id(a: &str, b: &str) -> bool {
    a == b || parse_uuid(a).is_some_and(|ua| parse_uuid(b) == Some(ua))
}

impl Service {
    /// The handler of the operation named `op` (an `OP_` constant), or
    /// `None` for a name that is none and for an operation that takes a
    /// password on a service without them ([`Service::without_passwords`]),
    /// to mount at the operation's route. A
    /// route that needs a caller reads the [`Principal`] the router's
    /// [`IdentityAuthenticator`] put on the request, or authenticates the
    /// request itself without one. Success is 200 with the success envelope:
    /// the operation's result, or `true` for `logout`, `changePassword`,
    /// `setUserPassword`, `deleteRole`, `revokeApiKey` and
    /// `revokeUserApiKey`, which the contract types as a boolean since the
    /// schema language has no void result. A refusal is the problem. An API
    /// key operation has its handler whether the operations are turned on
    /// or not; [`Service::routes`] is what leaves it out.
    #[cfg(feature = "server")]
    pub fn handler<S>(self: &Arc<Self>, op: &str) -> Option<MethodRouter<S>>
    where
        S: Clone + Send + Sync + 'static,
    {
        let operation = OPERATIONS
            .iter()
            .find(|o| o.name == op && (self.passwords() || !o.password))?;
        let service = Arc::clone(self);
        let name = operation.name;
        Some(on(
            method_filter(operation.method),
            move |request: Request| {
                let service = Arc::clone(&service);
                async move { service.serve(name, request).await }
            },
        ))
    }

    /// The routes of the sets an API declares, as `(method, path,
    /// handler)`: `@userSessions`' under its path when `sessions` is given
    /// (`login`, `logout` and `changePassword` unless `no_login`,
    /// `register` only with `register`), and `@userAdministration`'s under
    /// its path when `administration` is. A set has its API key routes
    /// only when the service turns them on for it
    /// ([`Service::with_api_keys`], [`Service::with_api_key_administration`]).
    /// Paths start with `/`; the caller adds its server's own prefix.
    #[cfg(feature = "server")]
    pub fn routes<S>(
        self: &Arc<Self>,
        sessions: Option<&UserSessions>,
        administration: Option<&UserAdministration>,
    ) -> Vec<(&'static str, String, MethodRouter<S>)>
    where
        S: Clone + Send + Sync + 'static,
    {
        let mut routes = Vec::new();
        for operation in OPERATIONS {
            if operation.password && !self.passwords() {
                continue;
            }
            let base = if operation.administration {
                match administration {
                    Some(_) if operation.api_keys && !self.api_key_administration() => continue,
                    Some(_) if operation.role_review && self.role_review().is_none() => continue,
                    Some(_)
                        if operation.oauth
                            && !(self.oauth().is_some() && self.oauth_administration()) =>
                    {
                        continue
                    }
                    Some(set) if set.path.is_empty() => DEFAULT_USER_ADMINISTRATION_PATH,
                    Some(set) => set.path.as_str(),
                    None => continue,
                }
            } else {
                match sessions {
                    Some(set)
                        if set.no_login
                            && matches!(
                                operation.name,
                                OP_LOGIN
                                    | OP_LOGOUT
                                    | OP_CHANGE_PASSWORD
                                    | OP_LIST_SESSIONS
                                    | OP_REVOKE_SESSION
                                    | OP_REGISTER
                            ) =>
                    {
                        continue
                    }
                    Some(set) if !set.register && operation.name == OP_REGISTER => continue,
                    Some(_) if operation.api_keys && !self.api_keys() => continue,
                    Some(_) if operation.oauth && self.oauth().is_none() => continue,
                    Some(set)
                        if operation.email_confirmation
                            && (set.no_login || !self.email_confirmation()) =>
                    {
                        continue
                    }
                    Some(set) if set.path.is_empty() => DEFAULT_USER_SESSIONS_PATH,
                    Some(set) => set.path.as_str(),
                    None => continue,
                }
            };
            if let Some(handler) = self.handler(operation.name) {
                let path = format!("/{}/{}", base.trim_matches('/'), operation.path);
                routes.push((operation.method, path, handler));
            }
        }
        routes
    }

    /// A router of [`Service::routes`], two operations on one path merged.
    #[cfg(feature = "server")]
    pub fn router<S>(
        self: &Arc<Self>,
        sessions: Option<&UserSessions>,
        administration: Option<&UserAdministration>,
    ) -> Router<S>
    where
        S: Clone + Send + Sync + 'static,
    {
        let mut merged: Vec<(String, MethodRouter<S>)> = Vec::new();
        for (_, path, handler) in self.routes(sessions, administration) {
            match merged.iter_mut().find(|(p, _)| *p == path) {
                Some((_, existing)) => {
                    let current = std::mem::take(existing);
                    *existing = current.merge(handler);
                }
                None => merged.push((path, handler)),
            }
        }
        merged
            .into_iter()
            .fold(Router::new(), |router, (path, handler)| {
                router.route(&path, handler)
            })
    }

    /// The credentialed CORS layer of the config's trusted origins, to wrap
    /// the API's router in.
    #[cfg(feature = "server")]
    pub fn cors(&self) -> CorsLayer {
        CorsLayer::new(self.config().trusted_origins.clone())
    }

    /// Answers a trusted-origin CORS preflight (`OPTIONS` with
    /// `Access-Control-Request-Method`) without axum, or returns `None` if the
    /// request is not a trusted preflight.
    pub fn preflight_cors_bytes(
        &self,
        request: &http::Request<Bytes>,
    ) -> Option<http::Response<Bytes>> {
        let origin = first(request.headers(), ORIGIN.as_str());
        let trusted = !origin.is_empty()
            && self
                .config()
                .trusted_origins
                .iter()
                .any(|t| t.as_bytes() == origin);
        let asked_method = first(request.headers(), ACCESS_CONTROL_REQUEST_METHOD.as_str());
        if trusted && request.method() == Method::OPTIONS && !asked_method.is_empty() {
            let asked_headers = first(request.headers(), ACCESS_CONTROL_REQUEST_HEADERS.as_str());
            return Some(preflight_bytes(origin, asked_method, asked_headers));
        }
        None
    }

    /// Adds trusted-origin CORS response headers and `Vary: Origin` to a whole
    /// `http::Response<Bytes>` without axum.
    pub fn apply_cors_bytes(&self, origin: &[u8], response: &mut http::Response<Bytes>) {
        if origin.is_empty() {
            return;
        }
        let trusted = self
            .config()
            .trusted_origins
            .iter()
            .any(|t| t.as_bytes() == origin);
        let headers = response.headers_mut();
        headers.append(VARY, HeaderValue::from_static("Origin"));
        if trusted {
            if let Ok(value) = HeaderValue::from_bytes(origin) {
                headers.entry(ACCESS_CONTROL_ALLOW_ORIGIN).or_insert(value);
            }
            headers
                .entry(ACCESS_CONTROL_ALLOW_CREDENTIALS)
                .or_insert(HeaderValue::from_static("true"));
        }
    }

    /// Serves one identity operation directly over a whole
    /// `http::Request<Bytes>` and its captured path parameters, with no axum
    /// router under it (D116).
    pub async fn serve_bytes(
        &self,
        op: &str,
        request: http::Request<Bytes>,
        path_params: HashMap<String, String>,
    ) -> http::Response<Bytes> {
        let (parts, body) = request.into_parts();
        let request_id = request_id_from_headers(&parts.headers);
        let body = (body.len() <= MAX_BODY_BYTES).then_some(body);
        match self
            .dispatch_bytes(
                op,
                &parts,
                body.as_ref(),
                &path_params,
                request_id.as_deref(),
            )
            .await
        {
            Ok(response) => response,
            Err(err) => error_bytes_response(err),
        }
    }

    #[cfg(feature = "server")]
    async fn serve(self: Arc<Self>, op: &'static str, request: Request) -> Response {
        let (mut parts, body) = request.into_parts();
        let request_id = request_id_from_headers(&parts.headers);
        let params = Path::<HashMap<String, String>>::from_request_parts(&mut parts, &())
            .await
            .map(|Path(params)| params)
            .unwrap_or_default();
        let bytes = axum::body::to_bytes(body, MAX_BODY_BYTES).await.ok();
        let response = match self
            .dispatch_bytes(op, &parts, bytes.as_ref(), &params, request_id.as_deref())
            .await
        {
            Ok(response) => response,
            Err(err) => error_bytes_response(err),
        };
        response.map(Body::from)
    }

    async fn dispatch_bytes(
        &self,
        op: &str,
        parts: &Parts,
        body: Option<&Bytes>,
        params: &HashMap<String, String>,
        request_id: Option<&str>,
    ) -> Result<http::Response<Bytes>, ApiError> {
        if OPERATIONS.iter().any(|o| o.name == op && o.password) {
            self.require_passwords()?;
        }
        if op == OP_LOGIN {
            let input: LoginInput = decode_bytes(body)?;
            self.check_cookie_login(parts, &input.session)?;
            let issued = self.login(&input).await?;
            return Ok(self.issued(issued, request_id));
        }
        if op == OP_REGISTER {
            let input: RegisterInput = decode_bytes(body)?;
            self.check_cookie_login(parts, &input.session)?;
            let registered = self.register(&input).await?;
            if !self.registration().approval {
                return match registered {
                    Registered::Signed(issued) => Ok(self.issued(issued, request_id)),
                    Registered::Pending(_) => Err(ApiError::internal(
                        "open registration left the user pending",
                    )),
                };
            }
            // Under approval register answers RegisterResult (D81): 202 with
            // no session for a pending user, 200 with one otherwise.
            let mut response = respond(&registered.register_result(), request_id);
            match registered {
                Registered::Pending(_) => *response.status_mut() = StatusCode::ACCEPTED,
                Registered::Signed(issued) if issued.transport == Transport::Cookie => {
                    let cookie = self
                        .config()
                        .session_cookie(&issued.token, self.config().session_ttl());
                    append_cookie(&mut response, &cookie);
                }
                Registered::Signed(_) => {}
            }
            return Ok(response);
        }
        let caller = self.caller(parts).await?;
        match op {
            OP_SEND_EMAIL_CONFIRMATION => {
                self.send_email_confirmation(&caller).await?;
                Ok(done(request_id))
            }
            OP_CONFIRM_EMAIL => {
                let input: ConfirmEmailInput = decode_bytes(body)?;
                self.confirm_email(&caller, &input).await?;
                Ok(done(request_id))
            }
            OP_LOGOUT | OP_ME | OP_CAPABILITIES | OP_CHANGE_PASSWORD | OP_LIST_SESSIONS
            | OP_REVOKE_SESSION => {
                self.serve_session(op, &caller, parts, body, params, request_id)
                    .await
            }
            OP_CREATE_API_KEY
            | OP_LIST_API_KEYS
            | OP_ROTATE_API_KEY
            | OP_REVOKE_API_KEY
            | OP_LIST_USER_API_KEYS
            | OP_REVOKE_USER_API_KEY => {
                self.serve_api_keys(op, &caller, parts, body, params, request_id)
                    .await
            }
            OP_GET_OAUTH_REQUEST
            | OP_APPROVE_OAUTH_REQUEST
            | OP_DENY_OAUTH_REQUEST
            | OP_LIST_OAUTH_GRANTS
            | OP_REVOKE_OAUTH_GRANT
            | OP_LIST_USER_OAUTH_GRANTS
            | OP_REVOKE_USER_OAUTH_GRANT => {
                self.serve_oauth(op, &caller, parts, body, params, request_id)
                    .await
            }
            OP_CREATE_USER | OP_LIST_USERS | OP_GET_USER | OP_DISABLE_USER | OP_ENABLE_USER
            | OP_APPROVE_USER | OP_SET_USER_PASSWORD => {
                self.serve_users(op, &caller, parts, body, params, request_id)
                    .await
            }
            _ => {
                self.serve_roles(op, &caller, parts, body, params, request_id)
                    .await
            }
        }
    }

    /// The session routes a caller calls.
    async fn serve_session(
        &self,
        op: &str,
        caller: &IdentityPrincipal,
        parts: &Parts,
        body: Option<&Bytes>,
        params: &HashMap<String, String>,
        request_id: Option<&str>,
    ) -> Result<http::Response<Bytes>, ApiError> {
        match op {
            OP_LOGOUT => {
                self.logout(caller).await?;
                let mut response = done(request_id);
                if caller.transport == Transport::Cookie {
                    append_cookie(&mut response, &self.config().clear_cookie());
                }
                Ok(response)
            }
            OP_ME => Ok(respond(&self.me(caller), request_id)),
            OP_CAPABILITIES => Ok(respond(&self.capabilities(caller), request_id)),
            OP_LIST_SESSIONS => Ok(respond(&self.list_sessions(caller).await?, request_id)),
            OP_REVOKE_SESSION => {
                let id = path_param(parts, params, "id")?;
                self.revoke_session(caller, &id).await?;
                let mut response = done(request_id);
                if caller.transport == Transport::Cookie && same_session_id(&id, &caller.session_id)
                {
                    append_cookie(&mut response, &self.config().clear_cookie());
                }
                Ok(response)
            }
            _ => {
                let input: ChangePasswordInput = decode_bytes(body)?;
                self.change_password(caller, &input).await?;
                Ok(done(request_id))
            }
        }
    }

    /// The administration routes of users.
    async fn serve_users(
        &self,
        op: &str,
        caller: &IdentityPrincipal,
        parts: &Parts,
        body: Option<&Bytes>,
        params: &HashMap<String, String>,
        request_id: Option<&str>,
    ) -> Result<http::Response<Bytes>, ApiError> {
        let ok = |data: &dyn ErasedSerialize| respond(data, request_id);
        match op {
            OP_CREATE_USER => {
                let input = if self.passwords() {
                    decode_bytes(body)?
                } else {
                    let NewUserInput { login, name } = decode_bytes(body)?;
                    CreateUserInput {
                        login,
                        name,
                        ..CreateUserInput::default()
                    }
                };
                Ok(ok(&self.create_user(caller, &input).await?))
            }
            OP_LIST_USERS => Ok(ok(&self.list_users(caller, pending_param(parts)?).await?)),
            _ => {
                let id = path_param(parts, params, "id")?;
                match op {
                    OP_GET_USER => Ok(ok(&self.get_user(caller, &id).await?)),
                    OP_DISABLE_USER => Ok(ok(&self.disable_user(caller, &id).await?)),
                    OP_ENABLE_USER => Ok(ok(&self.enable_user(caller, &id).await?)),
                    OP_APPROVE_USER => Ok(ok(&self.approve_user(caller, &id).await?)),
                    _ => {
                        let input: SetPasswordInput = decode_bytes(body)?;
                        self.set_user_password(caller, &id, &input).await?;
                        Ok(done(request_id))
                    }
                }
            }
        }
    }

    /// The administration routes of roles and grants.
    async fn serve_roles(
        &self,
        op: &str,
        caller: &IdentityPrincipal,
        parts: &Parts,
        body: Option<&Bytes>,
        params: &HashMap<String, String>,
        request_id: Option<&str>,
    ) -> Result<http::Response<Bytes>, ApiError> {
        let ok = |data: &dyn ErasedSerialize| respond(data, request_id);
        match op {
            OP_LIST_ROLES => Ok(ok(&self.list_roles(caller).await?)),
            OP_CREATE_ROLE => {
                let input: RoleInput = decode_bytes(body)?;
                Ok(ok(&self.create_role(caller, &input).await?))
            }
            OP_UPDATE_ROLE | OP_DELETE_ROLE => {
                let id = path_param(parts, params, "id")?;
                if op == OP_DELETE_ROLE {
                    self.delete_role(caller, &id).await?;
                    return Ok(done(request_id));
                }
                let input: RoleInput = decode_bytes(body)?;
                if self.role_review().is_some() {
                    return Ok(ok(&self.propose_role_update(caller, &id, &input).await?));
                }
                Ok(ok(&self.update_role(caller, &id, &input).await?))
            }
            OP_GRANT_ROLE | OP_REVOKE_ROLE => {
                let id = path_param(parts, params, "id")?;
                let role_id = path_param(parts, params, "roleId")?;
                if op == OP_GRANT_ROLE && self.role_review().is_some() {
                    return Ok(ok(&self.propose_role_grant(caller, &id, &role_id).await?));
                }
                let tenant = crate::tenancy::tenant_from_parts(parts);
                let user = match (op == OP_GRANT_ROLE, tenant) {
                    (true, Some(tc)) => {
                        self.grant_role_in_tenant(caller, tc, &id, &role_id).await?
                    }
                    (true, None) => self.grant_role(caller, &id, &role_id).await?,
                    (false, Some(tc)) => {
                        self.revoke_role_in_tenant(caller, tc, &id, &role_id)
                            .await?
                    }
                    (false, None) => self.revoke_role(caller, &id, &role_id).await?,
                };
                Ok(ok(&user))
            }
            OP_LIST_ROLE_PROPOSALS => {
                let status = status_param(parts)?;
                Ok(ok(&self
                    .list_role_proposals(caller, status.as_deref())
                    .await?))
            }
            OP_APPROVE_ROLE_PROPOSAL | OP_DENY_ROLE_PROPOSAL => {
                let id = path_param(parts, params, "id")?;
                let proposal = if op == OP_APPROVE_ROLE_PROPOSAL {
                    self.approve_role_proposal(caller, &id).await?
                } else {
                    self.deny_role_proposal(caller, &id).await?
                };
                Ok(ok(&proposal))
            }
            _ => Err(ApiError::not_found("No such identity operation")),
        }
    }

    /// The API key routes of both sets (D114). They read the key's id as
    /// `{id}` under `keys`, and the user's as `{id}` and the key's as
    /// `{keyId}` under `users`.
    async fn serve_api_keys(
        &self,
        op: &str,
        caller: &IdentityPrincipal,
        parts: &Parts,
        body: Option<&Bytes>,
        params: &HashMap<String, String>,
        request_id: Option<&str>,
    ) -> Result<http::Response<Bytes>, ApiError> {
        let ok = |data: &dyn ErasedSerialize| respond(data, request_id);
        match op {
            OP_CREATE_API_KEY => {
                let input: CreateApiKeyInput = decode_bytes(body)?;
                Ok(ok(&self.create_api_key(caller, &input).await?))
            }
            OP_LIST_API_KEYS => Ok(ok(&self.list_api_keys(caller).await?)),
            _ => {
                let id = path_param(parts, params, "id")?;
                match op {
                    OP_ROTATE_API_KEY => return Ok(ok(&self.rotate_api_key(caller, &id).await?)),
                    OP_REVOKE_API_KEY => self.revoke_api_key(caller, &id).await?,
                    OP_LIST_USER_API_KEYS => {
                        return Ok(ok(&self.list_user_api_keys(caller, &id).await?))
                    }
                    _ => {
                        let key_id = path_param(parts, params, "keyId")?;
                        self.revoke_user_api_key(caller, &id, &key_id).await?;
                    }
                }
                Ok(done(request_id))
            }
        }
    }

    /// The OAuth consent and connected-app routes of both sets (#695).
    async fn serve_oauth(
        &self,
        op: &str,
        caller: &IdentityPrincipal,
        parts: &Parts,
        body: Option<&Bytes>,
        params: &HashMap<String, String>,
        request_id: Option<&str>,
    ) -> Result<http::Response<Bytes>, ApiError> {
        let ok = |data: &dyn ErasedSerialize| respond(data, request_id);
        match op {
            OP_LIST_OAUTH_GRANTS => Ok(ok(&self.list_oauth_grants(caller).await?)),
            OP_GET_OAUTH_REQUEST => {
                let id = path_param(parts, params, "id")?;
                Ok(ok(&self.get_oauth_request(caller, &id).await?))
            }
            OP_APPROVE_OAUTH_REQUEST => {
                let id = path_param(parts, params, "id")?;
                let input: ApproveOAuthRequestInput = decode_bytes(body)?;
                let base = oauth_base_of(self, parts);
                Ok(ok(&self
                    .approve_oauth_request(caller, &id, &input, &base)
                    .await?))
            }
            OP_DENY_OAUTH_REQUEST => {
                let id = path_param(parts, params, "id")?;
                let input: DenyOAuthRequestInput = decode_bytes(body)?;
                let base = oauth_base_of(self, parts);
                Ok(ok(&self
                    .deny_oauth_request(caller, &id, &input, &base)
                    .await?))
            }
            OP_REVOKE_OAUTH_GRANT => {
                let id = path_param(parts, params, "id")?;
                self.revoke_oauth_grant(caller, &id).await?;
                Ok(done(request_id))
            }
            OP_LIST_USER_OAUTH_GRANTS => {
                let id = path_param(parts, params, "id")?;
                Ok(ok(&self.list_user_oauth_grants(caller, &id).await?))
            }
            _ => {
                let id = path_param(parts, params, "id")?;
                let grant_id = path_param(parts, params, "grantId")?;
                self.revoke_user_oauth_grant(caller, &id, &grant_id).await?;
                Ok(done(request_id))
            }
        }
    }

    /// The request's caller: the one the router's authenticator put on it,
    /// or one authenticated now. A non-user principal (such as an extension
    /// or access grant) is refused 401 without falling back to the service.
    async fn caller(&self, parts: &Parts) -> Result<IdentityPrincipal, ApiError> {
        if let Some(principal) = parts.extensions.get::<Principal>() {
            return IdentityPrincipal::from_principal(principal).ok_or_else(unauthenticated);
        }
        self.authenticate(parts).await?.ok_or_else(unauthenticated)
    }

    /// A login's or register's answer, with the session cookie for a cookie
    /// session.
    fn issued(&self, issued: IssuedSession, request_id: Option<&str>) -> http::Response<Bytes> {
        let mut response = respond(&issued.result, request_id);
        if issued.transport == Transport::Cookie {
            let cookie = self
                .config()
                .session_cookie(&issued.token, self.config().session_ttl());
            append_cookie(&mut response, &cookie);
        }
        response
    }
}

/// `listUsers`' `?pending`: `None` when absent, else `true` or `false`, and
/// 400 for any other value (D81).
fn pending_param(parts: &Parts) -> Result<Option<bool>, ApiError> {
    let query = query_values_from_uri(&parts.uri)?;
    match query.all("pending").as_slice() {
        [] => Ok(None),
        ["true"] => Ok(Some(true)),
        ["false"] => Ok(Some(false)),
        _ => Err(ApiError::bad_request("pending must be true or false")),
    }
}

/// `listRoleProposals`' optional `?status` query parameter (#625).
fn status_param(parts: &Parts) -> Result<Option<String>, ApiError> {
    let query = query_values_from_uri(&parts.uri)?;
    match query.all("status").as_slice() {
        [] => Ok(None),
        [value] => Ok(Some((*value).to_owned())),
        _ => Err(ApiError::bad_request(
            "status must be pending, approved or denied",
        )),
    }
}

/// A result serialized into the success envelope.
trait ErasedSerialize {
    fn to_json(&self) -> Result<Value, serde_json::Error>;
}

impl<T: Serialize> ErasedSerialize for T {
    fn to_json(&self) -> Result<Value, serde_json::Error> {
        serde_json::to_value(self)
    }
}

fn respond(data: &dyn ErasedSerialize, request_id: Option<&str>) -> http::Response<Bytes> {
    operation_bytes_response(
        data.to_json().map_err(|err| {
            ApiError::internal(format!("The response could not be serialized: {err}"))
        }),
        request_id,
    )
}

/// The answer of an operation whose result is `true`: `logout`,
/// `changePassword`, `setUserPassword`, `deleteRole`, `revokeApiKey` and
/// `revokeUserApiKey`.
fn done(request_id: Option<&str>) -> http::Response<Bytes> {
    respond(&true, request_id)
}

fn append_cookie(response: &mut http::Response<Bytes>, cookie: &str) {
    if let Ok(value) = HeaderValue::from_str(cookie) {
        response.headers_mut().append(SET_COOKIE, value);
    }
}

/// A route's JSON body read into its input, refusing a body over 64 KiB,
/// one that is not the input's JSON, and an unknown member, with 400
/// `bad_request`.
fn decode_bytes<T: Input>(body: Option<&Bytes>) -> Result<T, ApiError> {
    let refuse = |reason: &str| {
        ApiError::bad_request(format!(
            "The body is not the operation's JSON input: {reason}"
        ))
    };
    let bytes =
        body.ok_or_else(|| refuse("the body is larger than 64 KiB or could not be read"))?;
    let value: Value = serde_json::from_slice(bytes).map_err(|err| refuse(&err.to_string()))?;
    T::from_json(&value).map_err(|err| refuse(&err))
}

/// A path parameter, decoded once: 400 when the path's escapes do not
/// decode to UTF-8, or the parameter is empty.
fn path_param(
    parts: &Parts,
    params: &HashMap<String, String>,
    name: &str,
) -> Result<String, ApiError> {
    if !path_is_percent_encoded(parts.uri.path()) {
        return Err(ApiError::bad_request(format!(
            "{name} must be percent-encoded UTF-8"
        )));
    }
    params
        .get(name)
        .filter(|value| !value.is_empty())
        .cloned()
        .ok_or_else(|| ApiError::bad_request(format!("{name} is required")))
}

/// The credentialed CORS of the trusted origins, as the Go runtime's `CORS`
/// middleware answers it, around an API's router. A request whose `Origin`
/// is trusted gets `Access-Control-Allow-Origin` (the origin) and
/// `Access-Control-Allow-Credentials: true`, and its preflight (`OPTIONS`
/// with `Access-Control-Request-Method`) is answered here with 204, the
/// method and headers it asks for, and a ten-minute `Max-Age`. Any other
/// request passes through without CORS headers, so a browser keeps a page
/// from another origin from reading the answer. Every request with an
/// `Origin` gets `Vary: Origin`, since the answer depends on it.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
pub struct CorsLayer {
    trusted: Arc<[String]>,
}

#[cfg(feature = "server")]
impl CorsLayer {
    /// The layer of `trusted_origins`, the config's.
    pub fn new(trusted_origins: Vec<String>) -> Self {
        CorsLayer {
            trusted: trusted_origins.into(),
        }
    }
}

#[cfg(feature = "server")]
impl<S> tower_layer::Layer<S> for CorsLayer {
    type Service = Cors<S>;

    fn layer(&self, inner: S) -> Self::Service {
        Cors {
            inner,
            trusted: Arc::clone(&self.trusted),
        }
    }
}

/// The service [`CorsLayer`] wraps a router's in.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
pub struct Cors<S> {
    inner: S,
    trusted: Arc<[String]>,
}

#[cfg(feature = "server")]
impl<S> tower_service::Service<Request> for Cors<S>
where
    S: tower_service::Service<Request, Response = Response, Error = Infallible>
        + Clone
        + Send
        + 'static,
    S::Future: Send + 'static,
{
    type Response = Response;
    type Error = Infallible;
    type Future = Pin<Box<dyn Future<Output = Result<Response, Infallible>> + Send>>;

    fn poll_ready(&mut self, cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        self.inner.poll_ready(cx)
    }

    fn call(&mut self, request: Request) -> Self::Future {
        let clone = self.inner.clone();
        let mut inner = std::mem::replace(&mut self.inner, clone);
        let origin = first(request.headers(), ORIGIN.as_str()).to_vec();
        let trusted = !origin.is_empty() && self.trusted.iter().any(|t| t.as_bytes() == origin);
        let asked_method = first(request.headers(), ACCESS_CONTROL_REQUEST_METHOD.as_str());
        if trusted && request.method() == Method::OPTIONS && !asked_method.is_empty() {
            let asked_headers = first(request.headers(), ACCESS_CONTROL_REQUEST_HEADERS.as_str());
            let response = preflight_bytes(&origin, asked_method, asked_headers).map(Body::from);
            return Box::pin(async move { Ok(response) });
        }
        Box::pin(async move {
            let mut response = inner.call(request).await?;
            if !origin.is_empty() {
                let headers = response.headers_mut();
                headers.append(VARY, HeaderValue::from_static("Origin"));
                if trusted {
                    if let Ok(value) = HeaderValue::from_bytes(&origin) {
                        headers.entry(ACCESS_CONTROL_ALLOW_ORIGIN).or_insert(value);
                    }
                    headers
                        .entry(ACCESS_CONTROL_ALLOW_CREDENTIALS)
                        .or_insert(HeaderValue::from_static("true"));
                }
            }
            Ok(response)
        })
    }
}

/// The answer to a trusted origin's preflight.
fn preflight_bytes(origin: &[u8], method: &[u8], asked_headers: &[u8]) -> http::Response<Bytes> {
    let mut response = http::Response::new(Bytes::new());
    *response.status_mut() = StatusCode::NO_CONTENT;
    let headers = response.headers_mut();
    for vary in [
        "Origin",
        "Access-Control-Request-Method",
        "Access-Control-Request-Headers",
    ] {
        headers.append(VARY, HeaderValue::from_static(vary));
    }
    let value = |bytes: &[u8]| HeaderValue::from_bytes(bytes).ok();
    if let Some(origin) = value(origin) {
        headers.insert(ACCESS_CONTROL_ALLOW_ORIGIN, origin);
    }
    headers.insert(
        ACCESS_CONTROL_ALLOW_CREDENTIALS,
        HeaderValue::from_static("true"),
    );
    if let Some(method) = value(method) {
        headers.insert(ACCESS_CONTROL_ALLOW_METHODS, method);
    }
    if !asked_headers.is_empty() {
        if let Some(asked) = value(asked_headers) {
            headers.insert(ACCESS_CONTROL_ALLOW_HEADERS, asked);
        }
    }
    headers.insert(ACCESS_CONTROL_MAX_AGE, HeaderValue::from_static("600"));
    response
}
