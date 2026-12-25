//! The identity store: the storage the service runs over, the tables the
//! core owns and the project's user and role tables.

use std::fmt;
use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;

use crate::tenancy::{TenantError, TenantHostLookup, TenantKeyLookup};

/// What a store refuses or fails with. The service turns the refusals into
/// problems and answers a database failure with a 500.
#[derive(Debug)]
pub enum StoreError {
    /// No row has the id, token hash or login, or the user has no live API
    /// key with the id.
    NotFound,
    /// Another user has the login, in the login column's case rule.
    LoginTaken,
    /// Another role has the name.
    RoleNameTaken,
    /// The schema has no `UserRole` table.
    NoRoles,
    /// The descriptor names no API key table (D114).
    NoApiKeys,
    /// The descriptor's API key table omits allowedOrigins or allowedAddresses
    /// columns needed for the requested key bindings.
    NoApiKeyBindings,
    /// The descriptor names no role proposal table (#625).
    NoRoleProposals,
    /// The descriptor names no OAuth tables (#695).
    NoOAuth,
    /// The descriptor names no external identity table (#1323).
    NoExternalIdentities,
    /// The issuer's subject is another user's, or the user signs in as
    /// another subject of the issuer (#1323).
    ExternalIdentityTaken,
    /// The schema has no `@team` table for the directory's groups (#1323).
    NoDirectoryTeams,
    /// Another team has the name, or the external id, the directory sync
    /// would write, which the reason says (#1323).
    TeamTaken(&'static str),
    /// A row the app keeps holds the team the directory sync would delete
    /// (#1323).
    TeamInUse,
    /// A member the directory sync would write is neither a user nor a team
    /// of the directory's: its id (#1323).
    InvalidMember(String),
    /// `approve_user` found the user not waiting for approval (D81), or
    /// `approve_role_proposal`/`deny_role_proposal` found a proposal already
    /// decided (#625).
    NotPending,
    /// A proposer tried to approve their own role proposal (#625).
    SelfApproval,
    /// The login's channel identity, a role grant or a role proposal is a
    /// row of a tenant's table, and the task is in no tenant (#923).
    /// Nothing was written.
    NoTenant,
    /// A login the login scalar does not parse, with the scalar's reason,
    /// or one the login field's `Validate` rules refuse (#1035): `scalar`
    /// is then empty and `reason` says which rule.
    InvalidLogin { scalar: String, reason: String },
    /// A display name the name scalar does not parse, with its reason, or
    /// one a rule of its column refuses: `scalar` is then empty and `reason`
    /// says so.
    InvalidName { scalar: String, reason: String },
    /// A descriptor the store cannot be built from.
    Descriptor(String),
    /// The database was busy or locked past its busy timeout (SQLite
    /// `SQLITE_BUSY` / `SQLITE_LOCKED`, D58/D116): answered as 503.
    Busy(Box<dyn std::error::Error + Send + Sync>),
    /// The database refused or failed a statement.
    Database(Box<dyn std::error::Error + Send + Sync>),
}

impl StoreError {
    pub(crate) fn database(message: impl Into<String>) -> StoreError {
        StoreError::Database(message.into().into())
    }
}

impl fmt::Display for StoreError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            StoreError::NotFound => f.write_str("identity: not found"),
            StoreError::LoginTaken => f.write_str("identity: the login is taken"),
            StoreError::NoTenant => f.write_str("identity: tenant context required"),
            StoreError::RoleNameTaken => f.write_str("identity: the role name is taken"),
            StoreError::NoRoles => f.write_str("identity: the schema has no roles"),
            StoreError::NoApiKeys => f.write_str("identity: the schema has no API keys"),
            StoreError::NoApiKeyBindings => {
                f.write_str("identity: the API key table has no binding columns")
            }
            StoreError::NoRoleProposals => {
                f.write_str("identity: the schema has no role proposals")
            }
            StoreError::NoOAuth => f.write_str("identity: the schema has no OAuth tables"),
            StoreError::NoExternalIdentities => {
                f.write_str("identity: the schema has no external identities")
            }
            StoreError::ExternalIdentityTaken => {
                f.write_str("identity: the external identity is another user's")
            }
            StoreError::NoDirectoryTeams => f.write_str("identity: the schema has no @team table"),
            StoreError::TeamTaken(reason) => write!(f, "identity: {reason}"),
            StoreError::TeamInUse => f.write_str("identity: a row holds the team"),
            StoreError::InvalidMember(id) => write!(
                f,
                "identity: {} is not the id of a user or a team of the directory's",
                serde_json::Value::from(id.as_str())
            ),
            StoreError::NotPending => f.write_str("identity: not pending"),
            StoreError::SelfApproval => {
                f.write_str("identity: the proposer cannot approve their own role proposal")
            }
            StoreError::InvalidLogin { scalar, reason } if scalar.is_empty() => {
                write!(f, "identity: {reason}")
            }
            StoreError::InvalidLogin { scalar, reason } => {
                write!(f, "identity: the login is not a {scalar}: {reason}")
            }
            StoreError::InvalidName { scalar, reason } if scalar.is_empty() => {
                write!(f, "identity: {reason}")
            }
            StoreError::InvalidName { scalar, reason } => {
                write!(f, "identity: the name is not a {scalar}: {reason}")
            }
            StoreError::Descriptor(reason) => write!(f, "identity: descriptor: {reason}"),
            StoreError::Busy(err) => write!(f, "identity: database busy: {err}"),
            StoreError::Database(err) => write!(f, "identity: {err}"),
        }
    }
}

impl std::error::Error for StoreError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            StoreError::Busy(err) | StoreError::Database(err) => Some(err.as_ref()),
            _ => None,
        }
    }
}

/// A user as the identity routes show one. Every id is in its key scalar's
/// wire form.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct User {
    pub id: String,
    pub login: String,
    pub name: String,
    /// The user's credential has `disabledAt` set.
    pub disabled: bool,
    /// The user's credential has `pendingAt` set: they wait for an
    /// administrator's approval (D81).
    pub pending: bool,
    /// The roles the user holds, by name. `get_user` and `list_users` fill
    /// them in; other methods leave them empty.
    pub roles: Vec<Role>,
}

/// A user and the password hash they sign in with.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct LoginRecord {
    pub user: User,
    /// The credential's PHC string: empty when the user has no credential,
    /// or one with no password.
    pub password_hash: String,
}

/// A session row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Session {
    pub id: String,
    pub user_id: String,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
    pub last_seen_at: Option<SystemTime>,
    pub revoked_at: Option<SystemTime>,
}

/// A session and its user.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SessionRecord {
    pub session: Session,
    pub user: User,
}

/// An API key row (D114).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ApiKey {
    pub id: String,
    pub user_id: String,
    pub name: String,
    /// Trailing display hint of the key's token, if stored.
    pub token_hint: Option<String>,
    /// The permissions the key was made with. `None` means every
    /// permission its user holds; a list, empty included, means the ones
    /// it names.
    pub permissions: Option<Vec<String>>,
    /// HTTP origins allowed to use the key; `None` means any origin.
    pub allowed_origins: Option<Vec<String>>,
    /// Client IP addresses or CIDRs allowed to use the key; `None` means any
    /// address.
    pub allowed_addresses: Option<Vec<String>>,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
    pub last_used_at: Option<SystemTime>,
    pub revoked_at: Option<SystemTime>,
}

/// An API key and its user.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ApiKeyRecord {
    pub api_key: ApiKey,
    pub user: User,
}

/// A role row.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Role {
    pub id: String,
    pub name: String,
    pub permissions: Vec<String>,
}

/// Role proposal kinds (#625).
pub const ROLE_PROPOSAL_KIND_UPDATE_ROLE: &str = "updateRole";
pub const ROLE_PROPOSAL_KIND_GRANT_ROLE: &str = "grantRole";

/// Role proposal statuses (#625).
pub const ROLE_PROPOSAL_STATUS_PENDING: &str = "pending";
pub const ROLE_PROPOSAL_STATUS_APPROVED: &str = "approved";
pub const ROLE_PROPOSAL_STATUS_DENIED: &str = "denied";

/// A role edit or role grant proposal row (#625).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RoleProposal {
    pub id: String,
    pub kind: String,
    pub status: String,
    pub role_id: String,
    pub user_id: Option<String>,
    pub role_name: Option<String>,
    pub permissions: Option<Vec<String>>,
    pub proposed_by: String,
    pub proposed_at: SystemTime,
    pub decided_by: Option<String>,
    pub decided_at: Option<SystemTime>,
}

/// A role proposal the store creates (#625).
#[derive(Clone, Debug)]
pub struct NewRoleProposal {
    pub kind: String,
    pub role_id: String,
    pub user_id: Option<String>,
    pub role_name: Option<String>,
    pub permissions: Option<Vec<String>>,
    pub proposed_by: String,
    pub proposed_at: SystemTime,
}

/// A user the store creates, with their credential.
#[derive(Clone, Debug)]
pub struct NewUser {
    /// The login as the caller gave it; the store parses it with the login
    /// scalar.
    pub login: String,
    /// The display name, written when the name column is not the login's,
    /// after the name scalar parses it. Empty means the parsed login.
    pub name: String,
    pub password_hash: String,
    pub at: SystemTime,
}

/// What [`Store::create_user_with`] marks a new user with and grants
/// them (D81), beside [`NewUser`].
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct NewUserGrants {
    /// Writes `pendingAt`: the user waits for an administrator's approval
    /// ([`Store::approve_user`]) before they sign in.
    pub pending: bool,
    /// The names of the roles the user is granted with their row, each
    /// created with no permissions when no role has the name. When role
    /// grants are a tenant's rows they are the task's tenant's (#923), and
    /// with none no user is created: [`StoreError::NoTenant`].
    pub roles: Vec<String>,
    /// When no role grant exists yet, makes the user the database's first
    /// administrator, as `identity bootstrap` would: never pending, and
    /// granted the role, created with its permissions when no role has the
    /// name, beside `roles`. Two users created at once make one
    /// administrator. When role grants are a tenant's rows the user is the
    /// first of the task's tenant, whatever another's hold, and in no tenant
    /// is refused as `roles` is. With a `@tenantMembers` table they are a
    /// member of that tenant too, no guest.
    pub first: Option<FirstUser>,
    /// The trust the login's email identity is written with (#815), in the
    /// same transaction, when the descriptor names a channel identity table
    /// and the login is an email address. When that table is a tenant's the
    /// row is written in the task's tenant (#923), and with none no user is
    /// created: [`StoreError::NoTenant`].
    pub identity_trust: LoginIdentityTrust,
    /// The issuer's subject the user signs in as (#1323), written in the
    /// same transaction. A subject that has a user is
    /// [`StoreError::ExternalIdentityTaken`], and no user is created.
    pub external: Option<ExternalSubject>,
    /// Makes the user a guest (#1360), where the `User` trait names the
    /// field that says so.
    pub guest: bool,
}

/// What a user is in a tenant, or in a database with none.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TenantStanding {
    /// Whether they have an active membership, where the store keeps any.
    pub member: bool,
    /// Whether they are a guest (#1360).
    pub guest: bool,
}

/// The most invitations one sign-in claims (#1360), oldest first. The next
/// one claims the rest.
pub const CLAIM_LIMIT: usize = 200;

/// An open invitation as a claim finds it (#1360): which it is, and in which
/// tenant.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OpenInvitation {
    /// The invitation's key as the database holds it.
    pub id: String,
    /// Its tenant; none for a table of no tenant.
    pub tenant: Option<String>,
}

/// Who an external issuer says a caller is (#1323): its `iss` and `sub`.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct ExternalSubject {
    pub issuer: String,
    pub subject: String,
}

/// The user an external subject signs in as, and when the subject's
/// `lastSeenAt` was last written.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExternalUserRecord {
    pub user: User,
    pub last_seen_at: Option<SystemTime>,
}

/// The trust a login's email identity is written with (#815): unverified,
/// or entered under `@userSessions({ emailConfirmation: "trusted" })`.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum LoginIdentityTrust {
    #[default]
    Unverified,
    Entered,
}

impl LoginIdentityTrust {
    /// The trust as the channel identity table holds it.
    pub fn as_str(self) -> &'static str {
        match self {
            LoginIdentityTrust::Unverified => "unverified",
            LoginIdentityTrust::Entered => "entered",
        }
    }
}

/// A user's live email channel identity for their login (#815), as
/// [`Store::login_identity`] answers it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LoginIdentity {
    /// The channel identity's id, in its key's wire form, which the
    /// notifier's verification takes.
    pub id: String,
    /// The address, normalised: the login in lower case.
    pub address: String,
    /// `unverified`, `verified` or `entered`.
    pub trust: String,
}

/// A login's address as the email channel identity a store writes for it
/// holds it (#815): trimmed and in lower case, or `None` for a login with
/// no `@`, which has none (identity_parity.json's loginAddresses).
pub fn login_address(login: &str) -> Option<String> {
    let address = login.trim().to_lowercase();
    address.contains('@').then_some(address)
}

/// [`NewUserGrants::first`]: the first administrator's role and the
/// permissions it is created with.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FirstUser {
    pub role: String,
    pub permissions: Vec<String>,
}

/// A session the store creates.
#[derive(Clone, Debug)]
pub struct NewSession {
    pub user_id: String,
    pub token_hash: String,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
}

/// An API key the store creates (D114). `new_api_key` makes the key's
/// text, whose `hash_token` is `token_hash` and `api_key_hint` is `token_hint`.
#[derive(Clone, Debug)]
pub struct NewApiKey {
    pub user_id: String,
    pub name: String,
    pub token_hash: String,
    pub token_hint: Option<String>,
    /// The permissions the key names, written as a role's are. `None`
    /// writes null: every permission its user holds.
    pub permissions: Option<Vec<String>>,
    /// HTTP origins allowed to use the key. `None` writes null.
    pub allowed_origins: Option<Vec<String>>,
    /// Client IPs or CIDRs allowed to use the key. `None` writes null.
    pub allowed_addresses: Option<Vec<String>>,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
}

/// The identity runtime's storage. Mutations the user model ties together
/// run in one transaction: `set_password` with its revocations,
/// `set_disabled` with a disable's revocations, of sessions and API keys
/// alike, `create_user` with the credential, and `delete_role` with the
/// role's grants.
#[async_trait]
pub trait Store: Send + Sync + 'static {
    /// The user whose login equals `login` once the login scalar parses it,
    /// with their password hash. A login the scalar refuses is
    /// [`StoreError::InvalidLogin`]; one no user has is
    /// [`StoreError::NotFound`].
    async fn find_login(&self, login: &str) -> Result<LoginRecord, StoreError>;
    /// [`Store::find_login`] by the user's id.
    async fn find_credential(&self, user_id: &str) -> Result<LoginRecord, StoreError>;
    /// The user with `id` and their roles.
    async fn get_user(&self, id: &str) -> Result<User, StoreError>;
    /// Every user with their roles, by login.
    async fn list_users(&self) -> Result<Vec<User>, StoreError>;
    /// Creates a user and their credential; the database generates the
    /// user's key. A taken login is [`StoreError::LoginTaken`], and a name
    /// the name scalar refuses [`StoreError::InvalidName`].
    async fn create_user(&self, user: NewUser) -> Result<User, StoreError>;
    /// [`Store::create_user`] with `grants` (D81), in the same transaction.
    /// The user it returns holds the roles it granted and is `pending`
    /// when it wrote `pendingAt`. Roles without a `UserRole` table are
    /// [`StoreError::NoRoles`].
    async fn create_user_with(
        &self,
        user: NewUser,
        grants: NewUserGrants,
    ) -> Result<User, StoreError>;
    /// Clears the credential's `pendingAt` (D81). A user who is not
    /// pending is [`StoreError::NotPending`].
    async fn approve_user(&self, user_id: &str) -> Result<(), StoreError>;

    /// Whether the descriptor names a channel identity table where a login
    /// that is an email address is written (#815).
    fn has_login_identities(&self) -> bool {
        false
    }
    /// The user's live email identity for their login (#815): the row of
    /// the channel identity table of kind email whose address is the login
    /// and whose principal is the user, not revoked. A user with none has
    /// one written with `trust`, as a sign-in does for a user created
    /// before the table was, or whose login changed: a new row, which takes
    /// no trust from the old address's. `None` when the store has no such
    /// table or the login is not an email address; a user that does not
    /// exist is [`StoreError::NotFound`]. A tenant's table holds a row of the
    /// user in each tenant they sign in at (#923): this one reads and writes
    /// the task's tenant's alone, and in no tenant is
    /// [`StoreError::NoTenant`].
    async fn login_identity(
        &self,
        _user_id: &str,
        _trust: LoginIdentityTrust,
        _at: SystemTime,
    ) -> Result<Option<LoginIdentity>, StoreError> {
        Ok(None)
    }
    /// Updates the user's login atomically and syncs their login-owned email
    /// channel identity (#815): revokes any live login-owned or old-login
    /// email identity row, and inserts a new login-owned row for the new
    /// address with `trust` if no live row already exists for it. Changing
    /// to the same normalised login is an idempotent no-op. A taken login is
    /// [`StoreError::LoginTaken`], an unparseable login is
    /// [`StoreError::InvalidLogin`], and a missing user is
    /// [`StoreError::NotFound`]. When the channel identity table is a
    /// tenant's, only the task's tenant's rows change (#923), and another
    /// tenant's follow at the user's next sign-in there; in no tenant a
    /// change is [`StoreError::NoTenant`].
    async fn change_login(
        &self,
        _user_id: &str,
        _new_login: &str,
        _trust: LoginIdentityTrust,
        _at: SystemTime,
    ) -> Result<User, StoreError> {
        Err(StoreError::database(
            "the store does not support change_login",
        ))
    }

    /// Writes the user's password hash and `passwordChangedAt`, and revokes
    /// the user's sessions but `keep_session` (none when `None`).
    async fn set_password(
        &self,
        user_id: &str,
        password_hash: &str,
        at: SystemTime,
        keep_session: Option<&str>,
    ) -> Result<(), StoreError>;
    /// Replaces the user's password hash when it is still `old_hash`,
    /// keeping `passwordChangedAt`: the same password at a new cost.
    async fn rehash_password(
        &self,
        user_id: &str,
        old_hash: &str,
        new_hash: &str,
    ) -> Result<(), StoreError>;
    /// Sets the credential's `disabledAt` to `at`, or clears it. Disabling
    /// also revokes the user's sessions and their live API keys, which
    /// enabling does not bring back.
    async fn set_disabled(
        &self,
        user_id: &str,
        disabled: bool,
        at: SystemTime,
    ) -> Result<(), StoreError>;

    /// Creates a session; the database generates its key.
    async fn create_session(&self, session: NewSession) -> Result<Session, StoreError>;
    /// The session whose token hash is `token_hash`, and its user.
    async fn find_session(&self, token_hash: &str) -> Result<SessionRecord, StoreError>;
    /// Sets `lastSeenAt` to `at` when it is null or before `stale_before`,
    /// so concurrent requests write it once.
    async fn touch_session(
        &self,
        session_id: &str,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError>;
    /// Sets the session's `revokedAt` when it is null.
    async fn revoke_session(&self, session_id: &str, at: SystemTime) -> Result<(), StoreError>;
    /// The user's sessions that are not revoked, newest first: by `createdAt`
    /// descending, then by the database's key descending (#656).
    async fn list_sessions(&self, user_id: &str) -> Result<Vec<Session>, StoreError>;
    /// Sets `revokedAt` on the user's session with `session_id` when it is
    /// null (#656). A session that does not exist, is another user's or is
    /// revoked already is [`StoreError::NotFound`].
    async fn revoke_user_session(
        &self,
        user_id: &str,
        session_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError>;
    /// Revokes every live session of the user but `except_session`.
    async fn revoke_user_sessions(
        &self,
        user_id: &str,
        except_session: Option<&str>,
        at: SystemTime,
    ) -> Result<(), StoreError>;

    /// Whether the descriptor names an API key table (D114). Without one,
    /// `find_api_key` answers [`StoreError::NotFound`] and the other API
    /// key methods [`StoreError::NoApiKeys`].
    fn has_api_keys(&self) -> bool;
    /// Creates an API key; the database generates its key.
    async fn create_api_key(&self, key: NewApiKey) -> Result<ApiKey, StoreError>;
    /// The API key whose token hash is `token_hash`, and its user.
    async fn find_api_key(&self, token_hash: &str) -> Result<ApiKeyRecord, StoreError>;
    /// Sets `lastUsedAt` to `at` when it is null or before `stale_before`,
    /// so concurrent requests write it once.
    async fn touch_api_key(
        &self,
        key_id: &str,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError>;
    /// The user's API keys that are not revoked, expired ones included,
    /// newest first: by `createdAt` descending, then by the database's key
    /// descending.
    async fn list_api_keys(&self, user_id: &str) -> Result<Vec<ApiKey>, StoreError>;
    /// Sets `revokedAt` on the user's API key with `key_id` when it is
    /// null. A key that does not exist, is another user's or is revoked
    /// already is [`StoreError::NotFound`].
    async fn revoke_api_key(
        &self,
        user_id: &str,
        key_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError>;
    /// Atomically replaces `token_hash` and `token_hint` on the user's live
    /// (non-revoked, non-expired at `now`) API key with `key_id`, returning
    /// the updated row or [`StoreError::NotFound`].
    async fn rotate_api_key(
        &self,
        user_id: &str,
        key_id: &str,
        token_hash: &str,
        token_hint: Option<&str>,
        now: SystemTime,
    ) -> Result<ApiKey, StoreError>;

    /// Whether the schema has a `UserRole` table. Without one, `user_roles`
    /// answers none and the other role methods [`StoreError::NoRoles`].
    ///
    /// When role grants are a tenant's rows (#923), `user_roles`,
    /// `grant_role` and `revoke_role`, and the roles `get_user`,
    /// `list_users` and `change_login` answer with, are the task's tenant's,
    /// and in a task with none are [`StoreError::NoTenant`]. The
    /// `_in_tenant` methods name the tenant themselves.
    fn has_roles(&self) -> bool;
    /// The roles the user holds, by name.
    async fn user_roles(&self, user_id: &str) -> Result<Vec<Role>, StoreError>;
    /// Every role, by name.
    async fn list_roles(&self) -> Result<Vec<Role>, StoreError>;
    /// The role with `id`.
    async fn get_role(&self, id: &str) -> Result<Role, StoreError>;
    /// Creates a role. A taken name is [`StoreError::RoleNameTaken`].
    async fn create_role(&self, name: &str, permissions: &[String]) -> Result<Role, StoreError>;
    /// Rewrites a role's name and permissions.
    async fn update_role(
        &self,
        id: &str,
        name: &str,
        permissions: &[String],
    ) -> Result<Role, StoreError>;
    /// Deletes a role and its grants.
    async fn delete_role(&self, id: &str) -> Result<(), StoreError>;
    /// Grants the user the role; a role already held stays granted. A user
    /// or role that does not exist is [`StoreError::NotFound`].
    async fn grant_role(
        &self,
        user_id: &str,
        role_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError>;
    /// Revokes the role from the user; one not held stays revoked. A user
    /// or role that does not exist is [`StoreError::NotFound`].
    async fn revoke_role(&self, user_id: &str, role_id: &str) -> Result<(), StoreError>;

    /// Whether the descriptor names a `UserRoleProposal` table (#625). When
    /// proposals are a tenant's rows (#923), each method opens, lists and
    /// decides the task's tenant's alone: another tenant's is
    /// [`StoreError::NotFound`], and a task with none
    /// [`StoreError::NoTenant`].
    fn has_role_proposals(&self) -> bool {
        false
    }
    /// Creates a pending role edit or role grant proposal (#625).
    async fn create_role_proposal(
        &self,
        _proposal: NewRoleProposal,
    ) -> Result<RoleProposal, StoreError> {
        Err(StoreError::NoRoleProposals)
    }
    /// Lists role proposals newest first, optionally filtered by status (#625).
    async fn list_role_proposals(
        &self,
        _status: Option<&str>,
    ) -> Result<Vec<RoleProposal>, StoreError> {
        Err(StoreError::NoRoleProposals)
    }
    /// Approves a pending proposal and applies the role edit or grant
    /// atomically (#625).
    async fn approve_role_proposal(
        &self,
        _id: &str,
        _reviewer_id: &str,
        _at: SystemTime,
    ) -> Result<RoleProposal, StoreError> {
        Err(StoreError::NoRoleProposals)
    }
    /// Denies a pending proposal (#625).
    async fn deny_role_proposal(
        &self,
        _id: &str,
        _reviewer_id: &str,
        _at: SystemTime,
    ) -> Result<RoleProposal, StoreError> {
        Err(StoreError::NoRoleProposals)
    }

    /// The OAuth 2.1 authorization server store over this database's OAuth
    /// tables (#695), or `None` when the descriptor names none.
    fn oauth(&self) -> Option<&dyn super::oauth_store::OAuthStore> {
        None
    }

    /// The storage of the users and teams an issuer's directory keeps
    /// (#1323), over the same database; `None` when the descriptor's
    /// `externalIdentity` has no `deactivatedAt` and `removedAt`, or for a
    /// store that keeps none.
    fn directory(&self) -> Option<&dyn super::directory_store::DirectoryStore> {
        None
    }

    /// Whether the descriptor names a `UserExternalIdentity` table (#1323).
    /// Without one the methods below answer
    /// [`StoreError::NoExternalIdentities`].
    fn has_external_identities(&self) -> bool {
        false
    }
    /// The user the issuer's subject signs in as, in one indexed read.
    /// [`StoreError::NotFound`] for a subject no user has. One who left the
    /// issuer's directory reads as disabled, whatever their credential says.
    async fn find_external_user(
        &self,
        _external: &ExternalSubject,
    ) -> Result<ExternalUserRecord, StoreError> {
        Err(StoreError::NoExternalIdentities)
    }
    /// Lets the issuer's subject sign in as the user with `login`. A
    /// subject that has a user, and a user another subject of the same
    /// issuer signs in as, are [`StoreError::ExternalIdentityTaken`].
    async fn link_external_identity(
        &self,
        _login: &str,
        _external: &ExternalSubject,
        _at: SystemTime,
    ) -> Result<(), StoreError> {
        Err(StoreError::NoExternalIdentities)
    }
    /// Sets the subject's `lastSeenAt` to `at` when it is null or before
    /// `stale_before`, so concurrent requests write it once.
    async fn touch_external_identity(
        &self,
        _external: &ExternalSubject,
        _at: SystemTime,
        _stale_before: SystemTime,
    ) -> Result<(), StoreError> {
        Err(StoreError::NoExternalIdentities)
    }
    /// Writes the user's display name and answers it as the name scalar
    /// parses it. A name the scalar refuses is [`StoreError::InvalidName`].
    /// A user type whose name is its login keeps it.
    async fn rename_user(&self, _user_id: &str, _name: &str) -> Result<String, StoreError> {
        Err(StoreError::database(
            "the store does not support rename_user",
        ))
    }

    /// Whether the descriptor declares a `@tenant` table.
    fn has_tenancy(&self) -> bool {
        false
    }

    /// Whether the descriptor declares a `@tenantMembers` membership table.
    fn has_tenant_members(&self) -> bool {
        false
    }

    /// Whether role grants carry a tenant foreign-key column.
    fn has_tenant_role_grants(&self) -> bool {
        false
    }

    /// Reports whether `user_id` has an active (non-revoked) membership in
    /// `tenant_id`. Returns `Ok(true)` when the store has no membership table.
    async fn is_tenant_member(&self, _tenant_id: &str, _user_id: &str) -> Result<bool, StoreError> {
        Ok(true)
    }

    /// What `user_id` is in `tenant_id`, or in no tenant: whether they are
    /// a member of it, as [`Store::is_tenant_member`] answers, and whether
    /// they are a guest (#1360), by their own row or by their membership.
    /// The service reads it on every request and keeps it past none. In no
    /// tenant, where the memberships mark guests, everyone is taken for one,
    /// since nothing says who is. A store with no word for guests has none.
    async fn standing(
        &self,
        tenant_id: Option<&str>,
        user_id: &str,
    ) -> Result<TenantStanding, StoreError> {
        let member = match tenant_id {
            Some(tenant) if self.has_tenant_members() => {
                self.is_tenant_member(tenant, user_id).await?
            }
            _ => true,
        };
        Ok(TenantStanding {
            member,
            guest: false,
        })
    }

    /// Whether the store has an `@invitations` table, whose invitations a
    /// sign-in claims (#1360).
    fn has_invitations(&self) -> bool {
        false
    }

    /// The address of the user's login while they have confirmed it: a live
    /// email channel identity of theirs with the trust `verified` holds the
    /// login they have now (#815). `entered` confirms nothing. A tenant's
    /// identities confirm in that tenant alone, the task's.
    async fn confirmed_address(&self, _user_id: &str) -> Result<Option<String>, StoreError> {
        Ok(None)
    }

    /// The open invitations of `address`, oldest first, at most
    /// [`CLAIM_LIMIT`]: of `tenant_id` alone, or with none of every tenant,
    /// where it reads which each is and whose, and nothing else.
    async fn open_invitations(
        &self,
        _address: &str,
        _tenant_id: Option<&str>,
        _at: SystemTime,
    ) -> Result<Vec<OpenInvitation>, StoreError> {
        Ok(Vec::new())
    }

    /// Claims one invitation for the user, in one transaction of its own
    /// tenant, and whether it did (#1360). One that is no longer open, or
    /// whose address is not `address`, whose row is gone or in the trash, or
    /// whose tenant ended the user's membership is left as it is, and so is
    /// every one for a user who is disabled or waits for approval.
    async fn claim_invitation(
        &self,
        _invitation: &OpenInvitation,
        _user_id: &str,
        _address: &str,
        _at: SystemTime,
    ) -> Result<bool, StoreError> {
        Ok(false)
    }

    /// Returns the roles `user_id` holds in `tenant_id`, ordered by name.
    /// Falls back to [`Store::user_roles`] when role grants are not
    /// tenant-scoped.
    async fn user_roles_in_tenant(
        &self,
        _tenant_id: &str,
        user_id: &str,
    ) -> Result<Vec<Role>, StoreError> {
        self.user_roles(user_id).await
    }

    /// Grants `role_id` to `user_id` within `tenant_id`.
    /// Falls back to [`Store::grant_role`] when role grants are not
    /// tenant-scoped.
    async fn grant_role_in_tenant(
        &self,
        _tenant_id: &str,
        user_id: &str,
        role_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        self.grant_role(user_id, role_id, at).await
    }

    /// Revokes `role_id` from `user_id` within `tenant_id`.
    /// Falls back to [`Store::revoke_role`] when role grants are not
    /// tenant-scoped.
    async fn revoke_role_in_tenant(
        &self,
        _tenant_id: &str,
        user_id: &str,
        role_id: &str,
    ) -> Result<(), StoreError> {
        self.revoke_role(user_id, role_id).await
    }

    /// Resolves a normalized request host to its tenant key via the `@tenant`
    /// table's host column, or `Ok(None)` if unmapped or unsupported.
    async fn resolve_tenant_by_host(&self, _host: &str) -> Result<Option<String>, StoreError> {
        Ok(None)
    }

    /// Resolves a tenant path key or identifier via the `@tenant` table, or
    /// `Ok(None)` if unmapped or unsupported.
    async fn resolve_tenant_by_key(&self, _key: &str) -> Result<Option<String>, StoreError> {
        Ok(None)
    }
}

/// Adapts an identity [`Store`] as a [`TenantHostLookup`] for
/// [`crate::tenancy::TenantLayer`].
#[derive(Clone)]
pub struct StoreTenantHostLookup {
    store: Arc<dyn Store>,
}

impl StoreTenantHostLookup {
    pub fn new(store: Arc<dyn Store>) -> Self {
        Self { store }
    }
}

impl fmt::Debug for StoreTenantHostLookup {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("StoreTenantHostLookup")
            .finish_non_exhaustive()
    }
}

#[async_trait]
impl TenantHostLookup for StoreTenantHostLookup {
    async fn resolve_host(&self, normalized_host: &str) -> Result<Option<String>, TenantError> {
        self.store
            .resolve_tenant_by_host(normalized_host)
            .await
            .map_err(|err| TenantError::LookupFailed(err.to_string()))
    }
}

/// Adapts an identity [`Store`] as a [`TenantKeyLookup`] for
/// [`crate::tenancy::TenantLayer`].
#[derive(Clone)]
pub struct StoreTenantKeyLookup {
    store: Arc<dyn Store>,
}

impl StoreTenantKeyLookup {
    pub fn new(store: Arc<dyn Store>) -> Self {
        Self { store }
    }
}

impl fmt::Debug for StoreTenantKeyLookup {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("StoreTenantKeyLookup")
            .finish_non_exhaustive()
    }
}

#[async_trait]
impl TenantKeyLookup for StoreTenantKeyLookup {
    async fn resolve_key(&self, key: &str) -> Result<Option<String>, TenantError> {
        self.store
            .resolve_tenant_by_key(key)
            .await
            .map_err(|err| TenantError::LookupFailed(err.to_string()))
    }
}
