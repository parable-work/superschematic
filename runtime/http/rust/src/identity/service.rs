//! The user model's operations over a [`Store`], a [`Config`] and a clock:
//! signing users in and out, resolving a request's session or API key to
//! its principal, and managing users, roles, grants and API keys. Each
//! returns the problem the Go runtime answers with, as an [`ApiError`].

use std::collections::{BTreeMap, HashSet};
use std::fmt;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use http::header::{ORIGIN, SET_COOKIE};
use http::request::Parts;
use http::{HeaderMap, HeaderValue, Method, StatusCode};
use serde::Serialize;
use serde_json::{json, Map, Value};

use crate::access::AccessLog;
use crate::{has_any_permission, ApiError, Principal};

use super::binding::{
    address_matches, check_allowed_addresses, check_allowed_origins, client_ip_from_headers,
    client_ip_from_parts, origin_matches,
};
use super::config::{Config, ConfigError};
use super::cross_origin::{check_cross_origin, request_host};
use super::directory::UserDirectory;
use super::errors::{
    api_key_not_held, cross_origin, field_refusal, forbidden, internal, invalid_credentials,
    invalid_permissions, no_api_keys, no_role_proposals, not_covered, not_held, oauth_session_only,
    pending_approval, proposal_not_pending, session_only, store_error, store_failure,
    unauthenticated, FieldErrors, CODE_UNAUTHORIZED, DISABLED_MESSAGE, EXTERNAL_SESSIONS_MESSAGE,
    NO_PASSWORDS_MESSAGE,
};
use super::external::{ExternalSignIn, ExternalUsers};
use super::invitations::claim_invitations_in;
use super::json;
use super::oauth::{
    ApproveOAuthRequestInput, ConnectedApp, DenyOAuthRequestInput, OAuthDecision, OAuthOptions,
    OAuthRequestView, OAuthServer,
};
use super::oauth_protocol::OAuthAudience;
use super::password::{
    check_password, dummy_hash, hash_password, verify_password, Argon2Params, Verified,
};
use super::permissions::{
    capabilities_of, effective_permissions, narrow_roles, uncovered, uncovered_user,
    valid_permission, Route,
};
use super::store::{
    ApiKey, FirstUser, LoginIdentity, LoginIdentityTrust, NewApiKey, NewRoleProposal, NewSession,
    NewUser, NewUserGrants, Role, RoleProposal, Session, Store, StoreError, User,
    ROLE_PROPOSAL_KIND_GRANT_ROLE, ROLE_PROPOSAL_KIND_UPDATE_ROLE, ROLE_PROPOSAL_STATUS_APPROVED,
    ROLE_PROPOSAL_STATUS_DENIED, ROLE_PROPOSAL_STATUS_PENDING,
};
use super::time::format_rfc3339;
use super::token::{
    api_key_hint, extract_credential, hash_token, is_api_key, is_oauth_access_token, new_api_key,
    new_token, CredentialOutcome, Transport,
};

/// The administration routes' permissions, under the naming key
/// `identity_permission_prefix` (`identity` by default): the prefix, a
/// dot, and one of these.
pub const PERMISSION_USERS_READ: &str = "users.read";
pub const PERMISSION_USERS_WRITE: &str = "users.write";
pub const PERMISSION_ROLES_READ: &str = "roles.read";
pub const PERMISSION_ROLES_WRITE: &str = "roles.write";

/// `identity_permission_prefix`'s default.
pub const DEFAULT_PERMISSION_PREFIX: &str = "identity";

/// The bounds of `createApiKey`'s input (D114): the most characters a
/// key's name holds, and the most permissions a key names.
pub const API_KEY_NAME_MAX_LENGTH: usize = 100;
pub const API_KEY_MAX_PERMISSIONS: usize = 100;

/// The latest a session or an API key ends, in seconds after the Unix
/// epoch: 9999-12-31T23:59:59Z, the last time every store and the wire's
/// RFC 3339 write, however long the config's `sessionTtlSeconds` or
/// `apiKeyMaxTtlSeconds`.
const LATEST_EXPIRY_SECONDS: u64 = 253_402_300_799;

/// The clock sessions are created, expired and touched by.
pub type Clock = Arc<dyn Fn() -> SystemTime + Send + Sync>;

/// The permission rule: whether permissions `held` satisfy a route's
/// `required` list, the router's `Authenticator::permits`.
pub type Permits = Arc<dyn Fn(&[String], &[String]) -> bool + Send + Sync>;

/// The user model's logic. Build one with [`Service::new`], share it in an
/// `Arc`, and mount its handlers (`Service::handler`) and its
/// [`super::IdentityAuthenticator`].
pub struct Service {
    store: Arc<dyn Store>,
    config: Config,
    clock: Clock,
    permits: Permits,
    /// Whether `permits` is a rule of the project's own
    /// ([`Service::with_permits`]).
    own_permits: bool,
    prefix: String,
    routes: Vec<Route>,
    params: Argon2Params,
    dummy: String,
    /// Whether the service takes passwords ([`Service::without_passwords`]).
    passwords: bool,
    registration: Registration,
    api_keys: bool,
    api_key_administration: bool,
    role_review: Option<RoleReview>,
    oauth: Option<OAuthServer>,
    oauth_administration: bool,
    access_log: Option<Arc<dyn AccessLog>>,
    email_confirmation: Option<EmailConfirmation>,
    verifier: Option<Arc<dyn EmailVerifier>>,
    push_devices: Option<Arc<dyn PushDeviceRevoker>>,
    sign_in: Option<Arc<dyn ExternalSignIn>>,
    external_users: Option<Arc<ExternalUsers>>,
    directory: Option<Arc<UserDirectory>>,
}

/// Reviewed role-edits policy (#625): when configured on a [`Service`],
/// `updateRole` and `grantRole` open pending proposals instead of mutating
/// roles or grants directly, and a second caller holding `permission`
/// lists, approves or denies them.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RoleReview {
    pub permission: String,
}

/// How `register` admits a user (D81), as the API's `@userSessions({
/// registration, defaultRoles, firstUser })` declares it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Registration {
    /// Creates the user pending: `register` starts no session, and `login`
    /// refuses them with 403 `pending_approval` until `approve_user`.
    pub approval: bool,
    /// The roles each new user is granted, by name, each created with no
    /// permissions when no role has the name. A pending user holds them
    /// from registration, and they take effect at approval.
    pub default_roles: Vec<String>,
    /// Makes the registration that finds no role grant the first
    /// administrator: active even under `approval`, and holding the role
    /// beside `default_roles`.
    pub first_user: Option<FirstUser>,
}

/// What `register` did: started a session, or, for a user who waits for
/// approval, none (D81).
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Registered {
    Signed(IssuedSession),
    Pending(SessionUser),
}

impl Registered {
    /// The answer of `register` under approval.
    pub fn register_result(&self) -> RegisterResult {
        match self {
            Registered::Signed(issued) => RegisterResult {
                pending: false,
                user: issued.result.user.clone(),
                expires_at: Some(issued.result.expires_at.clone()),
                token: issued.result.token.clone(),
            },
            Registered::Pending(user) => RegisterResult {
                pending: true,
                user: user.clone(),
                expires_at: None,
                token: None,
            },
        }
    }
}

impl fmt::Debug for Service {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Service")
            .field("config", &self.config)
            .field("prefix", &self.prefix)
            .field("routes", &self.routes.len())
            .finish_non_exhaustive()
    }
}

/// An authenticated caller: the user, their roles and permissions, and the
/// session or the API key the request carried.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct IdentityPrincipal {
    pub id: String,
    pub login: String,
    pub name: String,
    /// The user's roles, by name. An API key or OAuth grant made with
    /// permissions holds them narrowed to those ([`narrow_roles`]).
    pub roles: Vec<Role>,
    /// The roles' permissions, without repeats ([`effective_permissions`]).
    pub permissions: Vec<String>,
    /// The session's id, and empty for an API key's or OAuth token's principal.
    pub session_id: String,
    /// The API key's id (D114), and empty for a session's or OAuth token's principal.
    pub api_key_id: String,
    /// The OAuth grant's id (#695), and empty for a session's or API key's principal.
    pub oauth_grant_id: String,
    pub transport: Transport,
    /// When the session signed in, its `createdAt` in epoch milliseconds
    /// (D200); `None` for an API key's or OAuth token's principal, which signs
    /// no one in.
    pub signed_in_at: Option<i64>,
    /// What the external token that authenticated the request says (#1323),
    /// when the project's auth provider signs its users in. The permissions
    /// are then the token's, and the roles and the ids are empty.
    pub external: Option<ExternalToken>,
    /// Whether the user is a guest (#1360): of the request's tenant, by
    /// their membership of it, or by their own row. Read with every request
    /// and kept past none.
    pub guest: bool,
}

/// What an external token says beside whom it is about (#1323).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExternalToken {
    /// The token's claims, `sub` among them, which are the principal's.
    pub claims: Map<String, Value>,
    /// The issuer's grant the token is of.
    pub grant: Option<String>,
}

/// The claim an external caller's principal carries their user's login and
/// name in, beside the token's own claims.
const LOCAL_USER_CLAIM: &str = "localUser";

impl IdentityPrincipal {
    /// The router's [`Principal`]: the user's id as its subject, the roles'
    /// permissions, and claims carrying the login, the name, the session
    /// id, the transport and the roles, and for an API key's or OAuth
    /// token's principal its id (`apiKeyId` or `oauthGrantId`) beside an
    /// empty session id. The claims of a caller an external issuer signed
    /// in (#1323) are the token's own, with `localUser` beside them, the
    /// login and name the user's row has. A guest's principal is a guest's
    /// (#1360).
    pub fn to_principal(&self) -> Principal {
        let principal = self.caller();
        match self.guest {
            true => principal.as_guest(),
            false => principal,
        }
    }

    fn caller(&self) -> Principal {
        if let Some(external) = &self.external {
            let mut principal = Principal::new(self.id.clone(), self.permissions.clone())
                .of_kind(crate::auth::PrincipalKind::User);
            principal.claims = external.claims.clone();
            principal.claims.insert(
                LOCAL_USER_CLAIM.to_owned(),
                json!({"login": self.login, "name": self.name, "transport": self.transport.as_str()}),
            );
            if let Some(grant) = &external.grant {
                principal = principal.with_credential(crate::auth::Credential {
                    kind: crate::auth::CredentialKind::OAuth,
                    id: grant.clone(),
                });
            }
            return principal;
        }
        let mut claims = Map::new();
        claims.insert("login".to_owned(), Value::from(self.login.clone()));
        claims.insert("name".to_owned(), Value::from(self.name.clone()));
        claims.insert("sessionId".to_owned(), Value::from(self.session_id.clone()));
        if !self.api_key_id.is_empty() {
            claims.insert("apiKeyId".to_owned(), Value::from(self.api_key_id.clone()));
        }
        if !self.oauth_grant_id.is_empty() {
            claims.insert(
                "oauthGrantId".to_owned(),
                Value::from(self.oauth_grant_id.clone()),
            );
        }
        claims.insert("transport".to_owned(), Value::from(self.transport.as_str()));
        let roles: Vec<Value> = self
            .roles
            .iter()
            .map(|role| json!({"id": role.id, "name": role.name, "permissions": role.permissions}))
            .collect();
        claims.insert("roles".to_owned(), Value::Array(roles));
        // A user, and the key or OAuth grant it called with, which the access
        // log records (D114, D156, #695).
        let mut principal = Principal::new(self.id.clone(), self.permissions.clone())
            .of_kind(crate::auth::PrincipalKind::User);
        principal.claims = claims;
        if !self.api_key_id.is_empty() {
            principal = principal.with_credential(crate::auth::Credential {
                kind: crate::auth::CredentialKind::ApiKey,
                id: self.api_key_id.clone(),
            });
        } else if !self.oauth_grant_id.is_empty() {
            principal = principal.with_credential(crate::auth::Credential {
                kind: crate::auth::CredentialKind::OAuth,
                id: self.oauth_grant_id.clone(),
            });
        }
        // When the session signed in, which an Approvals requirement's
        // recent-sign-in proof reads (D200); an API key or OAuth grant proves none.
        if let Some(signed_in_at) = self.signed_in_at {
            principal = principal.with_assurance(crate::auth::Assurance {
                signed_in_at: Some(signed_in_at),
                user_verified: false,
            });
        }
        principal
    }

    /// The caller a [`Principal`] the identity runtime made carries, or
    /// `None` for one another authenticator made.
    pub fn from_principal(principal: &Principal) -> Option<IdentityPrincipal> {
        if principal.kind != crate::auth::PrincipalKind::User {
            return None;
        }
        let claims = &principal.claims;
        if let Some(local) = claims.get(LOCAL_USER_CLAIM) {
            let mut claims = claims.clone();
            claims.remove(LOCAL_USER_CLAIM);
            return Some(IdentityPrincipal {
                id: principal.subject.clone(),
                login: local.get("login")?.as_str()?.to_owned(),
                name: local.get("name")?.as_str()?.to_owned(),
                roles: Vec::new(),
                permissions: principal.permissions.clone(),
                session_id: String::new(),
                api_key_id: String::new(),
                oauth_grant_id: String::new(),
                transport: transport_claim(local.get("transport"))?,
                signed_in_at: None,
                external: Some(ExternalToken {
                    claims,
                    grant: principal
                        .credential
                        .as_ref()
                        .map(|credential| credential.id.clone()),
                }),
                guest: principal.guest,
            });
        }
        let text = |key: &str| claims.get(key)?.as_str().map(str::to_owned);
        let transport = transport_claim(claims.get("transport"))?;
        let roles = claims
            .get("roles")?
            .as_array()?
            .iter()
            .map(|role| {
                Some(Role {
                    id: role.get("id")?.as_str()?.to_owned(),
                    name: role.get("name")?.as_str()?.to_owned(),
                    permissions: role
                        .get("permissions")?
                        .as_array()?
                        .iter()
                        .map(|p| p.as_str().map(str::to_owned))
                        .collect::<Option<Vec<_>>>()?,
                })
            })
            .collect::<Option<Vec<_>>>()?;
        let session_id = text("sessionId")?;
        let api_key_id = text("apiKeyId").unwrap_or_default();
        let oauth_grant_id = text("oauthGrantId").unwrap_or_default();
        if session_id.is_empty() && api_key_id.is_empty() && oauth_grant_id.is_empty() {
            return None;
        }
        Some(IdentityPrincipal {
            id: principal.subject.clone(),
            login: text("login")?,
            name: text("name")?,
            roles,
            permissions: principal.permissions.clone(),
            session_id,
            api_key_id,
            oauth_grant_id,
            transport,
            signed_in_at: principal
                .assurance
                .as_ref()
                .and_then(|assurance| assurance.signed_in_at),
            external: None,
            guest: principal.guest,
        })
    }
}

/// The transport a principal's claims name.
fn transport_claim(value: Option<&Value>) -> Option<Transport> {
    match value?.as_str()? {
        "bearer" => Some(Transport::Bearer),
        "cookie" => Some(Transport::Cookie),
        _ => None,
    }
}

/// A time as epoch milliseconds, negative before the epoch.
fn epoch_millis(at: std::time::SystemTime) -> i64 {
    match at.duration_since(std::time::UNIX_EPOCH) {
        Ok(after) => i64::try_from(after.as_millis()).unwrap_or(i64::MAX),
        Err(before) => -i64::try_from(before.duration().as_millis()).unwrap_or(i64::MAX),
    }
}

/// `login`'s input. `session` is `bearer` (also when empty) or `cookie`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct LoginInput {
    pub login: String,
    pub password: String,
    pub session: String,
}

/// `register`'s input: `login`'s, and the display name (the login when
/// empty).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct RegisterInput {
    pub login: String,
    pub name: String,
    pub password: String,
    pub session: String,
}

/// `@userSessions({ emailConfirmation })` (#815): `true` sends a code to
/// an unverified login address; `"trusted"` writes the login's identity
/// entered.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EmailConfirmation {
    Code,
    Trusted,
}

/// What the email confirmation routes run over (#815): the notifier's
/// verification, whose code goes out through the environment's email
/// channel and is held on the login's channel identity. The ORM's
/// `Notifier` is one.
#[async_trait::async_trait]
pub trait EmailVerifier: Send + Sync + 'static {
    /// Sends a code to the identity's address.
    async fn start_verification(
        &self,
        identity: &str,
    ) -> Result<(), Box<dyn std::error::Error + Send + Sync>>;
    /// Checks a code given in the app; answers whether it verified.
    async fn confirm_identity(
        &self,
        identity: &str,
        code: &str,
    ) -> Result<bool, Box<dyn std::error::Error + Send + Sync>>;
}

/// Revokes push devices bound to a session or principal on sign-out, session
/// revocation, password change/reset, or user disable (#932). Implemented by
/// the ORM's `Notifier`.
#[async_trait::async_trait]
pub trait PushDeviceRevoker: Send + Sync + 'static {
    async fn revoke_session_push_devices(
        &self,
        session_id: &str,
    ) -> Result<usize, Box<dyn std::error::Error + Send + Sync>>;
    async fn revoke_principal_push_devices(
        &self,
        principal_id: &str,
        keep_session_id: Option<&str>,
    ) -> Result<usize, Box<dyn std::error::Error + Send + Sync>>;
}

/// `confirmEmail`'s input (#815).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ConfirmEmailInput {
    pub code: String,
}

impl Input for ConfirmEmailInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [code] = input_members(value, ["code"])?;
        Ok(ConfirmEmailInput {
            code: string_member(code, "code")?,
        })
    }
}

/// `changePassword`'s input.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChangePasswordInput {
    pub current: String,
    pub password: String,
}

/// `createUser`'s input. `password` is required, and refused by a service
/// without passwords ([`Service::without_passwords`]), which reads a body of
/// `login` and `name` alone.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct CreateUserInput {
    pub login: String,
    pub name: String,
    pub password: String,
}

/// `createUser`'s body on a service without passwords.
pub(crate) struct NewUserInput {
    pub(crate) login: String,
    pub(crate) name: String,
}

impl Input for NewUserInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [login, name] = input_members(value, ["login", "name"])?;
        Ok(NewUserInput {
            login: string_member(login, "login")?,
            name: string_member(name, "name")?,
        })
    }
}

/// `setUserPassword`'s input.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct SetPasswordInput {
    pub password: String,
}

/// `createRole`'s and `updateRole`'s input.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct RoleInput {
    pub name: String,
    pub permissions: Vec<String>,
}

/// `createApiKey`'s input (D114).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct CreateApiKeyInput {
    pub name: String,
    /// How long the key lasts. `None` means the config's
    /// `apiKeyMaxTtlSeconds`, which also bounds it.
    pub expires_in_seconds: Option<i64>,
    /// The permissions the key names. `None` means every permission its
    /// user holds.
    pub permissions: Option<Vec<String>>,
    /// The browser origins the key accepts (`Origin` header). `None` means
    /// no origin restriction.
    pub allowed_origins: Option<Vec<String>>,
    /// The IPv4/IPv6 addresses or CIDRs the key accepts. `None` means no
    /// address restriction.
    pub allowed_addresses: Option<Vec<String>>,
}

/// Reads an input from its JSON body as every identity runtime reads one:
/// an object, members matched by name exactly, any other member refused,
/// null as absent.
pub trait Input: Sized {
    fn from_json(value: &Value) -> Result<Self, String>;
}

fn input_members<'a, const N: usize>(
    value: &'a Value,
    names: [&str; N],
) -> Result<[Option<&'a Value>; N], String> {
    let object = json::object(value, "the body")?;
    let values = json::members(object, &names)?;
    let mut out = [None; N];
    out.copy_from_slice(&values);
    Ok(out)
}

fn string_member(value: Option<&Value>, member: &str) -> Result<String, String> {
    value.map_or(Ok(String::new()), |v| json::string(v, member))
}

impl Input for LoginInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [login, password, session] = input_members(value, ["login", "password", "session"])?;
        Ok(LoginInput {
            login: string_member(login, "login")?,
            password: string_member(password, "password")?,
            session: string_member(session, "session")?,
        })
    }
}

impl Input for RegisterInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [login, name, password, session] =
            input_members(value, ["login", "name", "password", "session"])?;
        Ok(RegisterInput {
            login: string_member(login, "login")?,
            name: string_member(name, "name")?,
            password: string_member(password, "password")?,
            session: string_member(session, "session")?,
        })
    }
}

impl Input for ChangePasswordInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [current, password] = input_members(value, ["current", "password"])?;
        Ok(ChangePasswordInput {
            current: string_member(current, "current")?,
            password: string_member(password, "password")?,
        })
    }
}

impl Input for CreateUserInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [login, name, password] = input_members(value, ["login", "name", "password"])?;
        Ok(CreateUserInput {
            login: string_member(login, "login")?,
            name: string_member(name, "name")?,
            password: string_member(password, "password")?,
        })
    }
}

impl Input for SetPasswordInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [password] = input_members(value, ["password"])?;
        Ok(SetPasswordInput {
            password: string_member(password, "password")?,
        })
    }
}

impl Input for RoleInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [name, permissions] = input_members(value, ["name", "permissions"])?;
        Ok(RoleInput {
            name: string_member(name, "name")?,
            permissions: permissions
                .map(|v| json::strings(v, "permissions"))
                .transpose()?
                .unwrap_or_default(),
        })
    }
}

impl Input for CreateApiKeyInput {
    fn from_json(value: &Value) -> Result<Self, String> {
        let [name, expires, permissions, allowed_origins, allowed_addresses] = input_members(
            value,
            [
                "name",
                "expiresInSeconds",
                "permissions",
                "allowedOrigins",
                "allowedAddresses",
            ],
        )?;
        Ok(CreateApiKeyInput {
            name: string_member(name, "name")?,
            expires_in_seconds: expires
                .map(|v| json::int64(v, "expiresInSeconds"))
                .transpose()?,
            permissions: permissions
                .map(|v| json::strings(v, "permissions"))
                .transpose()?,
            allowed_origins: allowed_origins
                .map(|v| json::strings(v, "allowedOrigins"))
                .transpose()?,
            allowed_addresses: allowed_addresses
                .map(|v| json::strings(v, "allowedAddresses"))
                .transpose()?,
        })
    }
}

/// `register`'s result under approval (D81): pending and no session, or a
/// session as [`LoginResult`] has one.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct RegisterResult {
    pub pending: bool,
    pub user: SessionUser,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub token: Option<String>,
}

/// `login`'s and `register`'s result: the user, when the session ends, and
/// the token, which a cookie session does not answer.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct LoginResult {
    pub user: SessionUser,
    /// RFC 3339, in UTC.
    pub expires_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub token: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct SessionUser {
    pub id: String,
    pub login: String,
    pub name: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct RoleRef {
    pub id: String,
    pub name: String,
}

/// `me`'s result.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct CurrentUser {
    pub user: SessionUser,
    pub roles: Vec<RoleRef>,
    pub permissions: Vec<String>,
}

/// `capabilities`' result: for each operation an end user may call, by its
/// OpenAPI operation id, whether the route admits the caller.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Capabilities {
    pub operations: BTreeMap<String, bool>,
}

/// An active session as `listSessions` answers one (#656), the contract's
/// `IdentitySession`: never its token or its hash.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct IdentitySession {
    pub id: String,
    pub created_at: String,
    pub expires_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_seen_at: Option<String>,
    pub current: bool,
}

/// A user as the administration routes answer one.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct IdentityUser {
    pub id: String,
    pub login: String,
    pub name: String,
    pub disabled: bool,
    pub pending: bool,
    pub roles: Vec<RoleRef>,
}

/// A role as the administration routes answer one.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct IdentityRole {
    pub id: String,
    pub name: String,
    pub permissions: Vec<String>,
}

/// A role edit or role grant proposal as the administration routes answer
/// one (#625), the contract's `RoleProposal`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct IdentityRoleProposal {
    pub id: String,
    pub kind: String,
    pub status: String,
    pub role_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub user_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub permissions: Option<Vec<String>>,
    pub proposed_by: String,
    pub proposed_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub decided_by: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub decided_at: Option<String>,
}

/// An API key as the lists answer one (D114), the contract's `ApiKey`:
/// never its token or its hash.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct IdentityApiKey {
    pub id: String,
    pub name: String,
    /// Trailing characters of the minted token; absent when the store has
    /// no hint column or the row predates hints.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub token_hint: Option<String>,
    /// Absent, never null, for a key that holds every permission its user
    /// does; a list, an empty one included, is written.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub permissions: Option<Vec<String>>,
    /// Absent when the key is not bound to specific browser origins.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub allowed_origins: Option<Vec<String>>,
    /// Absent when the key is not bound to specific IP addresses or CIDRs.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub allowed_addresses: Option<Vec<String>>,
    /// RFC 3339, in UTC, as [`LoginResult`]'s `expires_at` is, and so are
    /// the times after it.
    pub created_at: String,
    pub expires_at: String,
    /// Absent until the key's first request.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_used_at: Option<String>,
}

/// `createApiKey`'s and `rotateApiKey`'s result (D114), the contract's
/// `CreatedApiKey`: the one time the key's token is shown.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CreatedApiKey {
    pub id: String,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub token_hint: Option<String>,
    /// Absent as [`IdentityApiKey`]'s is.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub permissions: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub allowed_origins: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub allowed_addresses: Option<Vec<String>>,
    pub created_at: String,
    pub expires_at: String,
    pub token: String,
}

/// A session `login` or `register` created: the result the route answers,
/// and the token and transport the cookie is set from.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct IssuedSession {
    pub result: LoginResult,
    pub token: String,
    pub transport: Transport,
    pub session_id: String,
    pub expires_at: SystemTime,
}

fn role_refs(roles: &[Role]) -> Vec<RoleRef> {
    roles
        .iter()
        .map(|role| RoleRef {
            id: role.id.clone(),
            name: role.name.clone(),
        })
        .collect()
}

fn identity_user(user: User) -> IdentityUser {
    IdentityUser {
        roles: role_refs(&user.roles),
        id: user.id,
        login: user.login,
        name: user.name,
        disabled: user.disabled,
        pending: user.pending,
    }
}

fn identity_role(role: Role) -> IdentityRole {
    IdentityRole {
        id: role.id,
        name: role.name,
        permissions: role.permissions,
    }
}

fn identity_role_proposal(proposal: RoleProposal) -> IdentityRoleProposal {
    IdentityRoleProposal {
        id: proposal.id,
        kind: proposal.kind,
        status: proposal.status,
        role_id: proposal.role_id,
        user_id: proposal.user_id,
        name: proposal.role_name,
        permissions: proposal.permissions,
        proposed_by: proposal.proposed_by,
        proposed_at: format_rfc3339(proposal.proposed_at),
        decided_by: proposal.decided_by,
        decided_at: proposal.decided_at.map(format_rfc3339),
    }
}

fn identity_api_key(key: ApiKey) -> IdentityApiKey {
    IdentityApiKey {
        id: key.id,
        name: key.name,
        token_hint: key.token_hint,
        permissions: key.permissions,
        allowed_origins: key.allowed_origins,
        allowed_addresses: key.allowed_addresses,
        created_at: format_rfc3339(key.created_at),
        expires_at: format_rfc3339(key.expires_at),
        last_used_at: key.last_used_at.map(format_rfc3339),
    }
}

fn created_api_key(key: ApiKey, token: String) -> CreatedApiKey {
    CreatedApiKey {
        id: key.id,
        name: key.name,
        token_hint: key.token_hint,
        permissions: key.permissions,
        allowed_origins: key.allowed_origins,
        allowed_addresses: key.allowed_addresses,
        created_at: format_rfc3339(key.created_at),
        expires_at: format_rfc3339(key.expires_at),
        token,
    }
}

fn identity_session(session: Session, current_session_id: &str) -> IdentitySession {
    IdentitySession {
        current: session.id == current_session_id,
        id: session.id,
        created_at: format_rfc3339(session.created_at),
        expires_at: format_rfc3339(session.expires_at),
        last_seen_at: session.last_seen_at.map(format_rfc3339),
    }
}

/// Refuses a caller an API key or OAuth token authenticated, with 403
/// `forbidden` (D114, #695). Neither acts on its own account.
fn require_session(caller: &IdentityPrincipal) -> Result<(), ApiError> {
    if !caller.api_key_id.is_empty() {
        return Err(session_only());
    }
    if !caller.oauth_grant_id.is_empty() {
        return Err(oauth_session_only());
    }
    Ok(())
}

/// When what starts at `now` and lasts `ttl` ends: no later than
/// [`LATEST_EXPIRY_SECONDS`].
fn expiry(now: SystemTime, ttl: Duration) -> SystemTime {
    let latest = UNIX_EPOCH + Duration::from_secs(LATEST_EXPIRY_SECONDS);
    now.checked_add(ttl).map_or(latest, |t| t.min(latest))
}

/// `t` to the millisecond, which both dialects keep, so an answer is what
/// the row holds.
fn to_millisecond(t: SystemTime) -> SystemTime {
    let beyond = t
        .duration_since(UNIX_EPOCH)
        .map_or(0, |after| after.subsec_nanos() % 1_000_000);
    t.checked_sub(Duration::from_nanos(u64::from(beyond)))
        .unwrap_or(t)
}

/// A login's transport: bearer when empty.
fn transport_of(session: &str, errors: &mut FieldErrors) -> Transport {
    match session {
        "" | "bearer" => Transport::Bearer,
        "cookie" => Transport::Cookie,
        _ => {
            errors.add("session", "enum", r#"session must be "bearer" or "cookie""#);
            Transport::Bearer
        }
    }
}

fn check_password_field(errors: &mut FieldErrors, field: &str, password: &str) {
    if password.is_empty() {
        errors.add(field, "required", format!("{field} is required"));
    } else if let Err(reason) = check_password(password) {
        errors.add(field, "length", reason);
    }
}

fn check_login_field(errors: &mut FieldErrors, login: &str) {
    if login.is_empty() {
        errors.add("login", "required", "login is required");
    }
}

/// How long ago `then` was, zero when it is not before `now`.
fn since(now: SystemTime, then: SystemTime) -> Duration {
    now.duration_since(then).unwrap_or(Duration::ZERO)
}

/// Runs a password hash or verify on the blocking pool, so its cost does
/// not hold an executor thread, and where it stands when no tokio runtime
/// runs the caller: a host that polls a request's future itself (D116).
async fn blocking<T, F>(work: F) -> Result<T, ApiError>
where
    T: Send + 'static,
    F: FnOnce() -> T + Send + 'static,
{
    if tokio::runtime::Handle::try_current().is_err() {
        return Ok(work());
    }
    tokio::task::spawn_blocking(work)
        .await
        .map_err(|err| internal(&err))
}

impl Service {
    /// A service over `store` with `config`, which it validates. It hashes
    /// the dummy password an unknown login verifies against, at the
    /// config's cost.
    pub fn new(store: Arc<dyn Store>, config: Config) -> Result<Service, ConfigError> {
        config.validate()?;
        // A generated Rust router takes each route's limit from its
        // operation table, so this server cannot run with other limits; it
        // says so, where one that ignored the member would run with limits
        // its config says are off.
        if config.relaxes_rate_limits() {
            return Err(ConfigError(
                "rateLimits raises the session routes' rate limits or turns them off (#1039), which a TypeScript server does and a Rust server does not yet; remove it from this server's identity config"
                    .to_owned(),
            ));
        }
        let params = config.argon2_params();
        let dummy = dummy_hash(params).map_err(|err| ConfigError(err.to_string()))?;
        Ok(Service {
            store,
            config,
            clock: Arc::new(SystemTime::now),
            permits: Arc::new(|held: &[String], required: &[String]| {
                has_any_permission(held, required)
            }),
            own_permits: false,
            prefix: DEFAULT_PERMISSION_PREFIX.to_owned(),
            routes: Vec::new(),
            params,
            dummy,
            passwords: true,
            registration: Registration::default(),
            api_keys: false,
            api_key_administration: false,
            role_review: None,
            oauth: None,
            oauth_administration: false,
            access_log: None,
            email_confirmation: None,
            verifier: None,
            push_devices: None,
            sign_in: None,
            external_users: None,
            directory: None,
        })
    }

    /// The service without passwords, as the API's `@userSessions({
    /// passwords: false })` declares it: it checks no password and stores
    /// none, for a server that verifies who a person is itself and starts
    /// their session with [`Service::issue_session`]. `login`, `register`,
    /// `changePassword`, `setUserPassword` and [`Service::reset_password`]
    /// refuse with 403 `forbidden` whatever a user's credential holds,
    /// `createUser` makes a user with no password, and [`Service::routes`]
    /// leaves their routes out.
    #[must_use]
    pub fn without_passwords(mut self) -> Service {
        self.passwords = false;
        self
    }

    /// Whether the service takes passwords
    /// ([`Service::without_passwords`]).
    pub fn passwords(&self) -> bool {
        self.passwords
    }

    /// Refuses with 403 `forbidden` on a service that takes no passwords
    /// ([`Service::without_passwords`]).
    pub fn require_passwords(&self) -> Result<(), ApiError> {
        if self.passwords {
            return Ok(());
        }
        Err(forbidden(NO_PASSWORDS_MESSAGE))
    }

    /// The service with how `register` admits users (D81). It refuses a
    /// registration a store could not write: an empty role name, or a first
    /// administrator without a role or with no permission or one of the
    /// wrong form.
    pub fn with_registration(mut self, registration: Registration) -> Result<Service, ConfigError> {
        if registration.default_roles.iter().any(String::is_empty) {
            return Err(ConfigError("a default role has no name".to_owned()));
        }
        if let Some(first) = &registration.first_user {
            if first.role.is_empty() || first.permissions.is_empty() {
                return Err(ConfigError(
                    "the first administrator needs a role and at least one permission".to_owned(),
                ));
            }
            if let Some(bad) = first.permissions.iter().find(|p| !valid_permission(p)) {
                return Err(ConfigError(format!(
                    "the first administrator's permission {bad:?} is not dotted segments of letters, digits, '_' and '-'"
                )));
            }
        }
        self.registration = registration;
        Ok(self)
    }

    /// How `register` admits users.
    pub fn registration(&self) -> &Registration {
        &self.registration
    }

    /// The service with the session set's API key operations turned on
    /// (D114), as the API's `@userSessions({ apiKeys: true })` declares
    /// them: `createApiKey`, `listApiKeys`, `rotateApiKey` and
    /// `revokeApiKey`, which [`Service::routes`] leaves out without it. A
    /// request authenticates with an API key whether they are on or not,
    /// whenever the store has the table.
    #[must_use]
    pub fn with_api_keys(mut self) -> Service {
        self.api_keys = true;
        self
    }

    /// The service with the administration set's API key operations turned
    /// on (D114), as the API's `@userAdministration({ apiKeys: true })`
    /// declares them: `listUserApiKeys` and `revokeUserApiKey`, which
    /// [`Service::routes`] leaves out without it.
    #[must_use]
    pub fn with_api_key_administration(mut self) -> Service {
        self.api_key_administration = true;
        self
    }

    /// Whether the session set's API key operations are turned on
    /// ([`Service::with_api_keys`]).
    pub fn api_keys(&self) -> bool {
        self.api_keys
    }

    /// Whether the administration set's API key operations are turned on
    /// ([`Service::with_api_key_administration`]).
    pub fn api_key_administration(&self) -> bool {
        self.api_key_administration
    }

    /// Enables reviewed role edits and grants (#625). When configured,
    /// `updateRole` and `grantRole` open pending proposals instead of
    /// mutating directly, and a second caller holding `review.permission`
    /// lists, approves or denies them.
    pub fn with_role_review(mut self, review: RoleReview) -> Result<Service, ConfigError> {
        if !valid_permission(&review.permission) {
            return Err(ConfigError(format!(
                "the role review permission {:?} is not dotted segments of letters, digits, '_' and '-'",
                review.permission
            )));
        }
        self.role_review = Some(review);
        Ok(self)
    }

    /// The reviewed role-edits policy, if configured.
    pub fn role_review(&self) -> Option<&RoleReview> {
        self.role_review.as_ref()
    }

    /// Turns on the API's OAuth 2.1 authorization server (#695), as
    /// `@userSessions({ oauth })` declares it.
    pub fn with_oauth(mut self, options: OAuthOptions) -> Result<Service, ConfigError> {
        self.oauth = Some(OAuthServer::new(options)?);
        Ok(self)
    }

    /// The path on the API's own origin that signs a person in, as
    /// `@userSessions({ passwords: false, oauth: { signInPath } })` declares
    /// it. The runtime's consent page sends a browser with no session there
    /// with `?return_to=<path>`, the consent page's own path on this origin.
    /// It follows [`Service::with_oauth`] and [`Service::without_passwords`],
    /// and refuses a value that is no path on this origin.
    pub fn with_oauth_sign_in_path(
        mut self,
        path: impl Into<String>,
    ) -> Result<Service, ConfigError> {
        if self.passwords {
            return Err(ConfigError(
                "oauth: signInPath needs without_passwords, without which the consent page has a sign-in form of its own"
                    .to_owned(),
            ));
        }
        let Some(oauth) = self.oauth.take() else {
            return Err(ConfigError("oauth: signInPath needs with_oauth".to_owned()));
        };
        self.oauth = Some(oauth.with_sign_in_path(path.into())?);
        Ok(self)
    }

    /// Turns on the administration set's OAuth grant operations (#695), as
    /// `@userAdministration({ oauth: true })` declares them.
    #[must_use]
    pub fn with_oauth_administration(mut self) -> Service {
        self.oauth_administration = true;
        self
    }

    /// Sets the access log where OAuth grant creation and revocation are
    /// recorded (D156, #695).
    #[must_use]
    pub fn with_access_log(mut self, log: Arc<dyn AccessLog>) -> Service {
        self.access_log = Some(log);
        self
    }

    /// Turns on the email confirmation routes (#815), as
    /// `@userSessions({ emailConfirmation })` declares them:
    /// `sendEmailConfirmation` and `confirmEmail`, over the verifier
    /// [`Service::with_verifier`] gives. A login that is an email address is
    /// written as its user's email identity whenever the store has the
    /// table: entered under [`EmailConfirmation::Trusted`], unverified
    /// otherwise.
    #[must_use]
    pub fn with_email_confirmation(mut self, mode: EmailConfirmation) -> Service {
        self.email_confirmation = Some(mode);
        self.bind_external_users();
        self
    }

    /// The notifier the email confirmation routes send and check their code
    /// through (#815).
    #[must_use]
    pub fn with_verifier(mut self, verifier: Arc<dyn EmailVerifier>) -> Service {
        self.verifier = Some(verifier);
        self
    }

    /// Wires a [`PushDeviceRevoker`] so sign-out, session revocation, password
    /// changes/resets, and user disable revoke bound push devices (#932).
    #[must_use]
    pub fn with_push_device_revoker(mut self, revoker: Arc<dyn PushDeviceRevoker>) -> Service {
        self.push_devices = Some(revoker);
        self.bind_external_users();
        self
    }

    /// Whether the email confirmation routes are turned on
    /// ([`Service::with_email_confirmation`], #815).
    pub fn email_confirmation(&self) -> bool {
        self.email_confirmation.is_some()
    }

    /// The trust a login's email identity is written with (#815).
    pub fn identity_trust(&self) -> LoginIdentityTrust {
        match self.email_confirmation {
            Some(EmailConfirmation::Trusted) => LoginIdentityTrust::Entered,
            _ => LoginIdentityTrust::Unverified,
        }
    }

    /// The OAuth 2.1 authorization server, when enabled via
    /// [`Service::with_oauth`].
    pub fn oauth(&self) -> Option<&OAuthServer> {
        self.oauth.as_ref()
    }

    /// Whether the administration set's OAuth grant operations are turned on
    /// ([`Service::with_oauth_administration`]).
    pub fn oauth_administration(&self) -> bool {
        self.oauth_administration
    }

    /// The access log attached via [`Service::with_access_log`].
    pub fn access_log(&self) -> Option<&Arc<dyn AccessLog>> {
        self.access_log.as_ref()
    }

    pub(crate) fn now_time(&self) -> SystemTime {
        self.now()
    }

    pub(crate) fn route_permissions(&self) -> Vec<String> {
        self.routes
            .iter()
            .flat_map(|route| route.permissions.iter().cloned())
            .collect()
    }

    pub(crate) fn require_permission(
        &self,
        caller: &IdentityPrincipal,
        name: &str,
    ) -> Result<(), ApiError> {
        self.require(caller, name)
    }

    /// The service with the clock sessions are created, expired and touched
    /// by.
    #[must_use]
    pub fn with_clock(mut self, clock: Clock) -> Service {
        self.clock = clock;
        self.bind_external_users();
        self
    }

    /// The service whose users `sign_in` signs in (#1323), which the
    /// project's auth provider makes. The service then authenticates with
    /// it alone: it refuses a session, an API key and an OAuth token of its
    /// own. The store needs the `UserExternalIdentity` table, and for a
    /// sign-in with a [`ExternalSignIn::directory`] the columns the
    /// directory sync writes.
    pub fn with_external_sign_in(
        mut self,
        sign_in: Arc<dyn ExternalSignIn>,
    ) -> Result<Service, ConfigError> {
        if !self.store.has_external_identities() {
            return Err(ConfigError(
                "signing users in with an external issuer needs the UserExternalIdentity table, which the store's identity descriptor does not name"
                    .to_owned(),
            ));
        }
        if sign_in.directory().is_some() {
            UserDirectory::new(Arc::clone(&self.store), sign_in.as_ref())?;
        }
        self.sign_in = Some(sign_in);
        self.bind_external_users();
        Ok(self)
    }

    /// Makes the external users over what the service is built with so far.
    fn bind_external_users(&mut self) {
        self.external_users = self.sign_in.as_ref().map(|sign_in| {
            Arc::new(ExternalUsers::new(
                Arc::clone(&self.store),
                sign_in.as_ref(),
                self.identity_trust(),
                Arc::clone(&self.clock),
            ))
        });
        // with_external_sign_in refused a sign-in whose directory the store
        // cannot keep, so a failure here is a sign-in without one.
        self.directory = self
            .sign_in
            .as_ref()
            .and_then(|sign_in| UserDirectory::new(Arc::clone(&self.store), sign_in.as_ref()).ok())
            .map(|directory| {
                let directory = directory
                    .with_identity_trust(self.identity_trust())
                    .with_clock(Arc::clone(&self.clock));
                Arc::new(match &self.push_devices {
                    Some(revoker) => directory.with_push_device_revoker(Arc::clone(revoker)),
                    None => directory,
                })
            });
    }

    /// The users and teams the issuer's directory keeps, when it creates the
    /// users (#1323).
    pub fn directory(&self) -> Option<&Arc<UserDirectory>> {
        self.directory.as_ref()
    }

    /// The users an external issuer signs in (#1323), `None` when the
    /// service's own sessions and keys do.
    pub fn external_users(&self) -> Option<&Arc<ExternalUsers>> {
        self.external_users.as_ref()
    }

    /// The service with the permission rule capabilities and the
    /// administration routes admit callers by, for a project whose router
    /// runs another than [`has_any_permission`]. [`super::IdentityAuthenticator`]
    /// answers the router's `permits` with it too.
    #[must_use]
    pub fn with_permits(mut self, permits: Permits) -> Service {
        self.permits = permits;
        self.own_permits = true;
        self
    }

    /// Whether the service's permission rule is the project's own, given
    /// by [`Service::with_permits`], rather than [`has_any_permission`].
    pub fn has_own_permits(&self) -> bool {
        self.own_permits
    }

    /// The service with `identity_permission_prefix`, the prefix of the
    /// administration routes' permissions.
    pub fn with_permission_prefix(mut self, prefix: &str) -> Result<Service, ConfigError> {
        if !valid_permission(prefix) {
            return Err(ConfigError(format!(
                "the permission prefix {prefix:?} is not dotted segments of letters, digits, '_' and '-'"
            )));
        }
        prefix.clone_into(&mut self.prefix);
        Ok(self)
    }

    /// The service with the route requirements of every operation of the
    /// API, which `capabilities` answers for. A server lists the API key
    /// operations among them only when its API declares them.
    #[must_use]
    pub fn with_routes(mut self, routes: Vec<Route>) -> Service {
        self.routes = routes;
        self
    }

    /// The config the service runs with.
    pub fn config(&self) -> &Config {
        &self.config
    }

    /// The store the service runs over.
    pub fn store(&self) -> &Arc<dyn Store> {
        &self.store
    }

    /// The full name of an administration permission
    /// ([`PERMISSION_USERS_READ`], ...) under the service's prefix.
    pub fn permission(&self, name: &str) -> String {
        format!("{}.{name}", self.prefix)
    }

    /// Whether permissions `held` satisfy `required`, by the service's rule.
    pub fn permits(&self, held: &[String], required: &[String]) -> bool {
        (self.permits)(held, required)
    }

    fn now(&self) -> SystemTime {
        (self.clock)()
    }

    async fn verify(&self, phc: String, password: &str) -> Result<Option<Verified>, ApiError> {
        let password = password.to_owned();
        let params = self.params;
        blocking(move || verify_password(&phc, &password, params).ok()).await
    }

    async fn hash(&self, password: &str) -> Result<String, ApiError> {
        let password = password.to_owned();
        let params = self.params;
        blocking(move || hash_password(&password, params))
            .await?
            .map_err(|err| internal(&err))
    }

    /// Signs a user in: verifies the password and creates a session. Every
    /// failure (an unknown login, a login the scalar refuses, a user with
    /// no password, a wrong one, a disabled user) is 401
    /// `invalid_credentials` after a verify of the same cost, so neither
    /// the answer nor its timing tells which. A user whose password
    /// verifies and who waits for approval is 403 `pending_approval`
    /// (D81). A hash at another cost is written again at the config's.
    pub async fn login(&self, input: &LoginInput) -> Result<IssuedSession, ApiError> {
        self.require_passwords()?;
        let mut errors = FieldErrors::default();
        let transport = transport_of(&input.session, &mut errors);
        check_login_field(&mut errors, &input.login);
        check_password_field(&mut errors, "password", &input.password);
        errors.check()?;

        let record = match self.store.find_login(&input.login).await {
            Ok(record) => record,
            Err(StoreError::NotFound | StoreError::InvalidLogin { .. }) => {
                self.verify(self.dummy.clone(), &input.password).await?;
                return Err(invalid_credentials());
            }
            Err(err) => return Err(store_failure(err)),
        };
        if record.password_hash.is_empty() {
            self.verify(self.dummy.clone(), &input.password).await?;
            return Err(invalid_credentials());
        }
        let verified = self
            .verify(record.password_hash.clone(), &input.password)
            .await?;
        let Some(Verified { ok: true, rehash }) = verified else {
            return Err(invalid_credentials());
        };
        if record.user.disabled {
            return Err(invalid_credentials());
        }
        if record.user.pending {
            return Err(pending_approval());
        }
        if rehash {
            let hash = self.hash(&input.password).await?;
            self.store
                .rehash_password(&record.user.id, &record.password_hash, &hash)
                .await
                .map_err(store_failure)?;
        }
        // A user created before the channel identity table was, or whose
        // login changed, has their login's email identity written now (#815).
        self.keep_login_identity(&record.user.id).await?;
        self.claim_confirmed(&record.user.id, None, None).await;
        self.issue(&record.user, transport).await
    }

    /// Starts a session for the user with the id `user_id`, as `login` does
    /// once the password verifies: it is for server code that has verified
    /// who the person is itself, at an identity provider for one. It reads
    /// and writes no password and ends no other session, and writes the
    /// login's channel identity as a login does (#815). A cookie session's
    /// token goes into the `Set-Cookie` value [`Config::session_cookie`]
    /// answers.
    ///
    /// It has no caller to authorize, so no route may reach it with a user
    /// id the request chose. An unknown user is 404 `not_found`, a disabled
    /// one 403 `forbidden`, and one who waits for approval 403
    /// `pending_approval` (D81). A service whose auth provider signs its
    /// users in ([`Service::with_external_sign_in`]) accepts no session of
    /// its own, so it refuses with 403 `forbidden`.
    pub async fn issue_session(
        &self,
        user_id: &str,
        transport: Transport,
    ) -> Result<IssuedSession, ApiError> {
        if self.sign_in.is_some() {
            return Err(forbidden(EXTERNAL_SESSIONS_MESSAGE));
        }
        // As `login` does, without the roles, which a tenant's request
        // reads.
        let user = self
            .store
            .find_credential(user_id)
            .await
            .map_err(|err| store_error(err, "User"))?
            .user;
        if user.disabled {
            return Err(forbidden(DISABLED_MESSAGE));
        }
        if user.pending {
            return Err(pending_approval());
        }
        self.keep_login_identity(&user.id).await?;
        self.claim_confirmed(&user.id, None, None).await;
        self.issue(&user, transport).await
    }

    /// The id of the user whose login is `login`, and `None` for a login of
    /// no user, one the login scalar refuses included. It has no caller to
    /// authorize: it is for server code that has verified the login itself,
    /// such as a sign-in callback about to call [`Service::issue_session`].
    pub async fn user_of_login(&self, login: &str) -> Result<Option<String>, ApiError> {
        match self.store.find_login(login).await {
            Ok(record) => Ok(Some(record.user.id)),
            Err(StoreError::NotFound | StoreError::InvalidLogin { .. }) => Ok(None),
            Err(err) => Err(store_failure(err)),
        }
    }

    /// The user's live email identity for their login, written with the
    /// service's trust when they have none (#815); `None` when the store
    /// keeps no channel identities or the login is no email address.
    async fn login_identity(&self, user_id: &str) -> Result<Option<LoginIdentity>, StoreError> {
        if !self.store.has_login_identities() {
            return Ok(None);
        }
        self.store
            .login_identity(user_id, self.identity_trust(), self.now())
            .await
    }

    /// Writes the login's email identity of a user who signs in and has none
    /// (#815). A sign-in in no tenant keeps none when the table is a
    /// tenant's (#923): the user's next one in a tenant writes it there.
    async fn keep_login_identity(&self, user_id: &str) -> Result<(), ApiError> {
        match self.login_identity(user_id).await {
            Ok(_) | Err(StoreError::NoTenant) => Ok(()),
            Err(err) => Err(store_failure(err)),
        }
    }

    /// Updates a user's login atomically and syncs their login-owned email
    /// channel identity (#815). Changing to the same normalised login is a
    /// no-op; a taken login is 409 `conflict`; an invalid login is 400
    /// `bad_request`; an unknown user is 404 `not_found`. Outside a tenant, a
    /// change whose channel identity is a tenant's row is 403 `forbidden`.
    pub async fn change_login(&self, user_id: &str, new_login: &str) -> Result<User, ApiError> {
        let mut errors = FieldErrors::default();
        check_login_field(&mut errors, new_login);
        errors.check()?;
        match self
            .store
            .change_login(user_id, new_login, self.identity_trust(), self.now())
            .await
        {
            Ok(user) => Ok(user),
            Err(StoreError::InvalidLogin { reason, .. }) => {
                Err(field_refusal("login", "parse", reason))
            }
            Err(err) => Err(store_error(err, "User")),
        }
    }

    /// The caller's login identity for the email confirmation routes
    /// (#815): the caller is signed in with a session, not an API key or an
    /// OAuth token (403), and their login is an email address the store
    /// keeps an identity for (404).
    async fn own_login_identity(
        &self,
        caller: &IdentityPrincipal,
    ) -> Result<(LoginIdentity, Arc<dyn EmailVerifier>), ApiError> {
        if caller.id.is_empty() {
            return Err(unauthenticated());
        }
        require_session(caller)?;
        if self.email_confirmation.is_none() {
            return Err(ApiError::not_found(
                "Email confirmation is not available: this API serves none",
            ));
        }
        let identity = match self.login_identity(&caller.id).await {
            Ok(identity) => identity,
            Err(StoreError::NotFound) => return Err(unauthenticated()),
            Err(err) => return Err(store_failure(err)),
        };
        let Some(identity) = identity else {
            return Err(ApiError::not_found(
                "The caller's login is not an email address the database keeps an identity for",
            ));
        };
        let Some(verifier) = self.verifier.clone() else {
            return Err(internal(
                &"email confirmation needs a verifier, the notifier that sends its code (Service::with_verifier)",
            ));
        };
        Ok((identity, verifier))
    }

    /// Sends a six-digit code to the caller's login address through the
    /// email channel (#815), held on the login's channel identity, which is
    /// written when the caller has none. An address already verified is
    /// sent nothing.
    pub async fn send_email_confirmation(
        &self,
        caller: &IdentityPrincipal,
    ) -> Result<(), ApiError> {
        let (identity, verifier) = self.own_login_identity(caller).await?;
        if identity.trust == "verified" {
            return Ok(());
        }
        verifier
            .start_verification(&identity.id)
            .await
            .map_err(|err| internal(&err))
    }

    /// Confirms the caller's login address with the code
    /// `sendEmailConfirmation` sent (#815): the login's channel identity is
    /// verified, so the notifier may mail it. A code that does not verify is
    /// 400 with a field error on `code`, and counts toward the code's
    /// attempts; an address verified already is confirmed.
    pub async fn confirm_email(
        &self,
        caller: &IdentityPrincipal,
        input: &ConfirmEmailInput,
    ) -> Result<(), ApiError> {
        if input.code.is_empty() {
            return Err(field_refusal("code", "required", "code is required"));
        }
        let (identity, verifier) = self.own_login_identity(caller).await?;
        if identity.trust == "verified" {
            return Ok(());
        }
        let confirmed = verifier
            .confirm_identity(&identity.id, &input.code)
            .await
            .map_err(|err| internal(&err))?;
        if !confirmed {
            return Err(field_refusal(
                "code",
                "invalid",
                "code does not verify: it is wrong, spent or expired",
            ));
        }
        self.claim_confirmed(&caller.id, None, None).await;
        Ok(())
    }

    /// Creates a user with a password, with the registration's default
    /// roles, and signs them in, as `login` does. Under approval the user
    /// waits for an administrator and no session starts, unless they are
    /// the first administrator (D81). A taken login is 409 `conflict`. When
    /// the login's channel identity is a tenant's row (#923), it is written
    /// in the request's tenant, and a registration in no tenant is 403
    /// `forbidden` and creates no user.
    pub async fn register(&self, input: &RegisterInput) -> Result<Registered, ApiError> {
        self.require_passwords()?;
        let mut errors = FieldErrors::default();
        let transport = transport_of(&input.session, &mut errors);
        check_login_field(&mut errors, &input.login);
        check_password_field(&mut errors, "password", &input.password);
        errors.check()?;
        let grants = NewUserGrants {
            pending: self.registration.approval,
            roles: self.registration.default_roles.clone(),
            first: self.registration.first_user.clone(),
            identity_trust: self.identity_trust(),
            external: None,
            guest: false,
        };
        let user = self
            .create(&input.login, &input.name, &input.password, grants)
            .await?;
        if user.pending {
            return Ok(Registered::Pending(SessionUser {
                id: user.id,
                login: user.login,
                name: user.name,
            }));
        }
        self.issue(&user, transport).await.map(Registered::Signed)
    }

    /// Creates a user with `password`'s hash, or with none on a service
    /// without passwords.
    async fn create(
        &self,
        login: &str,
        name: &str,
        password: &str,
        grants: NewUserGrants,
    ) -> Result<User, ApiError> {
        let hash = if self.passwords {
            self.hash(password).await?
        } else {
            String::new()
        };
        let created = self
            .store
            .create_user_with(
                NewUser {
                    login: login.to_owned(),
                    name: name.to_owned(),
                    password_hash: hash,
                    at: self.now(),
                },
                grants,
            )
            .await;
        match created {
            Ok(user) => Ok(user),
            Err(StoreError::InvalidLogin { reason, .. }) => {
                Err(field_refusal("login", "parse", reason))
            }
            Err(StoreError::InvalidName { reason, .. }) => {
                Err(field_refusal("name", "parse", reason))
            }
            Err(err) => Err(store_error(err, "User")),
        }
    }

    /// Creates a session for `user`.
    async fn issue(&self, user: &User, transport: Transport) -> Result<IssuedSession, ApiError> {
        let token = new_token().map_err(|err| internal(&err))?;
        let now = self.now();
        let expires_at = expiry(now, self.config.session_ttl());
        let session = self
            .store
            .create_session(NewSession {
                user_id: user.id.clone(),
                token_hash: hash_token(&token),
                created_at: now,
                expires_at,
            })
            .await
            .map_err(store_failure)?;
        let result = LoginResult {
            user: SessionUser {
                id: user.id.clone(),
                login: user.login.clone(),
                name: user.name.clone(),
            },
            expires_at: format_rfc3339(expires_at),
            token: (transport == Transport::Bearer).then(|| token.clone()),
        };
        Ok(IssuedSession {
            result,
            token,
            transport,
            session_id: session.id,
            expires_at,
        })
    }

    /// The cross-origin check of a login or register asking for a cookie
    /// session, since its cookie would sign the browser in: 403
    /// `cross_origin` when it refuses.
    pub fn check_cookie_login(&self, parts: &Parts, session: &str) -> Result<(), ApiError> {
        if session != Transport::Cookie.as_str() {
            return Ok(());
        }
        check_cross_origin(
            &parts.method,
            &request_host(parts),
            &parts.headers,
            &self.config.trusted_origins,
        )
        .map_err(|_| cross_origin())
    }

    /// The caller of a request, from its head: `None` when it carries no
    /// credential. The credential is the `Authorization` bearer token, a
    /// session's or an API key, or the session cookie without an
    /// `Authorization` header. A cookie request with a method other than
    /// `GET`, `HEAD` or `OPTIONS` passes the cross-origin check first (403
    /// `cross_origin`). Then the session must exist, be neither revoked,
    /// expired nor idle, and belong to a user who is not disabled; every
    /// other outcome is 401 `unauthorized`, which for the session cookie
    /// carries the `Set-Cookie` that clears it. An API key is held to the
    /// same rules but the idle one, and its `lastUsedAt` is written as
    /// `lastSeenAt` is (D114).
    pub async fn authenticate(&self, parts: &Parts) -> Result<Option<IdentityPrincipal>, ApiError> {
        let tenant = crate::tenancy::tenant_from_parts(parts);
        self.authenticate_in_tenant(parts, tenant).await
    }

    /// [`Service::authenticate`] scoped to `tenant`. When `tenant` is `Some`:
    /// - If the store declares `@tenantMembers`, non-members or revoked
    ///   members are refused with HTTP 403 `forbidden` without clearing the
    ///   global session cookie.
    /// - Roles and effective permissions are loaded strictly for `tenant`.
    pub async fn authenticate_in_tenant(
        &self,
        parts: &Parts,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<Option<IdentityPrincipal>, ApiError> {
        self.authenticate_with_client_ip(
            &parts.method,
            &request_host(parts),
            &parts.headers,
            client_ip_from_parts(parts),
            tenant,
        )
        .await
    }

    /// [`Service::authenticate`] of a request's method, host (the `Host`
    /// header, or the URI's authority) and headers, for a caller with a
    /// request type of its own, such as a page's.
    pub async fn authenticate_head(
        &self,
        method: &Method,
        host: &[u8],
        headers: &HeaderMap,
    ) -> Result<Option<IdentityPrincipal>, ApiError> {
        self.authenticate_head_in_tenant(method, host, headers, None)
            .await
    }

    /// [`Service::authenticate_head`] scoped to `tenant`.
    pub async fn authenticate_head_in_tenant(
        &self,
        method: &Method,
        host: &[u8],
        headers: &HeaderMap,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<Option<IdentityPrincipal>, ApiError> {
        self.authenticate_with_client_ip(
            method,
            host,
            headers,
            client_ip_from_headers(headers),
            tenant,
        )
        .await
    }

    async fn authenticate_with_client_ip(
        &self,
        method: &Method,
        host: &[u8],
        headers: &HeaderMap,
        client_ip: Option<String>,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<Option<IdentityPrincipal>, ApiError> {
        if let (Some(sign_in), Some(users)) = (&self.sign_in, &self.external_users) {
            return self
                .authenticate_external((sign_in, users), method, host, headers, tenant)
                .await;
        }
        let credential = match extract_credential(headers, self.config.cookie_name()) {
            CredentialOutcome::None => return Ok(None),
            CredentialOutcome::Invalid(transport) => {
                return Err(self.clearing(unauthenticated(), transport));
            }
            CredentialOutcome::Usable(credential) => credential,
        };
        if credential.transport == Transport::Cookie {
            check_cross_origin(method, host, headers, &self.config.trusted_origins)
                .map_err(|_| cross_origin())?;
        }
        let audience = OAuthAudience {
            configured: self.config.oauth.public_base_url.clone(),
            host: String::from_utf8_lossy(host).into_owned(),
            forwarded_prefix: headers
                .get("x-forwarded-prefix")
                .and_then(|v| v.to_str().ok())
                .map(str::to_owned),
        };
        let origin = headers
            .get(ORIGIN)
            .and_then(|v| v.to_str().ok())
            .map(str::to_owned);
        self.authenticate_token_with_context(
            &credential.token,
            credential.transport,
            Some(&audience),
            origin.as_deref(),
            client_ip.as_deref(),
            tenant,
        )
        .await
        .map(Some)
        .map_err(|err| self.clearing(err, credential.transport))
    }

    /// The caller of a request whose users an external issuer signs in
    /// (#1323): the user the token is about, with the token's permissions.
    /// The user's row is read on every request, so a disabled user is 403
    /// at their next one, by a bearer token and by a session cookie alike.
    /// A refused cookie is not cleared: it also holds what a new token is
    /// asked for with.
    async fn authenticate_external(
        &self,
        (sign_in, users): (&Arc<dyn ExternalSignIn>, &Arc<ExternalUsers>),
        method: &Method,
        host: &[u8],
        headers: &HeaderMap,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<Option<IdentityPrincipal>, ApiError> {
        let Some(caller) = sign_in.authenticate(headers).await? else {
            return Ok(None);
        };
        if caller.transport == Transport::Cookie {
            check_cross_origin(method, host, headers, &self.config.trusted_origins)
                .map_err(|_| cross_origin())?;
        }
        let user = users.resolve(&caller).await?;
        // The issuer vouches for the address it says it verified (#1360):
        // at the first request of a sign-in, and once in a while after.
        let verified = user.verified_login.as_deref();
        if user.signing_in && verified.is_some() {
            self.claim_confirmed(&user.id, verified, None).await;
        }
        let guest = self.standing(&user.id, tenant, verified).await?;
        Ok(Some(IdentityPrincipal {
            id: user.id,
            login: user.login,
            name: user.name,
            roles: Vec::new(),
            permissions: caller.permissions,
            session_id: String::new(),
            api_key_id: String::new(),
            oauth_grant_id: String::new(),
            transport: caller.transport,
            signed_in_at: None,
            external: Some(ExternalToken {
                claims: caller.claims,
                grant: caller.grant,
            }),
            guest,
        }))
    }

    /// Refuses a user who is no member of `tenant`, when the store has
    /// memberships, and answers whether they are a guest (#1360). Before it
    /// refuses somebody whose address is confirmed, it claims the
    /// invitations the tenant has open for that address, and looks once
    /// more. `verified` is the address the request's own issuer vouches for.
    /// The refusal is the same with an invitation waiting for an address
    /// nobody confirmed, and with none.
    pub(super) async fn standing(
        &self,
        user_id: &str,
        tenant: Option<&crate::tenancy::TenantContext>,
        verified: Option<&str>,
    ) -> Result<bool, ApiError> {
        let tenant = tenant.map(crate::tenancy::TenantContext::tenant_id);
        let read = || self.store.standing(tenant, user_id);
        let mut standing = read().await.map_err(store_failure)?;
        if !standing.member && self.claim_confirmed(user_id, verified, tenant).await > 0 {
            standing = read().await.map_err(store_failure)?;
        }
        if !standing.member {
            return Err(forbidden("Not a member of this tenant"));
        }
        Ok(standing.guest)
    }

    /// Claims the open invitations of the user's address, when they have
    /// confirmed it (#1360): `verified`, the one the request's issuer
    /// vouches for, or the login whose channel identity is verified. Of
    /// `tenant` alone when there is one. It fails no sign-in.
    async fn claim_confirmed(
        &self,
        user_id: &str,
        verified: Option<&str>,
        tenant: Option<&str>,
    ) -> usize {
        if !self.store.has_invitations() {
            return 0;
        }
        let confirmed = match verified {
            Some(address) => Ok(Some(address.to_owned())),
            None => self.store.confirmed_address(user_id).await,
        };
        match confirmed {
            Ok(Some(address)) => {
                claim_invitations_in(self.store.as_ref(), user_id, &address, tenant, self.now())
                    .await
            }
            Ok(None) => 0,
            Err(err) => {
                tracing::warn!(error = %err, "a user's confirmed address could not be read");
                0
            }
        }
    }

    /// Claims the open invitations of `address` for the user (#1360), in
    /// every tenant, as [`super::claim_invitations`] does over the service's
    /// store. The caller vouches for the address, which the person must have
    /// proven to hold. The service claims at its own sign-ins, so this is
    /// for a project that verifies an address some other way.
    pub async fn claim_invitations(&self, user_id: &str, address: &str) -> usize {
        claim_invitations_in(self.store.as_ref(), user_id, address, None, self.now()).await
    }

    /// A refusal of a request's credential: a 401 `unauthorized` of the
    /// session cookie also clears the cookie.
    fn clearing(&self, err: ApiError, transport: Transport) -> ApiError {
        if transport != Transport::Cookie
            || err.status != StatusCode::UNAUTHORIZED
            || err.code != CODE_UNAUTHORIZED
        {
            return err;
        }
        match HeaderValue::from_str(&self.config.clear_cookie()) {
            Ok(clear) => err.with_header(SET_COOKIE, clear),
            Err(_) => err,
        }
    }

    /// The caller a session token signs in, as `authenticate` resolves one
    /// once it has read the token from a request. A token that is an API
    /// key or an OAuth access token (`oat_`) is resolved as one with the
    /// bearer transport, the only one that carries it (D114, #695).
    pub async fn authenticate_token(
        &self,
        token: &str,
        transport: Transport,
    ) -> Result<IdentityPrincipal, ApiError> {
        self.authenticate_token_with_context(token, transport, None, None, None, None)
            .await
    }

    /// [`Service::authenticate_token`] scoped to `tenant`.
    pub async fn authenticate_token_in_tenant(
        &self,
        token: &str,
        transport: Transport,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<IdentityPrincipal, ApiError> {
        self.authenticate_token_with_context(token, transport, None, None, None, tenant)
            .await
    }

    /// The user's roles in `tenant`, once they are a member of it, and
    /// whether they are a guest.
    pub(super) async fn resolve_roles_for_tenant(
        &self,
        user_id: &str,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<(Vec<Role>, bool), ApiError> {
        let guest = self.standing(user_id, tenant, None).await?;
        let roles = match tenant {
            Some(tc) => {
                self.store
                    .user_roles_in_tenant(tc.tenant_id(), user_id)
                    .await
            }
            None => self.store.user_roles(user_id).await,
        };
        Ok((roles.map_err(store_failure)?, guest))
    }

    async fn authenticate_token_with_context(
        &self,
        token: &str,
        transport: Transport,
        audience: Option<&OAuthAudience>,
        request_origin: Option<&str>,
        client_ip: Option<&str>,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<IdentityPrincipal, ApiError> {
        // The API's users sign in with an external issuer: no session, API
        // key or OAuth token of the service's own is one of its credentials.
        if self.sign_in.is_some() {
            return Err(unauthenticated());
        }
        if transport == Transport::Bearer && is_api_key(token.as_bytes()) {
            return self
                .authenticate_api_key(token, request_origin, client_ip, tenant)
                .await;
        }
        if transport == Transport::Bearer && is_oauth_access_token(token.as_bytes()) {
            let Some(oauth) = &self.oauth else {
                return Err(unauthenticated());
            };
            return oauth
                .authenticate_in_tenant(self, token, audience, tenant)
                .await;
        }
        let record = match self.store.find_session(&hash_token(token)).await {
            Ok(record) => record,
            Err(StoreError::NotFound) => return Err(unauthenticated()),
            Err(err) => return Err(store_failure(err)),
        };
        let now = self.now();
        let session = &record.session;
        if session.revoked_at.is_some()
            || now >= session.expires_at
            || record.user.disabled
            || record.user.pending
        {
            return Err(unauthenticated());
        }
        let last_seen = session.last_seen_at.unwrap_or(session.created_at);
        let idle = self.config.idle_timeout();
        if !idle.is_zero() && since(now, last_seen) >= idle {
            return Err(unauthenticated());
        }
        let interval = self.config.touch_interval();
        if session
            .last_seen_at
            .is_none_or(|seen| since(now, seen) >= interval)
        {
            let stale_before = now.checked_sub(interval).unwrap_or(UNIX_EPOCH);
            self.store
                .touch_session(&session.id, now, stale_before)
                .await
                .map_err(store_failure)?;
        }
        let (roles, guest) = self
            .resolve_roles_for_tenant(&record.user.id, tenant)
            .await?;
        let permissions = effective_permissions(roles.iter().map(|r| r.permissions.as_slice()));
        Ok(IdentityPrincipal {
            id: record.user.id,
            login: record.user.login,
            name: record.user.name,
            roles,
            permissions,
            session_id: session.id.clone(),
            api_key_id: String::new(),
            oauth_grant_id: String::new(),
            transport,
            signed_in_at: Some(epoch_millis(session.created_at)),
            external: None,
            guest,
        })
    }

    /// The caller an API key signs in (D114). In this order, the key must
    /// exist, be neither revoked nor expired, belong to a user who is
    /// neither disabled nor pending, and match any origin or address
    /// bindings on the key; every other outcome is the 401 `unauthorized`
    /// a session's is. No idle timeout ends a key. Its `lastUsedAt` is
    /// written when it is null or older than the touch interval, as a
    /// session's `lastSeenAt` is. A key made with permissions holds its
    /// user's roles narrowed to them ([`narrow_roles`]); one made with none
    /// holds them whole, as a session does.
    async fn authenticate_api_key(
        &self,
        token: &str,
        request_origin: Option<&str>,
        client_ip: Option<&str>,
        tenant: Option<&crate::tenancy::TenantContext>,
    ) -> Result<IdentityPrincipal, ApiError> {
        let record = match self.store.find_api_key(&hash_token(token)).await {
            Ok(record) => record,
            Err(StoreError::NotFound) => return Err(unauthenticated()),
            Err(err) => return Err(store_failure(err)),
        };
        let now = self.now();
        let key = &record.api_key;
        if key.revoked_at.is_some()
            || now >= key.expires_at
            || record.user.disabled
            || record.user.pending
        {
            return Err(unauthenticated());
        }
        if let Some(allowed) = &key.allowed_origins {
            if !origin_matches(request_origin, allowed) {
                return Err(unauthenticated());
            }
        }
        if let Some(allowed) = &key.allowed_addresses {
            if !address_matches(client_ip, allowed) {
                return Err(unauthenticated());
            }
        }
        let interval = self.config.touch_interval();
        if key
            .last_used_at
            .is_none_or(|used| since(now, used) >= interval)
        {
            let stale_before = now.checked_sub(interval).unwrap_or(UNIX_EPOCH);
            self.store
                .touch_api_key(&key.id, now, stale_before)
                .await
                .map_err(store_failure)?;
        }
        let (mut roles, guest) = self
            .resolve_roles_for_tenant(&record.user.id, tenant)
            .await?;
        if let Some(named) = &key.permissions {
            roles = narrow_roles(&roles, named);
        }
        let permissions = effective_permissions(roles.iter().map(|r| r.permissions.as_slice()));
        Ok(IdentityPrincipal {
            id: record.user.id,
            login: record.user.login,
            name: record.user.name,
            roles,
            permissions,
            session_id: String::new(),
            api_key_id: key.id.clone(),
            oauth_grant_id: String::new(),
            transport: Transport::Bearer,
            signed_in_at: None,
            external: None,
            guest,
        })
    }

    /// Revokes the caller's session. An API key's principal has none to
    /// revoke and is 403 `forbidden`.
    pub async fn logout(&self, caller: &IdentityPrincipal) -> Result<(), ApiError> {
        require_session(caller)?;
        if caller.session_id.is_empty() {
            return Err(unauthenticated());
        }
        self.store
            .revoke_session(&caller.session_id, self.now())
            .await
            .map_err(store_failure)?;
        if let Some(revoker) = &self.push_devices {
            let _ = revoker
                .revoke_session_push_devices(&caller.session_id)
                .await;
        }
        Ok(())
    }

    /// Lists the caller's active sessions, newest first (#656): non-revoked,
    /// unexpired and within the idle timeout, with `current` set on the
    /// session that authenticated the request. An API key's or OAuth token's
    /// principal is 403 `forbidden`.
    pub async fn list_sessions(
        &self,
        caller: &IdentityPrincipal,
    ) -> Result<Vec<IdentitySession>, ApiError> {
        if caller.id.is_empty() {
            return Err(unauthenticated());
        }
        require_session(caller)?;
        if caller.session_id.is_empty() {
            return Err(unauthenticated());
        }
        let sessions = self
            .store
            .list_sessions(&caller.id)
            .await
            .map_err(|err| store_error(err, "User"))?;
        let now = self.now();
        let idle = self.config.idle_timeout();
        let mut out = Vec::with_capacity(sessions.len());
        for session in sessions {
            if session.revoked_at.is_some() || now >= session.expires_at {
                continue;
            }
            let last_seen = session.last_seen_at.unwrap_or(session.created_at);
            if !idle.is_zero() && since(now, last_seen) >= idle {
                continue;
            }
            out.push(identity_session(session, &caller.session_id));
        }
        Ok(out)
    }

    /// Revokes the caller's session with `session_id` (#656). A session that
    /// does not exist, is another user's or is revoked already is 404. An
    /// API key's or OAuth token's principal is 403 `forbidden`.
    pub async fn revoke_session(
        &self,
        caller: &IdentityPrincipal,
        session_id: &str,
    ) -> Result<(), ApiError> {
        if caller.id.is_empty() {
            return Err(unauthenticated());
        }
        require_session(caller)?;
        if caller.session_id.is_empty() {
            return Err(unauthenticated());
        }
        self.store
            .revoke_user_session(&caller.id, session_id, self.now())
            .await
            .map_err(|err| store_error(err, "Session"))?;
        if let Some(revoker) = &self.push_devices {
            let _ = revoker.revoke_session_push_devices(session_id).await;
        }
        Ok(())
    }

    /// The caller's user, roles and permissions.
    pub fn me(&self, caller: &IdentityPrincipal) -> CurrentUser {
        CurrentUser {
            user: SessionUser {
                id: caller.id.clone(),
                login: caller.login.clone(),
                name: caller.name.clone(),
            },
            roles: role_refs(&caller.roles),
            permissions: caller.permissions.clone(),
        }
    }

    /// For each operation of the API an end user may call, whether its route
    /// admits the caller ([`capabilities_of`] over the routes
    /// [`Service::with_routes`] set).
    pub fn capabilities(&self, caller: &IdentityPrincipal) -> Capabilities {
        let permits = |held: &[String], required: &[String]| self.permits(held, required);
        Capabilities {
            operations: capabilities_of(&self.routes, &caller.permissions, &permits),
        }
    }

    /// Sets the caller's password once `current` verifies (401
    /// `invalid_credentials` otherwise), and revokes the user's other
    /// sessions. The user's API keys live on. An API key's principal is
    /// 403 `forbidden`.
    pub async fn change_password(
        &self,
        caller: &IdentityPrincipal,
        input: &ChangePasswordInput,
    ) -> Result<(), ApiError> {
        self.require_passwords()?;
        require_session(caller)?;
        let mut errors = FieldErrors::default();
        check_password_field(&mut errors, "current", &input.current);
        check_password_field(&mut errors, "password", &input.password);
        errors.check()?;
        let record = match self.store.find_credential(&caller.id).await {
            Ok(record) => record,
            Err(StoreError::NotFound) => return Err(unauthenticated()),
            Err(err) => return Err(store_failure(err)),
        };
        let stored = if record.password_hash.is_empty() {
            self.dummy.clone()
        } else {
            record.password_hash.clone()
        };
        let verified = self.verify(stored, &input.current).await?;
        if !verified.is_some_and(|v| v.ok) || record.password_hash.is_empty() {
            return Err(invalid_credentials());
        }
        let hash = self.hash(&input.password).await?;
        self.store
            .set_password(&caller.id, &hash, self.now(), Some(&caller.session_id))
            .await
            .map_err(store_failure)?;
        if let Some(revoker) = &self.push_devices {
            let _ = revoker
                .revoke_principal_push_devices(&caller.id, Some(&caller.session_id))
                .await;
        }
        Ok(())
    }

    /// Sets a user's password with no session and no current password:
    /// what a password reset runs once its code checked (D81, D153), and
    /// which ends every session of the user. A service without passwords
    /// refuses with 403 `forbidden`. The TypeScript service's
    /// `resetPassword`.
    pub async fn reset_password(&self, user_id: &str, password: &str) -> Result<(), ApiError> {
        self.require_passwords()?;
        let mut errors = FieldErrors::default();
        check_password_field(&mut errors, "password", password);
        errors.check()?;
        let hash = self.hash(password).await?;
        self.store
            .set_password(user_id, &hash, self.now(), None)
            .await
            .map_err(store_failure)?;
        if let Some(revoker) = &self.push_devices {
            let _ = revoker.revoke_principal_push_devices(user_id, None).await;
        }
        Ok(())
    }

    /// Refuses a caller the rule does not give the administration
    /// permission `name`.
    fn require(&self, caller: &IdentityPrincipal, name: &str) -> Result<(), ApiError> {
        if caller.id.is_empty() {
            return Err(unauthenticated());
        }
        if !self.permits(&caller.permissions, &[self.permission(name)]) {
            return Err(forbidden("Insufficient permissions"));
        }
        Ok(())
    }

    /// Creates a user with a password (`users.write`), or with none on a
    /// service without passwords, which refuses one.
    pub async fn create_user(
        &self,
        caller: &IdentityPrincipal,
        input: &CreateUserInput,
    ) -> Result<IdentityUser, ApiError> {
        self.require(caller, PERMISSION_USERS_WRITE)?;
        let mut errors = FieldErrors::default();
        check_login_field(&mut errors, &input.login);
        if self.passwords {
            check_password_field(&mut errors, "password", &input.password);
        } else if !input.password.is_empty() {
            errors.add("password", "unknown", NO_PASSWORDS_MESSAGE);
        }
        errors.check()?;
        self.create(
            &input.login,
            &input.name,
            &input.password,
            NewUserGrants {
                identity_trust: self.identity_trust(),
                ..NewUserGrants::default()
            },
        )
        .await
        .map(identity_user)
    }

    /// The users, by login (`users.read`): every one when `pending` is
    /// `None`, else those who wait for approval when it is `true` and the
    /// others when it is `false` (D81).
    pub async fn list_users(
        &self,
        caller: &IdentityPrincipal,
        pending: Option<bool>,
    ) -> Result<Vec<IdentityUser>, ApiError> {
        self.require(caller, PERMISSION_USERS_READ)?;
        let users = self.store.list_users().await.map_err(store_failure)?;
        Ok(users
            .into_iter()
            .filter(|user| pending.is_none_or(|p| user.pending == p))
            .map(identity_user)
            .collect())
    }

    /// Approves a user who waits for approval, who can then sign in
    /// (`users.write`, D81). The caller's permissions must cover each of
    /// the user's, the roles `register` granted them included; a user who
    /// is not pending is 409 `not_pending`.
    pub async fn approve_user(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.require(caller, PERMISSION_USERS_WRITE)?;
        self.covers(caller, id).await?;
        self.store
            .approve_user(id)
            .await
            .map_err(|err| store_error(err, "User"))?;
        self.user(id).await
    }

    /// One user (`users.read`).
    pub async fn get_user(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.require(caller, PERMISSION_USERS_READ)?;
        self.user(id).await
    }

    /// The user with the roles they hold in `tenant`, which need not be the
    /// task's.
    async fn user_in_tenant(
        &self,
        tenant: &crate::tenancy::TenantContext,
        id: &str,
    ) -> Result<IdentityUser, ApiError> {
        let record = self
            .store
            .find_credential(id)
            .await
            .map_err(|err| store_error(err, "User"))?;
        let roles = self
            .store
            .user_roles_in_tenant(tenant.tenant_id(), id)
            .await
            .map_err(store_failure)?;
        Ok(identity_user(User {
            roles,
            ..record.user
        }))
    }

    async fn user(&self, id: &str) -> Result<IdentityUser, ApiError> {
        self.store
            .get_user(id)
            .await
            .map(identity_user)
            .map_err(|err| store_error(err, "User"))
    }

    /// Disables a user and revokes their sessions and their API keys
    /// (`users.write`). The caller's permissions must cover each of the
    /// user's.
    pub async fn disable_user(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.set_disabled(caller, id, true).await
    }

    /// Enables a disabled user (`users.write`), which brings back neither
    /// a session nor an API key the disable revoked. The caller's
    /// permissions must cover each of the user's.
    pub async fn enable_user(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.set_disabled(caller, id, false).await
    }

    async fn set_disabled(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
        disabled: bool,
    ) -> Result<IdentityUser, ApiError> {
        self.require(caller, PERMISSION_USERS_WRITE)?;
        self.covers(caller, id).await?;
        self.store
            .set_disabled(id, disabled, self.now())
            .await
            .map_err(|err| store_error(err, "User"))?;
        if disabled {
            if let Some(revoker) = &self.push_devices {
                let _ = revoker.revoke_principal_push_devices(id, None).await;
            }
        }
        self.user(id).await
    }

    /// Sets a user's password and revokes their sessions (`users.write`).
    /// The user's API keys live on. The caller's permissions must cover
    /// each of the user's.
    pub async fn set_user_password(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
        input: &SetPasswordInput,
    ) -> Result<(), ApiError> {
        self.require_passwords()?;
        self.require(caller, PERMISSION_USERS_WRITE)?;
        let mut errors = FieldErrors::default();
        check_password_field(&mut errors, "password", &input.password);
        errors.check()?;
        self.covers(caller, id).await?;
        let hash = self.hash(&input.password).await?;
        self.store
            .set_password(id, &hash, self.now(), None)
            .await
            .map_err(|err| store_error(err, "User"))?;
        if let Some(revoker) = &self.push_devices {
            let _ = revoker.revoke_principal_push_devices(id, None).await;
        }
        Ok(())
    }

    /// Refuses a write to the user with `id` unless the caller's
    /// permissions cover every permission the user holds through their
    /// roles ([`uncovered_user`]): 404 for no such user, 403 listing the
    /// ones not covered. Whoever sets a user's password signs in as them,
    /// and whoever enables or disables them gives or takes their
    /// permissions, so no one does either to a user who holds what they do
    /// not.
    async fn covers(&self, caller: &IdentityPrincipal, id: &str) -> Result<(), ApiError> {
        let user = self
            .store
            .get_user(id)
            .await
            .map_err(|err| store_error(err, "User"))?;
        let missing = uncovered_user(
            &caller.permissions,
            user.roles.iter().map(|role| role.permissions.as_slice()),
        );
        if missing.is_empty() {
            Ok(())
        } else {
            Err(not_covered(missing))
        }
    }

    /// Every role, by name (`roles.read`).
    pub async fn list_roles(
        &self,
        caller: &IdentityPrincipal,
    ) -> Result<Vec<IdentityRole>, ApiError> {
        self.require(caller, PERMISSION_ROLES_READ)?;
        let roles = self
            .store
            .list_roles()
            .await
            .map_err(|err| store_error(err, "Role"))?;
        Ok(roles.into_iter().map(identity_role).collect())
    }

    /// A role's input checked, and its permissions without repeats: a name
    /// is required (400), every permission has a permission's form (422),
    /// and the caller covers each (403: no one grants what they do not
    /// hold).
    fn check_role(
        &self,
        caller: &IdentityPrincipal,
        input: &RoleInput,
    ) -> Result<Vec<String>, ApiError> {
        let mut errors = FieldErrors::default();
        if input.name.is_empty() {
            errors.add("name", "required", "name is required");
        }
        errors.check()?;
        let invalid: Vec<String> = input
            .permissions
            .iter()
            .filter(|p| !valid_permission(p))
            .cloned()
            .collect();
        if !invalid.is_empty() {
            return Err(invalid_permissions(invalid));
        }
        let mut seen = HashSet::new();
        let permissions: Vec<String> = input
            .permissions
            .iter()
            .filter(|p| seen.insert(p.as_str()))
            .cloned()
            .collect();
        let missing = uncovered(&caller.permissions, &permissions);
        if !missing.is_empty() {
            return Err(not_held(missing));
        }
        Ok(permissions)
    }

    /// Creates a role (`roles.write`). The caller's permissions must cover
    /// each of the role's.
    pub async fn create_role(
        &self,
        caller: &IdentityPrincipal,
        input: &RoleInput,
    ) -> Result<IdentityRole, ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        let permissions = self.check_role(caller, input)?;
        self.store
            .create_role(&input.name, &permissions)
            .await
            .map(identity_role)
            .map_err(|err| store_error(err, "Role"))
    }

    /// Rewrites a role's name and permissions (`roles.write`). The caller's
    /// permissions must cover each of the new ones. Refused when role review
    /// is enabled (use [`Service::propose_role_update`]).
    pub async fn update_role(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
        input: &RoleInput,
    ) -> Result<IdentityRole, ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        if self.role_review.is_some() {
            return Err(forbidden(
                "Role edits require review; propose the change instead",
            ));
        }
        let permissions = self.check_role(caller, input)?;
        self.store
            .update_role(id, &input.name, &permissions)
            .await
            .map(identity_role)
            .map_err(|err| store_error(err, "Role"))
    }

    /// Deletes a role and its grants (`roles.write`).
    pub async fn delete_role(&self, caller: &IdentityPrincipal, id: &str) -> Result<(), ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        self.store
            .delete_role(id)
            .await
            .map_err(|err| store_error(err, "Role"))
    }

    /// Refuses a grant of the role that the caller may not make directly:
    /// without `roles.write`, when role review is enabled, or of a role with
    /// a permission they do not hold.
    async fn check_grant(&self, caller: &IdentityPrincipal, role_id: &str) -> Result<(), ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        if self.role_review.is_some() {
            return Err(forbidden(
                "Role grants require review; propose the change instead",
            ));
        }
        let role = self
            .store
            .get_role(role_id)
            .await
            .map_err(|err| store_error(err, "Role"))?;
        let missing = uncovered(&caller.permissions, &role.permissions);
        if !missing.is_empty() {
            return Err(not_held(missing));
        }
        Ok(())
    }

    /// Grants a user a role (`roles.write`). The caller's permissions must
    /// cover each of the role's. Refused when role review is enabled (use
    /// [`Service::propose_role_grant`]).
    pub async fn grant_role(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
        role_id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.check_grant(caller, role_id).await?;
        self.store
            .grant_role(user_id, role_id, self.now())
            .await
            .map_err(|err| store_error(err, "User or role"))?;
        self.user(user_id).await
    }

    /// [`Service::grant_role`] within `tenant`, which need not be the task's.
    /// It is refused as that is, when role review is enabled included.
    pub async fn grant_role_in_tenant(
        &self,
        caller: &IdentityPrincipal,
        tenant: &crate::tenancy::TenantContext,
        user_id: &str,
        role_id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.check_grant(caller, role_id).await?;
        self.store
            .grant_role_in_tenant(tenant.tenant_id(), user_id, role_id, self.now())
            .await
            .map_err(|err| store_error(err, "User or role"))?;
        self.user_in_tenant(tenant, user_id).await
    }

    fn require_role_review(&self, caller: &IdentityPrincipal) -> Result<(), ApiError> {
        if caller.id.is_empty() {
            return Err(unauthenticated());
        }
        let Some(review) = &self.role_review else {
            return Err(no_role_proposals());
        };
        if !self.permits(
            &caller.permissions,
            std::slice::from_ref(&review.permission),
        ) {
            return Err(forbidden("Insufficient permissions"));
        }
        if !self.store.has_role_proposals() {
            return Err(no_role_proposals());
        }
        Ok(())
    }

    /// Opens a pending `updateRole` proposal (`roles.write`, #625).
    pub async fn propose_role_update(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
        input: &RoleInput,
    ) -> Result<IdentityRoleProposal, ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        if !self.store.has_role_proposals() {
            return Err(no_role_proposals());
        }
        let permissions = self.check_role(caller, input)?;
        self.store
            .create_role_proposal(NewRoleProposal {
                kind: ROLE_PROPOSAL_KIND_UPDATE_ROLE.to_owned(),
                role_id: id.to_owned(),
                user_id: None,
                role_name: Some(input.name.clone()),
                permissions: Some(permissions),
                proposed_by: caller.id.clone(),
                proposed_at: to_millisecond(self.now()),
            })
            .await
            .map(identity_role_proposal)
            .map_err(|err| store_error(err, "Role"))
    }

    /// Opens a pending `grantRole` proposal (`roles.write`, #625).
    pub async fn propose_role_grant(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
        role_id: &str,
    ) -> Result<IdentityRoleProposal, ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        if !self.store.has_role_proposals() {
            return Err(no_role_proposals());
        }
        let role = self
            .store
            .get_role(role_id)
            .await
            .map_err(|err| store_error(err, "Role"))?;
        let missing = uncovered(&caller.permissions, &role.permissions);
        if !missing.is_empty() {
            return Err(not_held(missing));
        }
        self.store
            .create_role_proposal(NewRoleProposal {
                kind: ROLE_PROPOSAL_KIND_GRANT_ROLE.to_owned(),
                role_id: role_id.to_owned(),
                user_id: Some(user_id.to_owned()),
                role_name: None,
                permissions: None,
                proposed_by: caller.id.clone(),
                proposed_at: to_millisecond(self.now()),
            })
            .await
            .map(identity_role_proposal)
            .map_err(|err| store_error(err, "User or role"))
    }

    /// Lists role edit and grant proposals newest first, optionally filtered
    /// by status (`review.permission`, #625).
    pub async fn list_role_proposals(
        &self,
        caller: &IdentityPrincipal,
        status: Option<&str>,
    ) -> Result<Vec<IdentityRoleProposal>, ApiError> {
        self.require_role_review(caller)?;
        let filter = match status {
            None | Some("") => None,
            Some(
                s @ (ROLE_PROPOSAL_STATUS_PENDING
                | ROLE_PROPOSAL_STATUS_APPROVED
                | ROLE_PROPOSAL_STATUS_DENIED),
            ) => Some(s),
            Some(_) => {
                return Err(field_refusal(
                    "status",
                    "enum",
                    "status must be pending, approved or denied",
                ));
            }
        };
        let proposals = self
            .store
            .list_role_proposals(filter)
            .await
            .map_err(|err| store_error(err, "Role proposal"))?;
        Ok(proposals.into_iter().map(identity_role_proposal).collect())
    }

    /// Approves a pending role proposal and applies it atomically
    /// (`review.permission`, #625). Self-approval is refused 403; already-
    /// decided proposals are refused 409 `not_pending`; missing or stale
    /// proposals are 404.
    pub async fn approve_role_proposal(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<IdentityRoleProposal, ApiError> {
        self.require_role_review(caller)?;
        self.store
            .approve_role_proposal(id, &caller.id, to_millisecond(self.now()))
            .await
            .map(identity_role_proposal)
            .map_err(|err| match err {
                StoreError::NotPending => proposal_not_pending(),
                other => store_error(other, "Role proposal"),
            })
    }

    /// Denies a pending role proposal (`review.permission`, #625). Already-
    /// decided proposals are refused 409 `not_pending`; missing proposals are
    /// 404.
    pub async fn deny_role_proposal(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<IdentityRoleProposal, ApiError> {
        self.require_role_review(caller)?;
        self.store
            .deny_role_proposal(id, &caller.id, to_millisecond(self.now()))
            .await
            .map(identity_role_proposal)
            .map_err(|err| match err {
                StoreError::NotPending => proposal_not_pending(),
                other => store_error(other, "Role proposal"),
            })
    }

    /// Revokes a role from a user (`roles.write`).
    pub async fn revoke_role(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
        role_id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        self.store
            .revoke_role(user_id, role_id)
            .await
            .map_err(|err| store_error(err, "User or role"))?;
        self.user(user_id).await
    }

    /// Revokes a role from a user within `tenant` (`roles.write`).
    pub async fn revoke_role_in_tenant(
        &self,
        caller: &IdentityPrincipal,
        tenant: &crate::tenancy::TenantContext,
        user_id: &str,
        role_id: &str,
    ) -> Result<IdentityUser, ApiError> {
        self.require(caller, PERMISSION_ROLES_WRITE)?;
        self.store
            .revoke_role_in_tenant(tenant.tenant_id(), user_id, role_id)
            .await
            .map_err(|err| store_error(err, "User or role"))?;
        self.user_in_tenant(tenant, user_id).await
    }

    /// Admits the caller of an API key operation of the session set
    /// (D114): an authenticated one (401) signed in with a session, not an
    /// API key (403), over a store that has API keys (404).
    fn own_api_keys(&self, caller: &IdentityPrincipal) -> Result<(), ApiError> {
        if caller.id.is_empty() {
            return Err(unauthenticated());
        }
        require_session(caller)?;
        self.have_api_keys()
    }

    /// The 404 of an API key operation over a store whose descriptor names
    /// no API key table, and `Ok` over one that has it.
    fn have_api_keys(&self) -> Result<(), ApiError> {
        if self.store.has_api_keys() {
            Ok(())
        } else {
            Err(no_api_keys())
        }
    }

    /// Makes the caller an API key (D114) and answers its token, this
    /// once. The caller is signed in with a session. The name, trimmed of
    /// surrounding white space, is 1 to [`API_KEY_NAME_MAX_LENGTH`]
    /// characters; `expires_in_seconds`, when present, is 1 to the config's
    /// `apiKeyMaxTtlSeconds`, which is also the lifetime without it;
    /// `permissions`, when present, are 1 to [`API_KEY_MAX_PERMISSIONS`] of
    /// them (400). Each has a permission's form and is named once (422),
    /// and the caller holds a permission covering it (403: a key names
    /// only what its user holds).
    pub async fn create_api_key(
        &self,
        caller: &IdentityPrincipal,
        input: &CreateApiKeyInput,
    ) -> Result<CreatedApiKey, ApiError> {
        self.own_api_keys(caller)?;
        let mut errors = FieldErrors::default();
        let name = input.name.trim();
        match name.chars().count() {
            0 => errors.add("name", "required", "name is required"),
            n if n > API_KEY_NAME_MAX_LENGTH => errors.add(
                "name",
                "maxLength",
                format!("name must be at most {API_KEY_NAME_MAX_LENGTH} characters"),
            ),
            _ => {}
        }
        let mut seconds = self.config.api_key_max_ttl_seconds;
        match input.expires_in_seconds {
            Some(given) if given < 1 => errors.add(
                "expiresInSeconds",
                "min",
                "expiresInSeconds must be at least 1",
            ),
            Some(given) if given > seconds => errors.add(
                "expiresInSeconds",
                "max",
                format!("expiresInSeconds must be at most {seconds}"),
            ),
            Some(given) => seconds = given,
            None => {}
        }
        match input.permissions.as_ref().map(Vec::len) {
            Some(0) => errors.add(
                "permissions",
                "listMin",
                "permissions must contain at least 1 items",
            ),
            Some(n) if n > API_KEY_MAX_PERMISSIONS => errors.add(
                "permissions",
                "listMax",
                format!("permissions must contain at most {API_KEY_MAX_PERMISSIONS} items"),
            ),
            _ => {}
        }
        let allowed_origins = check_allowed_origins(&mut errors, input.allowed_origins.as_deref());
        let allowed_addresses =
            check_allowed_addresses(&mut errors, input.allowed_addresses.as_deref());
        errors.check()?;
        // A permission that has not a permission's form, and each one that
        // repeats an earlier one, in the order given.
        let named = input.permissions.as_deref().unwrap_or_default();
        let mut seen = HashSet::new();
        let refused: Vec<String> = named
            .iter()
            .filter(|p| {
                let repeated = !seen.insert(p.as_str());
                repeated || !valid_permission(p)
            })
            .cloned()
            .collect();
        if !refused.is_empty() {
            return Err(invalid_permissions(refused));
        }
        let missing = uncovered(&caller.permissions, named);
        if !missing.is_empty() {
            return Err(api_key_not_held(missing));
        }
        let token = new_api_key().map_err(|err| internal(&err))?;
        let hint = api_key_hint(&token);
        // To the millisecond, as the row keeps a time.
        let now = to_millisecond(self.now());
        let lifetime = Duration::from_secs(u64::try_from(seconds).unwrap_or(0));
        let created = self
            .store
            .create_api_key(NewApiKey {
                user_id: caller.id.clone(),
                name: name.to_owned(),
                token_hash: hash_token(&token),
                token_hint: Some(hint),
                permissions: input.permissions.clone(),
                allowed_origins,
                allowed_addresses,
                created_at: now,
                expires_at: expiry(now, lifetime),
            })
            .await;
        let key = match created {
            Ok(key) => key,
            Err(StoreError::NotFound) => return Err(unauthenticated()),
            Err(err) => return Err(store_error(err, "User")),
        };
        Ok(created_api_key(key, token))
    }

    /// Atomically replaces the secret of the caller's live, non-revoked,
    /// non-expired API key with `key_id` in place (D114) and returns the new
    /// token, this once. Missing, other-user, revoked, or expired keys are
    /// 404. The caller must be signed in with a session.
    pub async fn rotate_api_key(
        &self,
        caller: &IdentityPrincipal,
        key_id: &str,
    ) -> Result<CreatedApiKey, ApiError> {
        self.own_api_keys(caller)?;
        let token = new_api_key().map_err(|err| internal(&err))?;
        let hint = api_key_hint(&token);
        let key = self
            .store
            .rotate_api_key(
                &caller.id,
                key_id,
                &hash_token(&token),
                Some(&hint),
                to_millisecond(self.now()),
            )
            .await
            .map_err(|err| store_error(err, "API key"))?;
        Ok(created_api_key(key, token))
    }

    /// The caller's API keys that are not revoked, expired ones included,
    /// newest first (D114). The caller is signed in with a session.
    pub async fn list_api_keys(
        &self,
        caller: &IdentityPrincipal,
    ) -> Result<Vec<IdentityApiKey>, ApiError> {
        self.own_api_keys(caller)?;
        self.api_keys_of(&caller.id).await
    }

    async fn api_keys_of(&self, user_id: &str) -> Result<Vec<IdentityApiKey>, ApiError> {
        let keys = self
            .store
            .list_api_keys(user_id)
            .await
            .map_err(|err| store_error(err, "User"))?;
        Ok(keys.into_iter().map(identity_api_key).collect())
    }

    /// Revokes the caller's API key with `key_id` (D114). A key that does
    /// not exist, is another user's or is revoked already is 404. The
    /// caller is signed in with a session.
    pub async fn revoke_api_key(
        &self,
        caller: &IdentityPrincipal,
        key_id: &str,
    ) -> Result<(), ApiError> {
        self.own_api_keys(caller)?;
        self.store
            .revoke_api_key(&caller.id, key_id, self.now())
            .await
            .map_err(|err| store_error(err, "API key"))
    }

    /// A user's API keys, as [`Service::list_api_keys`] lists the caller's
    /// (`users.read`, D114). A user that does not exist is 404.
    pub async fn list_user_api_keys(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
    ) -> Result<Vec<IdentityApiKey>, ApiError> {
        self.require(caller, PERMISSION_USERS_READ)?;
        self.have_api_keys()?;
        self.store
            .get_user(user_id)
            .await
            .map_err(|err| store_error(err, "User"))?;
        self.api_keys_of(user_id).await
    }

    /// Revokes a user's API key with `key_id` (`users.write`, D114). A key
    /// that does not exist, is another user's or is revoked already is
    /// 404.
    pub async fn revoke_user_api_key(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
        key_id: &str,
    ) -> Result<(), ApiError> {
        self.require(caller, PERMISSION_USERS_WRITE)?;
        self.have_api_keys()?;
        self.store
            .revoke_api_key(user_id, key_id, self.now())
            .await
            .map_err(|err| store_error(err, "API key"))
    }

    fn oauth_server(&self) -> Result<&OAuthServer, ApiError> {
        self.oauth
            .as_ref()
            .ok_or_else(|| ApiError::not_found("OAuth is not available: this API serves no OAuth"))
    }

    /// What a pending OAuth request asks for, as the consent page shows it (#695).
    pub async fn get_oauth_request(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
    ) -> Result<OAuthRequestView, ApiError> {
        self.oauth_server()?.get_request(self, caller, id).await
    }

    /// Approves a pending OAuth request (#695).
    pub async fn approve_oauth_request(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
        input: &ApproveOAuthRequestInput,
        base: &str,
    ) -> Result<OAuthDecision, ApiError> {
        self.oauth_server()?
            .approve(self, caller, id, input, base)
            .await
    }

    /// Denies a pending OAuth request (#695).
    pub async fn deny_oauth_request(
        &self,
        caller: &IdentityPrincipal,
        id: &str,
        input: &DenyOAuthRequestInput,
        base: &str,
    ) -> Result<OAuthDecision, ApiError> {
        self.oauth_server()?
            .deny(self, caller, id, input, base)
            .await
    }

    /// The caller's live OAuth grants, newest first (#695).
    pub async fn list_oauth_grants(
        &self,
        caller: &IdentityPrincipal,
    ) -> Result<Vec<ConnectedApp>, ApiError> {
        self.oauth_server()?.list_grants(self, caller).await
    }

    /// Revokes one of the caller's OAuth grants (#695).
    pub async fn revoke_oauth_grant(
        &self,
        caller: &IdentityPrincipal,
        grant_id: &str,
    ) -> Result<(), ApiError> {
        self.oauth_server()?
            .revoke_grant(self, caller, grant_id)
            .await
    }

    /// Lists a user's live OAuth grants (`users.read`, #695).
    pub async fn list_user_oauth_grants(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
    ) -> Result<Vec<ConnectedApp>, ApiError> {
        self.oauth_server()?
            .list_user_grants(self, caller, user_id)
            .await
    }

    /// Revokes a user's OAuth grant (`users.write`, #695).
    pub async fn revoke_user_oauth_grant(
        &self,
        caller: &IdentityPrincipal,
        user_id: &str,
        grant_id: &str,
    ) -> Result<(), ApiError> {
        self.oauth_server()?
            .revoke_user_grant(self, caller, user_id, grant_id)
            .await
    }
}
