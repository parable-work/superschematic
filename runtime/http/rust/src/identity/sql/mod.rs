//! The identity store over SQL, built from a schema's identity descriptor,
//! for Postgres and SQLite: the Rust port of the Go runtime's `SQLStore`,
//! statement for statement, so a database one writes the other reads.
//!
//! It quotes every name the descriptor gives, finds a login by equality
//! after the login scalar parses it, and leaves the case rule to the column
//! (`CITEXT`, `TEXT COLLATE NOCASE`). Keys are in their scalar's wire form
//! outside the store: an `Identity.UUID` key is its base62 form, as the
//! generated types write it, and hyphenated in the database. The store
//! deletes a role's grants itself, so it does not rely on the cascade.

mod client;
mod directory;
mod invitations;
mod oauth;

use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;

#[cfg(all(feature = "identity-postgres", feature = "postgres"))]
pub use client::PostgresPool;
#[cfg(feature = "identity-sqlite")]
pub use client::Rusqlite;
#[cfg(feature = "identity-postgres")]
pub use client::TokioPostgres;
pub use client::{Client, ClientError, Conn, Dialect, SqlValue};

use super::descriptor::{quote, Descriptor};
use super::login_rules::CompiledLoginRules;
use super::scalars::{KeyCodec, Scalars};
use super::store::{
    login_address, ApiKey, ApiKeyRecord, ExternalSubject, ExternalUserRecord, LoginIdentity,
    LoginIdentityTrust, LoginRecord, NewApiKey, NewRoleProposal, NewSession, NewUser,
    NewUserGrants, OpenInvitation, Role, RoleProposal, Session, SessionRecord, Store, StoreError,
    TenantStanding, User, ROLE_PROPOSAL_KIND_GRANT_ROLE, ROLE_PROPOSAL_KIND_UPDATE_ROLE,
    ROLE_PROPOSAL_STATUS_APPROVED, ROLE_PROPOSAL_STATUS_DENIED, ROLE_PROPOSAL_STATUS_PENDING,
};
use super::time::{format_sqlite, parse_timestamp};

/// The key of every table the loader adds, the API key table among them:
/// `AutoGenerate<Identity.UUID>`.
const SESSION_KEY_SCALAR: &str = "Identity.UUID";

/// The [`Store`] over a SQL [`Client`].
pub struct SqlStore {
    client: Box<dyn Client>,
    dialect: Dialect,
    descriptor: Descriptor,
    scalars: Arc<dyn Scalars>,
    user_key: KeyCodec,
    role_key: Option<KeyCodec>,
    session_key: KeyCodec,
    api_key_key: KeyCodec,
    proposal_key: KeyCodec,
    identity_key: KeyCodec,
    name_is_login: bool,
    /// The login field's `Validate` rules (#1035): a login the store writes
    /// is held to them.
    login_rules: CompiledLoginRules,
    t: Names,
    oauth: Option<oauth::OAuthNames>,
    directory: Option<directory::DirectoryNames>,
}

/// The quoted table and column names the statements use.
#[derive(Default)]
struct Names {
    user: String,
    user_key: String,
    user_login: String,
    user_name: String,
    session: String,
    session_id: String,
    session_user: String,
    token_hash: String,
    created_at: String,
    expires_at: String,
    last_seen_at: String,
    revoked_at: String,
    credential: String,
    credential_user: String,
    password_hash: String,
    password_changed_at: String,
    disabled: String,
    pending: String,
    role: String,
    role_key: String,
    role_name: String,
    role_permissions: String,
    grant: String,
    grant_user: String,
    grant_role: String,
    granted_at: String,
    grant_tenant: Option<String>,
    api_key: String,
    api_key_id: String,
    api_key_user: String,
    api_key_name: String,
    api_key_token_hash: String,
    api_key_token_hint: Option<String>,
    api_key_permissions: String,
    api_key_allowed_origins: Option<String>,
    api_key_allowed_addresses: Option<String>,
    api_key_created_at: String,
    api_key_expires_at: String,
    api_key_last_used_at: String,
    api_key_revoked_at: String,
    proposal: String,
    proposal_id: String,
    proposal_kind: String,
    proposal_status: String,
    proposal_role: String,
    proposal_user: String,
    proposal_role_name: String,
    proposal_permissions: String,
    proposal_proposed_by: String,
    proposal_proposed_at: String,
    proposal_decided_by: String,
    proposal_decided_at: String,
    proposal_tenant: Option<String>,
    tenant_table: Option<String>,
    tenant_key: Option<String>,
    tenant_host: Option<String>,
    members_table: Option<String>,
    members_tenant: Option<String>,
    members_user: Option<String>,
    members_created_at: Option<String>,
    members_revoked_at: Option<String>,
    members_guest: Option<String>,
    user_guest: Option<String>,
    identity: String,
    identity_id: String,
    identity_kind: String,
    identity_address: String,
    identity_principal_kind: String,
    identity_principal: String,
    identity_trust: String,
    identity_verified_at: String,
    identity_created_at: String,
    identity_revoked_at: String,
    identity_login_owned: Option<String>,
    identity_tenant: Option<String>,
    external: String,
    external_user: String,
    external_issuer: String,
    external_subject: String,
    external_created_at: String,
    external_last_seen_at: String,
}

fn db(err: ClientError) -> StoreError {
    if err.is_busy() {
        StoreError::Busy(Box::new(err))
    } else {
        StoreError::Database(Box::new(err))
    }
}

/// A statement runner: the client on its own, or a transaction.
#[async_trait]
trait Run: Send {
    async fn rows(
        &mut self,
        sql: &str,
        args: &[SqlValue],
    ) -> Result<Vec<Vec<SqlValue>>, StoreError>;
    async fn run(&mut self, sql: &str, args: &[SqlValue]) -> Result<u64, StoreError>;
}

struct Direct<'a>(&'a dyn Client);

#[async_trait]
impl Run for Direct<'_> {
    async fn rows(
        &mut self,
        sql: &str,
        args: &[SqlValue],
    ) -> Result<Vec<Vec<SqlValue>>, StoreError> {
        self.0.query(sql, args).await.map_err(db)
    }

    async fn run(&mut self, sql: &str, args: &[SqlValue]) -> Result<u64, StoreError> {
        self.0.execute(sql, args).await.map_err(db)
    }
}

#[async_trait]
impl Run for Box<dyn Conn + '_> {
    async fn rows(
        &mut self,
        sql: &str,
        args: &[SqlValue],
    ) -> Result<Vec<Vec<SqlValue>>, StoreError> {
        self.query(sql, args).await.map_err(db)
    }

    async fn run(&mut self, sql: &str, args: &[SqlValue]) -> Result<u64, StoreError> {
        self.execute(sql, args).await.map_err(db)
    }
}

/// Ends a transaction: commits it when `result` is a success, and rolls it
/// back otherwise.
async fn finish<T>(tx: Box<dyn Conn + '_>, result: Result<T, StoreError>) -> Result<T, StoreError> {
    match result {
        Ok(value) => {
            tx.commit().await.map_err(db)?;
            Ok(value)
        }
        Err(err) => {
            if let Err(rollback) = tx.rollback().await {
                tracing::warn!(error = %rollback, "identity: roll back a transaction");
            }
            Err(err)
        }
    }
}

/// A text column.
fn text(row: &[SqlValue], i: usize) -> Result<String, StoreError> {
    match row.get(i) {
        Some(SqlValue::Text(s)) => Ok(s.clone()),
        Some(SqlValue::Int(n)) => Ok(n.to_string()),
        other => Err(StoreError::database(format!(
            "column {i} is not text: {other:?}"
        ))),
    }
}

/// Whether a boolean column says no: false, or 0 as SQLite holds it. A null
/// and anything else say nothing, which is no "no".
fn is_false(row: &[SqlValue], i: usize) -> bool {
    match row.get(i) {
        Some(SqlValue::Bool(said)) => !said,
        Some(SqlValue::Int(said)) => *said == 0,
        _ => false,
    }
}

/// A nullable text column.
fn optional_text(row: &[SqlValue], i: usize) -> Result<Option<String>, StoreError> {
    match row.get(i) {
        Some(SqlValue::Null) => Ok(None),
        _ => text(row, i).map(Some),
    }
}

/// A nullable timestamp column: a time, or text in RFC 3339 or SQLite's
/// layout.
fn optional_time(row: &[SqlValue], i: usize) -> Result<Option<SystemTime>, StoreError> {
    match row.get(i) {
        Some(SqlValue::Null) => Ok(None),
        Some(SqlValue::Time(t)) => Ok(Some(*t)),
        Some(SqlValue::Text(s)) => parse_timestamp(s)
            .map(Some)
            .ok_or_else(|| StoreError::database(format!("cannot read {s:?} as a timestamp"))),
        other => Err(StoreError::database(format!(
            "column {i} is not a timestamp: {other:?}"
        ))),
    }
}

fn time(row: &[SqlValue], i: usize) -> Result<SystemTime, StoreError> {
    optional_time(row, i)?
        .ok_or_else(|| StoreError::database(format!("column {i} is null, not a timestamp")))
}

/// A column of permissions: a Postgres `TEXT[]`, or a JSON array in text,
/// an empty text read as an empty list. `None` when the column is null.
fn permission_list(value: Option<&SqlValue>) -> Result<Option<Vec<String>>, String> {
    match value {
        Some(SqlValue::Null) => Ok(None),
        Some(SqlValue::TextList(list)) => Ok(Some(list.clone())),
        Some(SqlValue::Text(s)) if s.is_empty() => Ok(Some(Vec::new())),
        Some(SqlValue::Text(s)) => serde_json::from_str::<Option<Vec<String>>>(s)
            .map(|list| Some(list.unwrap_or_default()))
            .map_err(|err| err.to_string()),
        other => Err(format!("not a list: {other:?}")),
    }
}

/// A role's permissions, none when the column is null.
fn permissions(row: &[SqlValue], i: usize, role: &str) -> Result<Vec<String>, StoreError> {
    permission_list(row.get(i))
        .map(Option::unwrap_or_default)
        .map_err(|err| StoreError::database(format!("read role {role}'s permissions: {err}")))
}

/// An API key's permissions. Null stays `None`, every permission its user
/// holds; anything else is the list the key names.
fn key_permissions(
    row: &[SqlValue],
    i: usize,
    key: &str,
) -> Result<Option<Vec<String>>, StoreError> {
    permission_list(row.get(i))
        .map_err(|err| StoreError::database(format!("read API key {key}'s permissions: {err}")))
}

/// Orders roles by name, in byte order, the same in every dialect and
/// collation.
fn sort_roles(roles: &mut [Role]) {
    roles.sort_by(|a, b| a.name.as_bytes().cmp(b.name.as_bytes()));
}

impl SqlStore {
    /// Builds a store over `client` from the identity descriptor's JSON
    /// (the generated types' `IDENTITY_DESCRIPTOR`). `scalars` parses logins,
    /// display names and keys; the login scalar must be one it has.
    pub fn new(
        client: impl Client,
        descriptor: &str,
        scalars: Arc<dyn Scalars>,
    ) -> Result<SqlStore, StoreError> {
        let descriptor = Descriptor::parse(descriptor)?;
        let login_scalar = &descriptor.user.login_scalar;
        if scalars.parse(login_scalar, "").is_none() {
            return Err(StoreError::Descriptor(format!(
                "the login scalar {login_scalar:?} is not one the scalar catalog has"
            )));
        }
        let login_rules = CompiledLoginRules::compile(descriptor.user.login_rules.as_ref())
            .map_err(StoreError::Descriptor)?;
        let (u, s, c) = (
            &descriptor.user,
            &descriptor.session,
            &descriptor.credential,
        );
        let mut t = Names {
            user: quote(&u.table),
            user_key: quote(&u.columns.key),
            user_login: quote(&u.columns.login),
            user_name: quote(&u.columns.name),
            user_guest: u.columns.guest.as_deref().map(quote),
            session: quote(&s.table),
            session_id: quote(&s.columns.id),
            session_user: quote(&s.columns.user),
            token_hash: quote(&s.columns.token_hash),
            created_at: quote(&s.columns.created_at),
            expires_at: quote(&s.columns.expires_at),
            last_seen_at: quote(&s.columns.last_seen_at),
            revoked_at: quote(&s.columns.revoked_at),
            credential: quote(&c.table),
            credential_user: quote(&c.columns.user),
            password_hash: quote(&c.columns.password_hash),
            password_changed_at: quote(&c.columns.password_changed_at),
            disabled: quote(&c.columns.disabled_at),
            pending: quote(&c.columns.pending_at),
            ..Names::default()
        };
        if let (Some(r), Some(g)) = (&descriptor.role, &descriptor.role_grant) {
            t.role = quote(&r.table);
            t.role_key = quote(&r.columns.key);
            t.role_name = quote(&r.columns.name);
            t.role_permissions = quote(&r.columns.permissions);
            t.grant = quote(&g.table);
            t.grant_user = quote(&g.columns.user);
            t.grant_role = quote(&g.columns.role);
            t.granted_at = quote(&g.columns.granted_at);
            t.grant_tenant = g.columns.tenant.as_deref().map(quote);
        }
        if let Some(k) = &descriptor.api_key {
            t.api_key = quote(&k.table);
            t.api_key_id = quote(&k.columns.id);
            t.api_key_user = quote(&k.columns.user);
            t.api_key_name = quote(&k.columns.name);
            t.api_key_token_hash = quote(&k.columns.token_hash);
            t.api_key_token_hint = k.columns.token_hint.as_deref().map(quote);
            t.api_key_permissions = quote(&k.columns.permissions);
            t.api_key_allowed_origins = k.columns.allowed_origins.as_deref().map(quote);
            t.api_key_allowed_addresses = k.columns.allowed_addresses.as_deref().map(quote);
            t.api_key_created_at = quote(&k.columns.created_at);
            t.api_key_expires_at = quote(&k.columns.expires_at);
            t.api_key_last_used_at = quote(&k.columns.last_used_at);
            t.api_key_revoked_at = quote(&k.columns.revoked_at);
        }
        if let Some(p) = &descriptor.role_proposal {
            t.proposal = quote(&p.table);
            t.proposal_id = quote(&p.columns.id);
            t.proposal_kind = quote(&p.columns.kind);
            t.proposal_status = quote(&p.columns.status);
            t.proposal_role = quote(&p.columns.role);
            t.proposal_user = quote(&p.columns.user);
            t.proposal_role_name = quote(&p.columns.role_name);
            t.proposal_permissions = quote(&p.columns.permissions);
            t.proposal_proposed_by = quote(&p.columns.proposed_by);
            t.proposal_proposed_at = quote(&p.columns.proposed_at);
            t.proposal_decided_by = quote(&p.columns.decided_by);
            t.proposal_decided_at = quote(&p.columns.decided_at);
            t.proposal_tenant = p.columns.tenant.as_deref().map(quote);
        }
        if let Some(ci) = &descriptor.channel_identity {
            t.identity = quote(&ci.table);
            t.identity_id = quote(&ci.columns.id);
            t.identity_kind = quote(&ci.columns.kind);
            t.identity_address = quote(&ci.columns.address);
            t.identity_principal_kind = quote(&ci.columns.principal_kind);
            t.identity_principal = quote(&ci.columns.principal);
            t.identity_trust = quote(&ci.columns.trust);
            t.identity_verified_at = quote(&ci.columns.verified_at);
            t.identity_created_at = quote(&ci.columns.created_at);
            t.identity_revoked_at = quote(&ci.columns.revoked_at);
            t.identity_login_owned = ci.columns.login_owned.as_deref().map(quote);
            t.identity_tenant = ci.columns.tenant.as_deref().map(quote);
        }
        if let Some(x) = &descriptor.external_identity {
            t.external = quote(&x.table);
            t.external_user = quote(&x.columns.user);
            t.external_issuer = quote(&x.columns.issuer);
            t.external_subject = quote(&x.columns.subject);
            t.external_created_at = quote(&x.columns.created_at);
            t.external_last_seen_at = quote(&x.columns.last_seen_at);
        }
        if let Some(tenancy) = &descriptor.tenancy {
            t.tenant_table = Some(quote(&tenancy.tenant_table));
            t.tenant_key = Some(quote(&tenancy.tenant_key));
            t.tenant_host = tenancy.host_column.as_deref().map(quote);
            if let Some(members) = &tenancy.members {
                t.members_table = Some(quote(&members.table));
                t.members_tenant = Some(quote(&members.columns.tenant));
                t.members_user = Some(quote(&members.columns.user));
                t.members_created_at = Some(quote(&members.columns.created_at));
                t.members_revoked_at = Some(quote(&members.columns.revoked_at));
                t.members_guest = members.columns.guest.as_deref().map(quote);
            }
        }
        let oauth = descriptor
            .oauth
            .as_ref()
            .map(oauth::OAuthNames::from_descriptor);
        let directory = directory::DirectoryNames::from_descriptor(&descriptor);
        Ok(SqlStore {
            dialect: client.dialect(),
            client: Box::new(client),
            user_key: KeyCodec::new(&u.key_scalar, scalars.as_ref()),
            role_key: descriptor
                .role
                .as_ref()
                .map(|r| KeyCodec::new(&r.key_scalar, scalars.as_ref())),
            session_key: KeyCodec::new(SESSION_KEY_SCALAR, scalars.as_ref()),
            api_key_key: KeyCodec::new(SESSION_KEY_SCALAR, scalars.as_ref()),
            proposal_key: KeyCodec::new(SESSION_KEY_SCALAR, scalars.as_ref()),
            identity_key: KeyCodec::new(SESSION_KEY_SCALAR, scalars.as_ref()),
            name_is_login: u.columns.name == u.columns.login,
            login_rules,
            scalars,
            t,
            oauth,
            directory,
            descriptor,
        })
    }

    /// The descriptor the store was built from.
    pub fn descriptor(&self) -> &Descriptor {
        &self.descriptor
    }

    /// The client the store runs its statements through.
    pub fn client(&self) -> &dyn Client {
        self.client.as_ref()
    }

    fn direct(&self) -> Direct<'_> {
        Direct(self.client.as_ref())
    }

    async fn begin(&self) -> Result<Box<dyn Conn + '_>, StoreError> {
        self.client.begin().await.map_err(db)
    }

    /// A statement written with `?` placeholders in the dialect's own:
    /// `$1`, `$2`, ... on Postgres, leaving quoted names and literals alone.
    fn sql(&self, query: &str) -> String {
        if self.dialect != Dialect::Postgres {
            return query.to_owned();
        }
        let mut out = String::with_capacity(query.len() + 8);
        let mut n = 0;
        let mut quoted: Option<char> = None;
        for c in query.chars() {
            match quoted {
                Some(q) if c == q => quoted = None,
                Some(_) => {}
                None if c == '"' || c == '\'' => quoted = Some(c),
                None if c == '?' => {
                    n += 1;
                    out.push_str(&format!("${n}"));
                    continue;
                }
                None => {}
            }
            out.push(c);
        }
        out
    }

    /// A timestamp as the dialect stores it.
    fn time_arg(&self, t: SystemTime) -> SqlValue {
        match self.dialect {
            Dialect::Postgres => SqlValue::Time(t),
            Dialect::Sqlite => SqlValue::Text(format_sqlite(t)),
        }
    }

    /// A role's permissions, or an API key's, as the dialect stores them.
    fn permissions_arg(&self, permissions: &[String]) -> SqlValue {
        match self.dialect {
            Dialect::Postgres => SqlValue::TextList(permissions.to_vec()),
            Dialect::Sqlite => SqlValue::Text(
                serde_json::to_string(permissions).unwrap_or_else(|_| "[]".to_owned()),
            ),
        }
    }

    fn user_key(&self, id: &str) -> Result<String, StoreError> {
        self.user_key
            .to_db(id, self.scalars.as_ref())
            .ok_or(StoreError::NotFound)
    }

    fn session_key(&self, id: &str) -> Result<String, StoreError> {
        self.session_key
            .to_db(id, self.scalars.as_ref())
            .ok_or(StoreError::NotFound)
    }

    fn api_key_key(&self, id: &str) -> Result<String, StoreError> {
        self.api_key_key
            .to_db(id, self.scalars.as_ref())
            .ok_or(StoreError::NotFound)
    }

    fn proposal_key(&self, id: &str) -> Result<String, StoreError> {
        self.proposal_key
            .to_db(id, self.scalars.as_ref())
            .ok_or(StoreError::NotFound)
    }

    fn role_codec(&self) -> Result<&KeyCodec, StoreError> {
        self.role_key.as_ref().ok_or(StoreError::NoRoles)
    }

    fn role_key(&self, id: &str) -> Result<String, StoreError> {
        self.role_codec()?
            .to_db(id, self.scalars.as_ref())
            .ok_or(StoreError::NotFound)
    }

    /// The login scalar's parse of `login`.
    fn parse_login(&self, login: &str) -> Result<String, StoreError> {
        let scalar = &self.descriptor.user.login_scalar;
        match self.scalars.parse(scalar, login) {
            Some(Ok(parsed)) => Ok(parsed),
            Some(Err(reason)) => Err(StoreError::InvalidLogin {
                scalar: scalar.clone(),
                reason,
            }),
            None => Err(StoreError::Descriptor(format!(
                "the login scalar {scalar:?} is not one the scalar catalog has"
            ))),
        }
    }

    /// `parse_login` for a login the store is about to write, a new user's
    /// or a changed one: the parse must also pass the login field's
    /// `Validate` rules (#1035).
    fn parse_new_login(&self, login: &str) -> Result<String, StoreError> {
        let parsed = self.parse_login(login)?;
        match self.login_rules.refusal(&parsed) {
            Some(reason) => Err(StoreError::InvalidLogin {
                scalar: String::new(),
                reason,
            }),
            None => Ok(parsed),
        }
    }

    /// The name scalar's parse of a display name the store is about to
    /// write. The name column has its scalar's bounds; a name outside them
    /// is the caller's, not a failed write.
    fn parse_name(&self, name: &str) -> Result<String, StoreError> {
        let scalar = &self.descriptor.user.name_scalar;
        match self.scalars.parse(scalar, name) {
            Some(Err(reason)) => Err(StoreError::InvalidName {
                scalar: scalar.clone(),
                reason,
            }),
            Some(Ok(parsed)) => Ok(parsed),
            None => Ok(name.to_owned()),
        }
    }

    /// Normalises a stored login for equality checks, falling back to
    /// trim/lowercase if a legacy row is non-conforming.
    fn normalize_stored_login(&self, login: &str) -> String {
        self.parse_login(login)
            .unwrap_or_else(|_| login.trim().to_lowercase())
    }

    /// A boolean true literal in the store's SQL dialect.
    fn bool_true(&self) -> &'static str {
        match self.dialect {
            Dialect::Postgres => "TRUE",
            Dialect::Sqlite => "1",
        }
    }

    /// Whether a row of `table` has `key` in `column`.
    async fn exists(
        &self,
        q: &mut dyn Run,
        table: &str,
        column: &str,
        key: &str,
    ) -> Result<bool, StoreError> {
        let rows = q
            .rows(
                &self.sql(&format!("SELECT 1 FROM {table} WHERE {column} = ?")),
                &[key.into()],
            )
            .await?;
        Ok(!rows.is_empty())
    }

    async fn require(
        &self,
        q: &mut dyn Run,
        table: &str,
        column: &str,
        key: &str,
    ) -> Result<(), StoreError> {
        if self.exists(q, table, column, key).await? {
            Ok(())
        } else {
            Err(StoreError::NotFound)
        }
    }

    /// Selects a user's key, login, name, `disabledAt`, `pendingAt` and
    /// password hash, the credential joined when there is one.
    fn user_select(&self) -> String {
        let t = &self.t;
        format!(
            "SELECT u.{}, u.{}, u.{}, c.{}, c.{}, c.{} FROM {} u LEFT JOIN {} c ON c.{} = u.{}",
            t.user_key,
            t.user_login,
            t.user_name,
            t.disabled,
            t.pending,
            t.password_hash,
            t.user,
            t.credential,
            t.credential_user,
            t.user_key
        )
    }

    fn scan_user(&self, row: &[SqlValue]) -> Result<LoginRecord, StoreError> {
        Ok(LoginRecord {
            user: User {
                id: self.user_key.to_wire(&text(row, 0)?),
                login: text(row, 1)?,
                name: text(row, 2)?,
                disabled: optional_time(row, 3)?.is_some(),
                pending: optional_time(row, 4)?.is_some(),
                roles: Vec::new(),
            },
            password_hash: optional_text(row, 5)?.unwrap_or_default(),
        })
    }

    async fn find_user(&self, column: &str, arg: String) -> Result<LoginRecord, StoreError> {
        self.find_user_in(&mut self.direct(), column, arg).await
    }

    async fn find_user_in(
        &self,
        q: &mut dyn Run,
        column: &str,
        arg: String,
    ) -> Result<LoginRecord, StoreError> {
        let query = self.sql(&format!("{} WHERE u.{column} = ?", self.user_select()));
        let rows = q.rows(&query, &[arg.into()]).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        self.scan_user(row)
    }

    /// The roles the user with the database key `key` holds, by name, in
    /// `tenant` when role grants are a tenant's rows, read in `q`, a
    /// transaction that names the tenant ([`Self::set_tenant_local`]).
    async fn user_roles_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        key: &str,
    ) -> Result<Vec<Role>, StoreError> {
        if !self.has_roles() {
            return Ok(Vec::new());
        }
        let (query, args) = self.user_roles_query(tenant, key);
        self.sorted_roles(&q.rows(&query, &args).await?)
    }

    fn user_roles_query(&self, tenant: Option<&str>, key: &str) -> (String, Vec<SqlValue>) {
        let t = &self.t;
        let query = format!(
            "SELECT r.{}, r.{}, r.{} FROM {} g JOIN {} r ON r.{} = g.{} WHERE g.{} = ?{}",
            t.role_key,
            t.role_name,
            t.role_permissions,
            t.grant,
            t.role,
            t.role_key,
            t.grant_role,
            t.grant_user,
            and_tenant(t.grant_tenant.as_deref(), "g.")
        );
        let mut args = vec![key.into()];
        args.extend(tenant.map(SqlValue::from));
        (self.sql(&query), args)
    }

    fn sorted_roles(&self, rows: &[Vec<SqlValue>]) -> Result<Vec<Role>, StoreError> {
        let mut roles: Vec<Role> = self
            .scan_roles(rows, false)?
            .into_iter()
            .map(|(_, role)| role)
            .collect();
        sort_roles(&mut roles);
        Ok(roles)
    }

    /// [`Self::user_roles_in`] outside a transaction, of a schema with roles.
    async fn read_user_roles(
        &self,
        tenant: Option<&str>,
        key: &str,
    ) -> Result<Vec<Role>, StoreError> {
        let (query, args) = self.user_roles_query(tenant, key);
        self.sorted_roles(&self.rows_in_tenant(tenant, &query, &args).await?)
    }

    /// The tenant role grants are written and read in (#923): the task's,
    /// which `TenantLayer` sets for a request, and `None` when they are no
    /// tenant's. A tenant's grants in a task with none are
    /// [`StoreError::NoTenant`].
    fn grant_tenant(&self) -> Result<Option<String>, StoreError> {
        task_tenant(self.t.grant_tenant.as_deref())
    }

    /// [`Self::grant_tenant`] for role proposals.
    fn proposal_tenant(&self) -> Result<Option<String>, StoreError> {
        task_tenant(self.t.proposal_tenant.as_deref())
    }

    /// Names `tenant` to Postgres's row-level security from here to the end
    /// of `q`, a transaction. SQLite has none, so every statement over a
    /// tenant's table names the tenant beside this.
    async fn set_tenant_local(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
    ) -> Result<(), StoreError> {
        if let Some(tenant) = tenant.filter(|_| self.dialect == Dialect::Postgres) {
            q.rows(
                "SELECT set_config('app.tenant_id', $1, true)",
                &[tenant.into()],
            )
            .await?;
        }
        Ok(())
    }

    /// Lets the rest of `q`, a transaction, reach every tenant's grants on
    /// Postgres: a deleted role's go in each.
    async fn set_tenant_bypass(&self, q: &mut dyn Run) -> Result<(), StoreError> {
        if self.dialect == Dialect::Postgres && self.t.grant_tenant.is_some() {
            q.rows("SELECT set_config('app.tenant_bypass', 'on', true)", &[])
                .await?;
        }
        Ok(())
    }

    /// The rows of a query over a table of `tenant`'s, `None` when it is no
    /// tenant's.
    async fn rows_in_tenant(
        &self,
        tenant: Option<&str>,
        sql: &str,
        args: &[SqlValue],
    ) -> Result<Vec<Vec<SqlValue>>, StoreError> {
        if tenant.is_none() || self.dialect == Dialect::Sqlite {
            return self.direct().rows(sql, args).await;
        }
        let mut tx = self.begin().await?;
        let result = async {
            self.set_tenant_local(&mut tx, tenant).await?;
            tx.rows(sql, args).await
        }
        .await;
        finish(tx, result).await
    }

    fn role_select(&self) -> String {
        let t = &self.t;
        format!(
            "SELECT r.{}, r.{}, r.{} FROM {} r",
            t.role_key, t.role_name, t.role_permissions, t.role
        )
    }

    /// Reads roles from rows of key, name and permissions, after the
    /// holder's key when `with_user`.
    fn scan_roles(
        &self,
        rows: &[Vec<SqlValue>],
        with_user: bool,
    ) -> Result<Vec<(String, Role)>, StoreError> {
        let codec = self.role_codec()?;
        let offset = usize::from(with_user);
        rows.iter()
            .map(|row| {
                let user = if with_user {
                    self.user_key.to_wire(&text(row, 0)?)
                } else {
                    String::new()
                };
                let name = text(row, offset + 1)?;
                let role = Role {
                    id: codec.to_wire(&text(row, offset)?),
                    permissions: permissions(row, offset + 2, &name)?,
                    name,
                };
                Ok((user, role))
            })
            .collect()
    }

    async fn get_role_in(&self, q: &mut dyn Run, key: &str) -> Result<Role, StoreError> {
        let query = self.sql(&format!(
            "{} WHERE r.{} = ?",
            self.role_select(),
            self.t.role_key
        ));
        let rows = q.rows(&query, &[key.into()]).await?;
        self.scan_roles(&rows, false)?
            .into_iter()
            .next()
            .map(|(_, role)| role)
            .ok_or(StoreError::NotFound)
    }

    /// Revokes the live sessions of the user with the database key `key`,
    /// but the session with the database key `keep`.
    async fn revoke_user_sessions_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        keep: Option<&str>,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let mut query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            t.session, t.revoked_at, t.session_user, t.revoked_at
        );
        let mut args = vec![self.time_arg(at), key.into()];
        if let Some(keep) = keep {
            query.push_str(&format!(" AND {} <> ?", t.session_id));
            args.push(keep.into());
        }
        q.run(&self.sql(&query), &args).await.map(drop)
    }

    /// An API key's columns as `scan_api_key` reads them, of the table
    /// aliased `k`.
    fn api_key_columns(&self) -> String {
        self.api_key_columns_for(Some("k"))
    }

    /// An API key's columns with an optional table alias (`None` for
    /// `RETURNING` clauses), substituting typed `NULL` expressions for optional
    /// columns omitted by older v1 descriptors.
    fn api_key_columns_for(&self, alias: Option<&str>) -> String {
        let t = &self.t;
        let col = |name: &str| match alias {
            Some(prefix) => format!("{prefix}.{name}"),
            None => name.to_owned(),
        };
        let hint = t
            .api_key_token_hint
            .as_deref()
            .map_or_else(|| "CAST(NULL AS TEXT)".to_owned(), col);
        let origins = t
            .api_key_allowed_origins
            .as_deref()
            .map_or_else(|| "CAST(NULL AS TEXT)".to_owned(), col);
        let addresses = t
            .api_key_allowed_addresses
            .as_deref()
            .map_or_else(|| "CAST(NULL AS TEXT)".to_owned(), col);
        format!(
            "{}, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}",
            col(&t.api_key_id),
            col(&t.api_key_user),
            col(&t.api_key_name),
            hint,
            col(&t.api_key_permissions),
            origins,
            addresses,
            col(&t.api_key_created_at),
            col(&t.api_key_expires_at),
            col(&t.api_key_last_used_at),
            col(&t.api_key_revoked_at)
        )
    }

    /// The API key the first 11 columns of `row` hold, in `api_key_columns`'
    /// order.
    fn scan_api_key(&self, row: &[SqlValue]) -> Result<ApiKey, StoreError> {
        let id = self.api_key_key.to_wire(&text(row, 0)?);
        let token_hint = optional_text(row, 3)?.filter(|s| !s.is_empty());
        Ok(ApiKey {
            user_id: self.user_key.to_wire(&text(row, 1)?),
            name: text(row, 2)?,
            token_hint,
            permissions: key_permissions(row, 4, &id)?,
            allowed_origins: key_permissions(row, 5, &id)?,
            allowed_addresses: key_permissions(row, 6, &id)?,
            created_at: time(row, 7)?,
            expires_at: time(row, 8)?,
            last_used_at: optional_time(row, 9)?,
            revoked_at: optional_time(row, 10)?,
            id,
        })
    }

    /// Revokes the live API keys of the user with the database key `key`,
    /// when the descriptor names their table.
    async fn revoke_user_api_keys_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        if !self.has_api_keys() {
            return Ok(());
        }
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            t.api_key, t.api_key_revoked_at, t.api_key_user, t.api_key_revoked_at
        );
        q.run(&self.sql(&query), &[self.time_arg(at), key.into()])
            .await
            .map(drop)
    }

    async fn create_user_in(
        &self,
        q: &mut dyn Run,
        login: &str,
        name: &str,
        password_hash: &str,
        at: SystemTime,
        pending: bool,
    ) -> Result<String, StoreError> {
        let t = &self.t;
        let (columns, values, mut args) = if self.name_is_login {
            (t.user_login.clone(), "?", vec![SqlValue::from(login)])
        } else {
            (
                format!("{}, {}", t.user_login, t.user_name),
                "?, ?",
                vec![login.into(), name.into()],
            )
        };
        let query = format!(
            "INSERT INTO {} ({columns}) VALUES ({values}) ON CONFLICT ({}) DO NOTHING RETURNING {}",
            t.user, t.user_login, t.user_key
        );
        let rows = q.rows(&self.sql(&query), &args).await?;
        let key = match rows.first() {
            Some(row) => text(row, 0)?,
            None => return Err(StoreError::LoginTaken),
        };
        let pending_at = if pending {
            self.time_arg(at)
        } else {
            SqlValue::Null
        };
        args = vec![
            key.as_str().into(),
            password_hash.into(),
            self.time_arg(at),
            pending_at,
        ];
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}) VALUES (?, ?, ?, ?)",
            t.credential, t.credential_user, t.password_hash, t.password_changed_at, t.pending
        );
        q.run(&self.sql(&query), &args).await?;
        Ok(key)
    }

    /// The tenant a login's email identity is written and read in (#923), in
    /// `q`, a transaction: the task's, which `TenantLayer` sets for a
    /// request, and `None` when the table is no tenant's. A tenant's table
    /// in a task with none is [`StoreError::NoTenant`]; nothing sets the
    /// bypass. On Postgres row-level security reads the tenant from here to
    /// the transaction's end, and the statements name it on both databases.
    async fn login_identity_tenant_in(
        &self,
        q: &mut dyn Run,
    ) -> Result<Option<String>, StoreError> {
        let tenant = task_tenant(self.t.identity_tenant.as_deref())?;
        self.set_tenant_local(q, tenant.as_deref()).await?;
        Ok(tenant)
    }

    /// The end of a `WHERE` that keeps a statement over the channel identity
    /// table to the tenant, whose argument comes last.
    fn in_identity_tenant(&self) -> String {
        and_tenant(self.t.identity_tenant.as_deref(), "")
    }

    /// Writes the login's email identity for the user with the database key
    /// `key` (#815), when the descriptor names a channel identity table and
    /// the login is an email address, in the task's tenant when the table is
    /// a tenant's.
    async fn write_login_identity_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        login: &str,
        trust: LoginIdentityTrust,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let Some(address) = login_address(login).filter(|_| self.has_login_identities()) else {
            return Ok(());
        };
        let tenant = self.login_identity_tenant_in(q).await?;
        self.insert_login_identity_in(q, tenant.as_deref(), key, &address, trust, at)
            .await
    }

    /// Inserts the email identity of `address`. An entered row is verified
    /// as it is written, as the notifier's `add_identity` writes one.
    async fn insert_login_identity_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        key: &str,
        address: &str,
        trust: LoginIdentityTrust,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let mut cols = vec![
            &t.identity_kind,
            &t.identity_address,
            &t.identity_principal_kind,
            &t.identity_principal,
            &t.identity_trust,
            &t.identity_verified_at,
            &t.identity_created_at,
        ];
        let verified_at = if trust == LoginIdentityTrust::Entered {
            self.time_arg(at)
        } else {
            SqlValue::Null
        };
        let mut args = vec![
            "email".into(),
            address.into(),
            "user".into(),
            key.into(),
            trust.as_str().into(),
            verified_at,
            self.time_arg(at),
        ];
        if let (Some(column), Some(tenant)) = (&t.identity_tenant, tenant) {
            cols.push(column);
            args.push(tenant.into());
        }
        let mut vals = vec!["?"; cols.len()];
        if let Some(login_owned) = &t.identity_login_owned {
            cols.push(login_owned);
            vals.push(self.bool_true());
        }
        let query = format!(
            "INSERT INTO {} ({}) VALUES ({})",
            t.identity,
            cols.iter()
                .map(|col| col.as_str())
                .collect::<Vec<_>>()
                .join(", "),
            vals.join(", ")
        );
        q.run(&self.sql(&query), &args).await.map(drop)
    }

    /// The live email identity of the user with the database key `key` at
    /// `address`, in `tenant` when the table is a tenant's: its id in wire
    /// form and its trust.
    async fn find_login_identity_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        key: &str,
        address: &str,
    ) -> Result<Option<(String, String)>, StoreError> {
        let t = &self.t;
        let query = format!(
            "SELECT {}, {} FROM {} WHERE {} = ? AND {} = ? AND {} = ? AND {} IS NULL{} ORDER BY {}, {} LIMIT 1",
            t.identity_id,
            t.identity_trust,
            t.identity,
            t.identity_kind,
            t.identity_address,
            t.identity_principal,
            t.identity_revoked_at,
            self.in_identity_tenant(),
            t.identity_created_at,
            t.identity_id
        );
        let mut args: Vec<SqlValue> = vec!["email".into(), address.into(), key.into()];
        args.extend(tenant.map(SqlValue::from));
        let rows = q.rows(&self.sql(&query), &args).await?;
        match rows.first() {
            Some(row) => Ok(Some((
                self.identity_key.to_wire(&text(row, 0)?),
                text(row, 1)?,
            ))),
            None => Ok(None),
        }
    }

    async fn login_identity_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        trust: LoginIdentityTrust,
        at: SystemTime,
    ) -> Result<Option<LoginIdentity>, StoreError> {
        let login = self
            .find_user_in(q, &self.t.user_key, key.to_owned())
            .await?
            .user
            .login;
        let Some(address) = login_address(&login) else {
            return Ok(None);
        };
        let tenant = self.login_identity_tenant_in(q).await?;
        let tenant = tenant.as_deref();
        let t = &self.t;
        if let Some(login_owned) = &t.identity_login_owned {
            let revoke = format!(
                "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ? AND {login_owned} = {} AND {} <> ? AND {} IS NULL{}",
                t.identity,
                t.identity_revoked_at,
                t.identity_principal,
                t.identity_kind,
                self.bool_true(),
                t.identity_address,
                t.identity_revoked_at,
                self.in_identity_tenant()
            );
            let mut args = vec![
                self.time_arg(at),
                key.into(),
                "email".into(),
                address.as_str().into(),
            ];
            args.extend(tenant.map(SqlValue::from));
            q.run(&self.sql(&revoke), &args).await?;
        }
        let found = match self
            .find_login_identity_in(q, tenant, key, &address)
            .await?
        {
            Some(found) => Some(found),
            None => {
                self.insert_login_identity_in(q, tenant, key, &address, trust, at)
                    .await?;
                self.find_login_identity_in(q, tenant, key, &address)
                    .await?
            }
        };
        let (id, trust) = found.ok_or_else(|| {
            StoreError::database("the login's email identity is missing once written")
        })?;
        Ok(Some(LoginIdentity { id, address, trust }))
    }

    async fn change_login_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        parsed: &str,
        trust: LoginIdentityTrust,
        at: SystemTime,
    ) -> Result<User, StoreError> {
        let t = &self.t;
        let mut rec = self.find_user_in(q, &t.user_key, key.to_owned()).await?;
        let grant_tenant = self.grant_tenant()?;
        let grant_tenant = grant_tenant.as_deref();
        self.set_tenant_local(q, grant_tenant).await?;
        if parsed == self.normalize_stored_login(&rec.user.login) {
            rec.user.roles = self.user_roles_in(q, grant_tenant, key).await?;
            return Ok(rec.user);
        }
        let taken = format!(
            "SELECT 1 FROM {} WHERE {} = ? AND {} <> ?",
            t.user, t.user_login, t.user_key
        );
        if !q
            .rows(&self.sql(&taken), &[parsed.into(), key.into()])
            .await?
            .is_empty()
        {
            return Err(StoreError::LoginTaken);
        }
        let update = format!(
            "UPDATE {} SET {} = ? WHERE {} = ?",
            t.user, t.user_login, t.user_key
        );
        match q
            .run(&self.sql(&update), &[parsed.into(), key.into()])
            .await
        {
            Err(StoreError::Database(err)) if is_unique_violation(err.as_ref()) => {
                return Err(StoreError::LoginTaken);
            }
            other => other?,
        };
        if let Some(new_address) = login_address(parsed).filter(|_| self.has_login_identities()) {
            let tenant = self.login_identity_tenant_in(q).await?;
            let tenant = tenant.as_deref();
            let old_address = login_address(&rec.user.login);
            let owned = t
                .identity_login_owned
                .as_ref()
                .map(|column| format!("{column} = {}", self.bool_true()));
            let old = old_address
                .as_ref()
                .map(|_| format!("{} = ?", t.identity_address));
            let replaced = match (owned, old) {
                (Some(owned), Some(old)) => Some(format!("({owned} OR {old})")),
                (owned, old) => owned.or(old),
            };
            if let Some(replaced) = replaced {
                let revoke = format!(
                    "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ? AND {} IS NULL AND {} <> ? AND {replaced}{}",
                    t.identity,
                    t.identity_revoked_at,
                    t.identity_principal,
                    t.identity_kind,
                    t.identity_revoked_at,
                    t.identity_address,
                    self.in_identity_tenant()
                );
                let mut args = vec![
                    self.time_arg(at),
                    key.into(),
                    "email".into(),
                    new_address.as_str().into(),
                ];
                args.extend(old_address.map(SqlValue::from));
                args.extend(tenant.map(SqlValue::from));
                q.run(&self.sql(&revoke), &args).await?;
            }
            if self
                .find_login_identity_in(q, tenant, key, &new_address)
                .await?
                .is_none()
            {
                self.insert_login_identity_in(q, tenant, key, &new_address, trust, at)
                    .await?;
            }
        }
        let mut updated = self
            .find_user_in(q, &t.user_key, key.to_owned())
            .await?
            .user;
        updated.roles = self.user_roles_in(q, grant_tenant, key).await?;
        Ok(updated)
    }

    /// Writes the row of a subject that signs in as the user with the
    /// database key `key`, in `q`, a transaction.
    async fn insert_external_identity_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        external: &ExternalSubject,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}) VALUES (?, ?, ?, ?, ?) ON CONFLICT ({}, {}) DO NOTHING RETURNING {}",
            t.external,
            t.external_user,
            t.external_issuer,
            t.external_subject,
            t.external_created_at,
            t.external_last_seen_at,
            t.external_issuer,
            t.external_subject,
            t.external_subject
        );
        let written = q
            .rows(
                &self.sql(&query),
                &[
                    key.into(),
                    external.issuer.as_str().into(),
                    external.subject.as_str().into(),
                    self.time_arg(at),
                    self.time_arg(at),
                ],
            )
            .await?;
        if written.is_empty() {
            return Err(StoreError::ExternalIdentityTaken);
        }
        Ok(())
    }

    async fn link_external_identity_in(
        &self,
        q: &mut dyn Run,
        login: &str,
        external: &ExternalSubject,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        // The lock makes a second link of the same user wait and then find
        // the first's row; a SQLite transaction holds the database's one
        // write lock from its BEGIN IMMEDIATE.
        let lock = match self.dialect {
            Dialect::Postgres => " FOR UPDATE",
            Dialect::Sqlite => "",
        };
        let find = format!(
            "SELECT {} FROM {} WHERE {} = ?{lock}",
            t.user_key, t.user, t.user_login
        );
        let rows = q.rows(&self.sql(&find), &[login.into()]).await?;
        let key = text(rows.first().ok_or(StoreError::NotFound)?, 0)?;
        let linked = format!(
            "SELECT 1 FROM {} WHERE {} = ? AND {} = ?",
            t.external, t.external_user, t.external_issuer
        );
        let args = [key.as_str().into(), external.issuer.as_str().into()];
        if !q.rows(&self.sql(&linked), &args).await?.is_empty() {
            return Err(StoreError::ExternalIdentityTaken);
        }
        self.insert_external_identity_in(q, &key, external, at)
            .await
    }

    /// The query that finds a role grant, in `tenant` when they are a
    /// tenant's.
    fn any_grant_query(&self, tenant: Option<&str>) -> (String, Vec<SqlValue>) {
        let t = &self.t;
        let (filter, args) = match (&t.grant_tenant, tenant) {
            (Some(column), Some(tenant)) => (format!(" WHERE {column} = ?"), vec![tenant.into()]),
            _ => (String::new(), Vec::new()),
        };
        let query = format!("SELECT 1 FROM {}{filter} LIMIT 1", t.grant);
        (self.sql(&query), args)
    }

    /// Grants the user the role in `q`, a transaction, by their database
    /// keys, in `tenant` when role grants are a tenant's rows. A role
    /// already held stays granted.
    async fn insert_grant_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        user: &str,
        role: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let mut columns = format!("{}, {}", t.grant_user, t.grant_role);
        let mut args: Vec<SqlValue> = vec![user.into(), role.into()];
        if let (Some(column), Some(tenant)) = (&t.grant_tenant, tenant) {
            columns = format!("{column}, {columns}");
            args.insert(0, tenant.into());
        }
        args.push(self.time_arg(at));
        let query = format!(
            "INSERT INTO {} ({columns}, {}) VALUES ({}) ON CONFLICT ({columns}) DO NOTHING",
            t.grant,
            t.granted_at,
            vec!["?"; args.len()].join(", ")
        );
        q.run(&self.sql(&query), &args).await.map(drop)
    }

    /// Makes the first administrator with the database key `user` a member
    /// of `tenant`, no guest, where the schema has a `@tenantMembers` table:
    /// every request of someone who is no member is refused. A membership
    /// they have already stays as it is.
    async fn join_as_administrator_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        user: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let (Some(tenant), Some(table), Some(tenant_column), Some(user_column), Some(created_at)) = (
            tenant,
            &t.members_table,
            &t.members_tenant,
            &t.members_user,
            &t.members_created_at,
        ) else {
            return Ok(());
        };
        let query = format!(
            "INSERT INTO {table} ({tenant_column}, {user_column}, {created_at}) VALUES (?, ?, ?) ON CONFLICT DO NOTHING"
        );
        q.run(
            &self.sql(&query),
            &[tenant.into(), user.into(), self.time_arg(at)],
        )
        .await
        .map(drop)
    }

    /// Creates the user with `grants` in `q`, a transaction, and returns
    /// their database key, whether they are pending, and the roles they
    /// hold, by name.
    async fn create_user_with_in(
        &self,
        q: &mut dyn Run,
        user: (&str, &str, &NewUser),
        grants: &NewUserGrants,
        grant_tenant: Option<&str>,
        first: bool,
    ) -> Result<(String, bool, Vec<Role>), StoreError> {
        let (login, name, new) = user;
        let t = &self.t;
        self.set_tenant_local(q, grant_tenant).await?;
        // Two first users at once make one administrator, as two
        // bootstraps do (D81). On Postgres the lock conflicts with itself
        // and with every write to the grants, so a second waits for the
        // first to commit and then finds its grant. On SQLite the
        // transaction holds the database's one write lock from its BEGIN
        // IMMEDIATE.
        if first && self.dialect == Dialect::Postgres {
            let lock = format!("LOCK TABLE {} IN SHARE ROW EXCLUSIVE MODE", t.grant);
            q.run(&lock, &[]).await?;
        }
        let key = self
            .create_user_in(q, login, name, &new.password_hash, new.at, grants.pending)
            .await?;
        if let Some(guest) = t.user_guest.as_ref().filter(|_| grants.guest) {
            let query = format!(
                "UPDATE {} SET {guest} = {} WHERE {} = ?",
                t.user,
                self.bool_true(),
                t.user_key
            );
            q.run(&self.sql(&query), &[key.as_str().into()]).await?;
        }
        self.write_login_identity_in(q, &key, login, grants.identity_trust, new.at)
            .await?;
        // The subject's row goes in with the user's: when another first
        // sign-in of the same person wrote it first, the transaction rolls
        // back and leaves the one user that one created.
        if let Some(external) = &grants.external {
            self.insert_external_identity_in(q, &key, external, new.at)
                .await?;
        }
        let mut pending = grants.pending;
        let mut roles: Vec<(&str, &[String])> = grants
            .roles
            .iter()
            .map(|role| (role.as_str(), &[] as &[String]))
            .collect();
        if let Some(admin) = grants.first.as_ref().filter(|_| first) {
            let (query, args) = self.any_grant_query(grant_tenant);
            if q.rows(&query, &args).await?.is_empty() {
                if pending {
                    let query = format!(
                        "UPDATE {} SET {} = NULL WHERE {} = ?",
                        t.credential, t.pending, t.credential_user
                    );
                    q.run(&self.sql(&query), &[key.as_str().into()]).await?;
                    pending = false;
                }
                roles.push((admin.role.as_str(), admin.permissions.as_slice()));
                self.join_as_administrator_in(q, grant_tenant, &key, new.at)
                    .await?;
            }
        }
        let mut held: Vec<Role> = Vec::new();
        for (role, permissions) in roles {
            let create = format!(
                "INSERT INTO {} ({}, {}) VALUES (?, ?) ON CONFLICT ({}) DO NOTHING",
                t.role, t.role_name, t.role_permissions, t.role_name
            );
            q.run(
                &self.sql(&create),
                &[role.into(), self.permissions_arg(permissions)],
            )
            .await?;
            let find = format!("{} WHERE r.{} = ?", self.role_select(), t.role_name);
            let rows = q.rows(&self.sql(&find), &[role.into()]).await?;
            let stored = self
                .scan_roles(&rows, false)?
                .into_iter()
                .next()
                .map(|(_, role)| role)
                .ok_or_else(|| {
                    StoreError::database(format!("role {role} is missing once created"))
                })?;
            let role_key = self.role_key(&stored.id)?;
            self.insert_grant_in(q, grant_tenant, &key, &role_key, new.at)
                .await?;
            if !held.iter().any(|r| r.name == stored.name) {
                held.push(stored);
            }
        }
        sort_roles(&mut held);
        Ok((key, pending, held))
    }

    async fn set_password_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        password_hash: &str,
        at: SystemTime,
        keep: Option<&str>,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        self.require(q, &t.user, &t.user_key, key).await?;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}) VALUES (?, ?, ?) ON CONFLICT ({}) DO UPDATE SET {} = excluded.{}, {} = excluded.{}",
            t.credential,
            t.credential_user,
            t.password_hash,
            t.password_changed_at,
            t.credential_user,
            t.password_hash,
            t.password_hash,
            t.password_changed_at,
            t.password_changed_at
        );
        q.run(
            &self.sql(&query),
            &[key.into(), password_hash.into(), self.time_arg(at)],
        )
        .await?;
        self.revoke_user_sessions_in(q, key, keep, at).await
    }

    async fn set_disabled_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        disabled: bool,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        self.require(q, &t.user, &t.user_key, key).await?;
        if !disabled {
            let query = format!(
                "UPDATE {} SET {} = NULL WHERE {} = ?",
                t.credential, t.disabled, t.credential_user
            );
            return q.run(&self.sql(&query), &[key.into()]).await.map(drop);
        }
        // A user without a credential gets one with no password, which
        // matches none, so the user still reads as disabled.
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}) VALUES (?, '', ?, ?) ON CONFLICT ({}) DO UPDATE SET {} = excluded.{}",
            t.credential,
            t.credential_user,
            t.password_hash,
            t.password_changed_at,
            t.disabled,
            t.credential_user,
            t.disabled,
            t.disabled
        );
        q.run(
            &self.sql(&query),
            &[key.into(), self.time_arg(at), self.time_arg(at)],
        )
        .await?;
        self.revoke_user_sessions_in(q, key, None, at).await?;
        self.revoke_user_api_keys_in(q, key, at).await?;
        self.revoke_user_oauth_grants_in(q, key, at).await
    }

    async fn update_role_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        name: &str,
        permissions: &[String],
    ) -> Result<Role, StoreError> {
        let t = &self.t;
        self.require(q, &t.role, &t.role_key, key).await?;
        let taken = format!(
            "SELECT 1 FROM {} WHERE {} = ? AND {} <> ?",
            t.role, t.role_name, t.role_key
        );
        if !q
            .rows(&self.sql(&taken), &[name.into(), key.into()])
            .await?
            .is_empty()
        {
            return Err(StoreError::RoleNameTaken);
        }
        let query = format!(
            "UPDATE {} SET {} = ?, {} = ? WHERE {} = ?",
            t.role, t.role_name, t.role_permissions, t.role_key
        );
        match q
            .run(
                &self.sql(&query),
                &[name.into(), self.permissions_arg(permissions), key.into()],
            )
            .await
        {
            Err(StoreError::Database(err)) if is_unique_violation(err.as_ref()) => {
                return Err(StoreError::RoleNameTaken);
            }
            other => other?,
        };
        self.get_role_in(q, key).await
    }

    async fn delete_role_in(&self, q: &mut dyn Run, key: &str) -> Result<(), StoreError> {
        self.set_tenant_bypass(q).await?;
        let t = &self.t;
        let grants = format!("DELETE FROM {} WHERE {} = ?", t.grant, t.grant_role);
        q.run(&self.sql(&grants), &[key.into()]).await?;
        let role = format!("DELETE FROM {} WHERE {} = ?", t.role, t.role_key);
        if q.run(&self.sql(&role), &[key.into()]).await? == 0 {
            return Err(StoreError::NotFound);
        }
        Ok(())
    }

    /// Finds the user and the role, then grants or revokes in `tenant`, when
    /// role grants are a tenant's rows, in one transaction.
    async fn change_grant(
        &self,
        tenant: Option<&str>,
        user_id: &str,
        role_id: &str,
        grant: Option<SystemTime>,
    ) -> Result<(), StoreError> {
        let user = self.user_key(user_id)?;
        let role = self.role_key(role_id)?;
        let mut tx = self.begin().await?;
        let result = async {
            self.set_tenant_local(&mut tx, tenant).await?;
            self.change_grant_in(&mut tx, tenant, &user, &role, grant)
                .await
        }
        .await;
        finish(tx, result).await
    }

    async fn change_grant_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        user: &str,
        role: &str,
        grant: Option<SystemTime>,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        self.require(q, &t.user, &t.user_key, user).await?;
        self.require(q, &t.role, &t.role_key, role).await?;
        if let Some(at) = grant {
            return self.insert_grant_in(q, tenant, user, role, at).await;
        }
        let query = format!(
            "DELETE FROM {} WHERE {} = ? AND {} = ?{}",
            t.grant,
            t.grant_user,
            t.grant_role,
            and_tenant(t.grant_tenant.as_deref(), "")
        );
        let mut args = vec![user.into(), role.into()];
        args.extend(tenant.map(SqlValue::from));
        q.run(&self.sql(&query), &args).await.map(drop)
    }

    fn proposal_columns(&self) -> String {
        let t = &self.t;
        format!(
            "p.{}, p.{}, p.{}, p.{}, p.{}, p.{}, p.{}, p.{}, p.{}, p.{}, p.{}",
            t.proposal_id,
            t.proposal_kind,
            t.proposal_status,
            t.proposal_role,
            t.proposal_user,
            t.proposal_role_name,
            t.proposal_permissions,
            t.proposal_proposed_by,
            t.proposal_proposed_at,
            t.proposal_decided_by,
            t.proposal_decided_at
        )
    }

    fn scan_role_proposal(&self, row: &[SqlValue]) -> Result<RoleProposal, StoreError> {
        let role_codec = self.role_codec()?;
        let id = self.proposal_key.to_wire(&text(row, 0)?);
        let permissions = permission_list(row.get(6)).map_err(|err| {
            StoreError::database(format!("read role proposal {id}'s permissions: {err}"))
        })?;
        Ok(RoleProposal {
            kind: text(row, 1)?,
            status: text(row, 2)?,
            role_id: role_codec.to_wire(&text(row, 3)?),
            user_id: optional_text(row, 4)?.map(|u| self.user_key.to_wire(&u)),
            role_name: optional_text(row, 5)?,
            permissions,
            proposed_by: self.user_key.to_wire(&text(row, 7)?),
            proposed_at: time(row, 8)?,
            decided_by: optional_text(row, 9)?.map(|u| self.user_key.to_wire(&u)),
            decided_at: optional_time(row, 10)?,
            id,
        })
    }

    async fn create_role_proposal_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        new: &NewRoleProposal,
        role_db: &str,
        proposer_db: &str,
        user_db: Option<&str>,
    ) -> Result<String, StoreError> {
        let t = &self.t;
        self.set_tenant_local(q, tenant).await?;
        self.require(q, &t.role, &t.role_key, role_db).await?;
        self.require(q, &t.user, &t.user_key, proposer_db).await?;
        let mut args: Vec<SqlValue> = vec![
            new.kind.as_str().into(),
            ROLE_PROPOSAL_STATUS_PENDING.into(),
            role_db.into(),
        ];
        let (user_expr, role_name_expr, perms_expr) = match new.kind.as_str() {
            ROLE_PROPOSAL_KIND_GRANT_ROLE => {
                let target_user = user_db.ok_or(StoreError::NotFound)?;
                self.require(q, &t.user, &t.user_key, target_user).await?;
                args.push(target_user.into());
                ("?", "NULL", "NULL")
            }
            ROLE_PROPOSAL_KIND_UPDATE_ROLE => {
                let role_name = new.role_name.as_deref().ok_or(StoreError::NotFound)?;
                let taken = format!(
                    "SELECT 1 FROM {} WHERE {} = ? AND {} <> ?",
                    t.role, t.role_name, t.role_key
                );
                if !q
                    .rows(&self.sql(&taken), &[role_name.into(), role_db.into()])
                    .await?
                    .is_empty()
                {
                    return Err(StoreError::RoleNameTaken);
                }
                args.push(role_name.into());
                let perms = new.permissions.as_deref().unwrap_or(&[]);
                args.push(self.permissions_arg(perms));
                ("NULL", "?", "?")
            }
            other => {
                return Err(StoreError::database(format!(
                    "unknown role proposal kind {other:?}"
                )));
            }
        };
        args.push(proposer_db.into());
        args.push(self.time_arg(new.proposed_at));
        let (tenant_column, tenant_expr) = match (&t.proposal_tenant, tenant) {
            (Some(column), Some(tenant)) => {
                args.push(tenant.into());
                (format!(", {column}"), ", ?")
            }
            _ => (String::new(), ""),
        };
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}, {}, {}, {}{tenant_column}) VALUES (?, ?, ?, {user_expr}, {role_name_expr}, {perms_expr}, ?, ?{tenant_expr}) RETURNING {}",
            t.proposal,
            t.proposal_kind,
            t.proposal_status,
            t.proposal_role,
            t.proposal_user,
            t.proposal_role_name,
            t.proposal_permissions,
            t.proposal_proposed_by,
            t.proposal_proposed_at,
            t.proposal_id
        );
        let rows = q.rows(&self.sql(&query), &args).await?;
        rows.first()
            .map(|row| text(row, 0))
            .transpose()?
            .ok_or_else(|| StoreError::database("creating a role proposal returned no key"))
    }

    async fn select_role_proposal_for_update(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        proposal_db: &str,
    ) -> Result<Vec<SqlValue>, StoreError> {
        let t = &self.t;
        let mut query = format!(
            "SELECT {} FROM {} p WHERE p.{} = ?{}",
            self.proposal_columns(),
            t.proposal,
            t.proposal_id,
            and_tenant(t.proposal_tenant.as_deref(), "p.")
        );
        if self.dialect == Dialect::Postgres {
            query.push_str(" FOR UPDATE");
        }
        let mut args = vec![proposal_db.into()];
        args.extend(tenant.map(SqlValue::from));
        let rows = q.rows(&self.sql(&query), &args).await?;
        rows.into_iter().next().ok_or(StoreError::NotFound)
    }

    /// Writes the reviewer's decision on a proposal still pending; one
    /// already decided is [`StoreError::NotPending`].
    async fn decide_role_proposal_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        proposal_db: &str,
        status: &str,
        reviewer_db: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ?, {} = ?, {} = ? WHERE {} = ? AND {} = ?{}",
            t.proposal,
            t.proposal_status,
            t.proposal_decided_by,
            t.proposal_decided_at,
            t.proposal_id,
            t.proposal_status,
            and_tenant(t.proposal_tenant.as_deref(), "")
        );
        let mut args = vec![
            status.into(),
            reviewer_db.into(),
            self.time_arg(at),
            proposal_db.into(),
            ROLE_PROPOSAL_STATUS_PENDING.into(),
        ];
        args.extend(tenant.map(SqlValue::from));
        if q.run(&self.sql(&query), &args).await? == 0 {
            return Err(StoreError::NotPending);
        }
        Ok(())
    }

    async fn approve_role_proposal_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        grant_tenant: Option<&str>,
        proposal_db: &str,
        reviewer_db: &str,
        at: SystemTime,
    ) -> Result<RoleProposal, StoreError> {
        self.set_tenant_local(q, tenant).await?;
        let row = self
            .select_role_proposal_for_update(q, tenant, proposal_db)
            .await?;
        let status = text(&row, 2)?;
        if status != ROLE_PROPOSAL_STATUS_PENDING {
            return Err(StoreError::NotPending);
        }
        let proposed_by_db = text(&row, 7)?;
        if proposed_by_db == reviewer_db {
            return Err(StoreError::SelfApproval);
        }
        let role_db = text(&row, 3)?;
        let user_db = optional_text(&row, 4)?;
        let mut proposal = self.scan_role_proposal(&row)?;
        match proposal.kind.as_str() {
            ROLE_PROPOSAL_KIND_UPDATE_ROLE => {
                let role_name = proposal.role_name.as_deref().ok_or(StoreError::NotFound)?;
                let perms = proposal.permissions.as_deref().unwrap_or(&[]);
                self.update_role_in(q, &role_db, role_name, perms).await?;
            }
            ROLE_PROPOSAL_KIND_GRANT_ROLE => {
                let target_user = user_db.as_deref().ok_or(StoreError::NotFound)?;
                self.set_tenant_local(q, grant_tenant).await?;
                self.change_grant_in(q, grant_tenant, target_user, &role_db, Some(at))
                    .await?;
            }
            other => {
                return Err(StoreError::database(format!(
                    "unknown role proposal kind {other:?}"
                )));
            }
        }
        self.decide_role_proposal_in(
            q,
            tenant,
            proposal_db,
            ROLE_PROPOSAL_STATUS_APPROVED,
            reviewer_db,
            at,
        )
        .await?;
        proposal.status = ROLE_PROPOSAL_STATUS_APPROVED.to_owned();
        proposal.decided_by = Some(self.user_key.to_wire(reviewer_db));
        proposal.decided_at = Some(at);
        Ok(proposal)
    }

    async fn deny_role_proposal_in(
        &self,
        q: &mut dyn Run,
        tenant: Option<&str>,
        proposal_db: &str,
        reviewer_db: &str,
        at: SystemTime,
    ) -> Result<RoleProposal, StoreError> {
        self.set_tenant_local(q, tenant).await?;
        let row = self
            .select_role_proposal_for_update(q, tenant, proposal_db)
            .await?;
        let status = text(&row, 2)?;
        if status != ROLE_PROPOSAL_STATUS_PENDING {
            return Err(StoreError::NotPending);
        }
        let mut proposal = self.scan_role_proposal(&row)?;
        self.decide_role_proposal_in(
            q,
            tenant,
            proposal_db,
            ROLE_PROPOSAL_STATUS_DENIED,
            reviewer_db,
            at,
        )
        .await?;
        proposal.status = ROLE_PROPOSAL_STATUS_DENIED.to_owned();
        proposal.decided_by = Some(self.user_key.to_wire(reviewer_db));
        proposal.decided_at = Some(at);
        Ok(proposal)
    }
}

/// The tenant of the task, for a table whose tenant column is `column`:
/// `None` when it has none, and [`StoreError::NoTenant`] for a tenant's
/// table in a task that runs in no tenant.
fn task_tenant(column: Option<&str>) -> Result<Option<String>, StoreError> {
    if column.is_none() {
        return Ok(None);
    }
    let tenant = crate::tenancy::current_tenant().ok_or(StoreError::NoTenant)?;
    Ok(Some(tenant.tenant_id().to_owned()))
}

/// The end of a `WHERE` that keeps a statement to one tenant's rows, whose
/// argument comes last: empty for a table with no tenant `column`. `alias`
/// is the table's in the statement, with its dot.
fn and_tenant(column: Option<&str>, alias: &str) -> String {
    column.map_or_else(String::new, |column| format!(" AND {alias}{column} = ?"))
}

fn is_unique_violation(err: &(dyn std::error::Error + Send + Sync + 'static)) -> bool {
    err.downcast_ref::<ClientError>()
        .is_some_and(ClientError::is_unique_violation)
}

#[async_trait]
impl Store for SqlStore {
    async fn find_login(&self, login: &str) -> Result<LoginRecord, StoreError> {
        let parsed = self.parse_login(login)?;
        self.find_user(&self.t.user_login, parsed).await
    }

    async fn find_credential(&self, user_id: &str) -> Result<LoginRecord, StoreError> {
        let key = self.user_key(user_id)?;
        self.find_user(&self.t.user_key, key).await
    }

    async fn get_user(&self, id: &str) -> Result<User, StoreError> {
        let key = self.user_key(id)?;
        let mut user = self.find_user(&self.t.user_key, key).await?.user;
        user.roles = self.user_roles(&user.id).await?;
        Ok(user)
    }

    async fn list_users(&self) -> Result<Vec<User>, StoreError> {
        let rows = self.direct().rows(&self.user_select(), &[]).await?;
        let mut users = rows
            .iter()
            .map(|row| self.scan_user(row).map(|rec| rec.user))
            .collect::<Result<Vec<_>, _>>()?;
        if self.has_roles() {
            let t = &self.t;
            let tenant = self.grant_tenant()?;
            let mut query = format!(
                "SELECT g.{}, r.{}, r.{}, r.{} FROM {} g JOIN {} r ON r.{} = g.{}",
                t.grant_user,
                t.role_key,
                t.role_name,
                t.role_permissions,
                t.grant,
                t.role,
                t.role_key,
                t.grant_role
            );
            if let Some(column) = &t.grant_tenant {
                query.push_str(&format!(" WHERE g.{column} = ?"));
            }
            let args: Vec<SqlValue> = tenant.as_deref().map(SqlValue::from).into_iter().collect();
            let rows = self
                .rows_in_tenant(tenant.as_deref(), &self.sql(&query), &args)
                .await?;
            let grants = self.scan_roles(&rows, true)?;
            for user in &mut users {
                user.roles = grants
                    .iter()
                    .filter(|(holder, _)| *holder == user.id)
                    .map(|(_, role)| role.clone())
                    .collect();
                sort_roles(&mut user.roles);
            }
        }
        users.sort_by(|a, b| a.login.as_bytes().cmp(b.login.as_bytes()));
        Ok(users)
    }

    async fn create_user(&self, new: NewUser) -> Result<User, StoreError> {
        self.create_user_with(new, NewUserGrants::default()).await
    }

    async fn create_user_with(
        &self,
        new: NewUser,
        grants: NewUserGrants,
    ) -> Result<User, StoreError> {
        let login = self.parse_new_login(&new.login)?;
        let name = if new.name.is_empty() || self.name_is_login {
            login.clone()
        } else {
            self.parse_name(&new.name)?
        };
        if grants.external.is_some() && !self.has_external_identities() {
            return Err(StoreError::NoExternalIdentities);
        }
        if (!grants.roles.is_empty() || grants.first.is_some()) && !self.has_roles() {
            return Err(StoreError::NoRoles);
        }
        // A user created with no role is no tenant's, so it needs none.
        let grant_tenant = if grants.roles.is_empty() && grants.first.is_none() {
            None
        } else {
            self.grant_tenant()?
        };
        let grant_tenant = grant_tenant.as_deref();
        // A grant seen now rules out the first administrator without the
        // lock, so only the registrations of an empty database take it.
        let mut first = grants.first.is_some();
        if first {
            let (query, args) = self.any_grant_query(grant_tenant);
            let found = self.rows_in_tenant(grant_tenant, &query, &args).await?;
            first = found.is_empty();
        }
        let mut tx = self.begin().await?;
        let result = self
            .create_user_with_in(&mut tx, (&login, &name, &new), &grants, grant_tenant, first)
            .await;
        let (key, pending, roles) = finish(tx, result).await?;
        Ok(User {
            id: self.user_key.to_wire(&key),
            login,
            name,
            disabled: false,
            pending,
            roles,
        })
    }

    async fn approve_user(&self, user_id: &str) -> Result<(), StoreError> {
        let key = self.user_key(user_id)?;
        let t = &self.t;
        let mut tx = self.begin().await?;
        let result = async {
            self.require(&mut tx, &t.user, &t.user_key, &key).await?;
            let query = format!(
                "UPDATE {} SET {} = NULL WHERE {} = ? AND {} IS NOT NULL",
                t.credential, t.pending, t.credential_user, t.pending
            );
            if tx.run(&self.sql(&query), &[key.as_str().into()]).await? == 0 {
                return Err(StoreError::NotPending);
            }
            Ok(())
        }
        .await;
        finish(tx, result).await
    }

    async fn set_password(
        &self,
        user_id: &str,
        password_hash: &str,
        at: SystemTime,
        keep_session: Option<&str>,
    ) -> Result<(), StoreError> {
        let key = self.user_key(user_id)?;
        let keep = keep_session.map(|id| self.session_key(id)).transpose()?;
        let mut tx = self.begin().await?;
        let result = self
            .set_password_in(&mut tx, &key, password_hash, at, keep.as_deref())
            .await;
        finish(tx, result).await
    }

    async fn rehash_password(
        &self,
        user_id: &str,
        old_hash: &str,
        new_hash: &str,
    ) -> Result<(), StoreError> {
        let key = self.user_key(user_id)?;
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ?",
            t.credential, t.password_hash, t.credential_user, t.password_hash
        );
        self.direct()
            .run(
                &self.sql(&query),
                &[new_hash.into(), key.into(), old_hash.into()],
            )
            .await
            .map(drop)
    }

    async fn set_disabled(
        &self,
        user_id: &str,
        disabled: bool,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let key = self.user_key(user_id)?;
        let mut tx = self.begin().await?;
        let result = self.set_disabled_in(&mut tx, &key, disabled, at).await;
        finish(tx, result).await
    }

    async fn create_session(&self, new: NewSession) -> Result<Session, StoreError> {
        let key = self.user_key(&new.user_id)?;
        let t = &self.t;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}) VALUES (?, ?, ?, ?) RETURNING {}",
            t.session, t.session_user, t.token_hash, t.created_at, t.expires_at, t.session_id
        );
        let rows = self
            .direct()
            .rows(
                &self.sql(&query),
                &[
                    key.into(),
                    new.token_hash.as_str().into(),
                    self.time_arg(new.created_at),
                    self.time_arg(new.expires_at),
                ],
            )
            .await?;
        let id = rows
            .first()
            .map(|row| text(row, 0))
            .transpose()?
            .ok_or_else(|| StoreError::database("creating a session returned no key"))?;
        Ok(Session {
            id: self.session_key.to_wire(&id),
            user_id: new.user_id,
            created_at: new.created_at,
            expires_at: new.expires_at,
            last_seen_at: None,
            revoked_at: None,
        })
    }

    async fn find_session(&self, token_hash: &str) -> Result<SessionRecord, StoreError> {
        let t = &self.t;
        let query = format!(
            "SELECT s.{}, s.{}, s.{}, s.{}, s.{}, s.{}, u.{}, u.{}, c.{}, c.{} FROM {} s JOIN {} u ON u.{} = s.{} LEFT JOIN {} c ON c.{} = s.{} WHERE s.{} = ?",
            t.session_id,
            t.session_user,
            t.created_at,
            t.expires_at,
            t.last_seen_at,
            t.revoked_at,
            t.user_login,
            t.user_name,
            t.disabled,
            t.pending,
            t.session,
            t.user,
            t.user_key,
            t.session_user,
            t.credential,
            t.credential_user,
            t.session_user,
            t.token_hash
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[token_hash.into()])
            .await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        let user_id = self.user_key.to_wire(&text(row, 1)?);
        Ok(SessionRecord {
            session: Session {
                id: self.session_key.to_wire(&text(row, 0)?),
                user_id: user_id.clone(),
                created_at: time(row, 2)?,
                expires_at: time(row, 3)?,
                last_seen_at: optional_time(row, 4)?,
                revoked_at: optional_time(row, 5)?,
            },
            user: User {
                id: user_id,
                login: text(row, 6)?,
                name: text(row, 7)?,
                disabled: optional_time(row, 8)?.is_some(),
                pending: optional_time(row, 9)?.is_some(),
                roles: Vec::new(),
            },
        })
    }

    async fn touch_session(
        &self,
        session_id: &str,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError> {
        let id = self.session_key(session_id)?;
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND ({} IS NULL OR {} < ?)",
            t.session, t.last_seen_at, t.session_id, t.last_seen_at, t.last_seen_at
        );
        self.direct()
            .run(
                &self.sql(&query),
                &[self.time_arg(at), id.into(), self.time_arg(stale_before)],
            )
            .await
            .map(drop)
    }

    async fn revoke_session(&self, session_id: &str, at: SystemTime) -> Result<(), StoreError> {
        let id = self.session_key(session_id)?;
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            t.session, t.revoked_at, t.session_id, t.revoked_at
        );
        self.direct()
            .run(&self.sql(&query), &[self.time_arg(at), id.into()])
            .await
            .map(drop)
    }

    async fn list_sessions(&self, user_id: &str) -> Result<Vec<Session>, StoreError> {
        let user = self.user_key(user_id)?;
        let t = &self.t;
        let query = format!(
            "SELECT s.{}, s.{}, s.{}, s.{}, s.{}, s.{} FROM {} s WHERE s.{} = ? AND s.{} IS NULL ORDER BY s.{} DESC, s.{} DESC",
            t.session_id,
            t.session_user,
            t.created_at,
            t.expires_at,
            t.last_seen_at,
            t.revoked_at,
            t.session,
            t.session_user,
            t.revoked_at,
            t.created_at,
            t.session_id
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[user.into()])
            .await?;
        rows.iter()
            .map(|row| {
                Ok(Session {
                    id: self.session_key.to_wire(&text(row, 0)?),
                    user_id: self.user_key.to_wire(&text(row, 1)?),
                    created_at: time(row, 2)?,
                    expires_at: time(row, 3)?,
                    last_seen_at: optional_time(row, 4)?,
                    revoked_at: optional_time(row, 5)?,
                })
            })
            .collect()
    }

    async fn revoke_user_session(
        &self,
        user_id: &str,
        session_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let user = self.user_key(user_id)?;
        let id = self.session_key(session_id)?;
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ? AND {} IS NULL",
            t.session, t.revoked_at, t.session_id, t.session_user, t.revoked_at
        );
        let revoked = self
            .direct()
            .run(
                &self.sql(&query),
                &[self.time_arg(at), id.into(), user.into()],
            )
            .await?;
        if revoked == 0 {
            return Err(StoreError::NotFound);
        }
        Ok(())
    }

    async fn revoke_user_sessions(
        &self,
        user_id: &str,
        except_session: Option<&str>,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let key = self.user_key(user_id)?;
        let keep = except_session.map(|id| self.session_key(id)).transpose()?;
        self.revoke_user_sessions_in(&mut self.direct(), &key, keep.as_deref(), at)
            .await
    }

    fn has_api_keys(&self) -> bool {
        self.descriptor.api_key.is_some()
    }

    fn has_login_identities(&self) -> bool {
        self.descriptor.channel_identity.is_some()
    }

    async fn login_identity(
        &self,
        user_id: &str,
        trust: LoginIdentityTrust,
        at: SystemTime,
    ) -> Result<Option<LoginIdentity>, StoreError> {
        if !self.has_login_identities() {
            return Ok(None);
        }
        let key = self.user_key(user_id)?;
        let mut tx = self.begin().await?;
        let result = self.login_identity_in(&mut tx, &key, trust, at).await;
        finish(tx, result).await
    }

    async fn change_login(
        &self,
        user_id: &str,
        new_login: &str,
        trust: LoginIdentityTrust,
        at: SystemTime,
    ) -> Result<User, StoreError> {
        let parsed = self.parse_new_login(new_login)?;
        let key = self.user_key(user_id)?;
        let mut tx = self.begin().await?;
        let result = self
            .change_login_in(&mut tx, &key, &parsed, trust, at)
            .await;
        finish(tx, result).await
    }

    async fn create_api_key(&self, new: NewApiKey) -> Result<ApiKey, StoreError> {
        if !self.has_api_keys() {
            return Err(StoreError::NoApiKeys);
        }
        let t = &self.t;
        if (new.allowed_origins.as_ref().is_some_and(|v| !v.is_empty())
            && t.api_key_allowed_origins.is_none())
            || (new
                .allowed_addresses
                .as_ref()
                .is_some_and(|v| !v.is_empty())
                && t.api_key_allowed_addresses.is_none())
        {
            return Err(StoreError::NoApiKeyBindings);
        }
        let user = self.user_key(&new.user_id)?;
        let mut cols: Vec<&str> = vec![&t.api_key_user, &t.api_key_name, &t.api_key_token_hash];
        let mut vals: Vec<&str> = vec!["?", "?", "?"];
        let mut args: Vec<SqlValue> = vec![
            user.as_str().into(),
            new.name.as_str().into(),
            new.token_hash.as_str().into(),
        ];
        let mut stored_hint = None;
        if let Some(hint_col) = &t.api_key_token_hint {
            cols.push(hint_col);
            match new.token_hint.as_deref().filter(|s| !s.is_empty()) {
                Some(hint) => {
                    vals.push("?");
                    args.push(hint.into());
                    stored_hint = Some(hint.to_owned());
                }
                None => vals.push("NULL"),
            }
        }
        cols.push(&t.api_key_permissions);
        match &new.permissions {
            Some(permissions) => {
                vals.push("?");
                args.push(self.permissions_arg(permissions));
            }
            None => vals.push("NULL"),
        }
        if let Some(origins_col) = &t.api_key_allowed_origins {
            cols.push(origins_col);
            match &new.allowed_origins {
                Some(origins) => {
                    vals.push("?");
                    args.push(self.permissions_arg(origins));
                }
                None => vals.push("NULL"),
            }
        }
        if let Some(addrs_col) = &t.api_key_allowed_addresses {
            cols.push(addrs_col);
            match &new.allowed_addresses {
                Some(addrs) => {
                    vals.push("?");
                    args.push(self.permissions_arg(addrs));
                }
                None => vals.push("NULL"),
            }
        }
        cols.push(&t.api_key_created_at);
        cols.push(&t.api_key_expires_at);
        vals.push("?");
        vals.push("?");
        args.extend([self.time_arg(new.created_at), self.time_arg(new.expires_at)]);
        let query = format!(
            "INSERT INTO {} ({}) VALUES ({}) RETURNING {}",
            t.api_key,
            cols.join(", "),
            vals.join(", "),
            t.api_key_id
        );
        let rows = self.direct().rows(&self.sql(&query), &args).await?;
        let id = rows
            .first()
            .map(|row| text(row, 0))
            .transpose()?
            .ok_or_else(|| StoreError::database("creating an API key returned no key"))?;
        Ok(ApiKey {
            id: self.api_key_key.to_wire(&id),
            user_id: self.user_key.to_wire(&user),
            name: new.name,
            token_hint: stored_hint,
            permissions: new.permissions,
            allowed_origins: new.allowed_origins,
            allowed_addresses: new.allowed_addresses,
            created_at: new.created_at,
            expires_at: new.expires_at,
            last_used_at: None,
            revoked_at: None,
        })
    }

    async fn find_api_key(&self, token_hash: &str) -> Result<ApiKeyRecord, StoreError> {
        if !self.has_api_keys() {
            return Err(StoreError::NotFound);
        }
        let t = &self.t;
        let query = format!(
            "SELECT {}, u.{}, u.{}, c.{}, c.{} FROM {} k JOIN {} u ON u.{} = k.{} LEFT JOIN {} c ON c.{} = k.{} WHERE k.{} = ?",
            self.api_key_columns(),
            t.user_login,
            t.user_name,
            t.disabled,
            t.pending,
            t.api_key,
            t.user,
            t.user_key,
            t.api_key_user,
            t.credential,
            t.credential_user,
            t.api_key_user,
            t.api_key_token_hash
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[token_hash.into()])
            .await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        let api_key = self.scan_api_key(row)?;
        Ok(ApiKeyRecord {
            user: User {
                id: api_key.user_id.clone(),
                login: text(row, 11)?,
                name: text(row, 12)?,
                disabled: optional_time(row, 13)?.is_some(),
                pending: optional_time(row, 14)?.is_some(),
                roles: Vec::new(),
            },
            api_key,
        })
    }

    async fn touch_api_key(
        &self,
        key_id: &str,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError> {
        if !self.has_api_keys() {
            return Err(StoreError::NoApiKeys);
        }
        let id = self.api_key_key(key_id)?;
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND ({} IS NULL OR {} < ?)",
            t.api_key,
            t.api_key_last_used_at,
            t.api_key_id,
            t.api_key_last_used_at,
            t.api_key_last_used_at
        );
        self.direct()
            .run(
                &self.sql(&query),
                &[self.time_arg(at), id.into(), self.time_arg(stale_before)],
            )
            .await
            .map(drop)
    }

    async fn list_api_keys(&self, user_id: &str) -> Result<Vec<ApiKey>, StoreError> {
        if !self.has_api_keys() {
            return Err(StoreError::NoApiKeys);
        }
        let user = self.user_key(user_id)?;
        let t = &self.t;
        let query = format!(
            "SELECT {} FROM {} k WHERE k.{} = ? AND k.{} IS NULL ORDER BY k.{} DESC, k.{} DESC",
            self.api_key_columns(),
            t.api_key,
            t.api_key_user,
            t.api_key_revoked_at,
            t.api_key_created_at,
            t.api_key_id
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[user.into()])
            .await?;
        rows.iter().map(|row| self.scan_api_key(row)).collect()
    }

    async fn revoke_api_key(
        &self,
        user_id: &str,
        key_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        if !self.has_api_keys() {
            return Err(StoreError::NoApiKeys);
        }
        let user = self.user_key(user_id)?;
        let id = self.api_key_key(key_id)?;
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ? AND {} IS NULL",
            t.api_key, t.api_key_revoked_at, t.api_key_id, t.api_key_user, t.api_key_revoked_at
        );
        let revoked = self
            .direct()
            .run(
                &self.sql(&query),
                &[self.time_arg(at), id.into(), user.into()],
            )
            .await?;
        if revoked == 0 {
            return Err(StoreError::NotFound);
        }
        Ok(())
    }

    async fn rotate_api_key(
        &self,
        user_id: &str,
        key_id: &str,
        token_hash: &str,
        token_hint: Option<&str>,
        now: SystemTime,
    ) -> Result<ApiKey, StoreError> {
        if !self.has_api_keys() {
            return Err(StoreError::NoApiKeys);
        }
        let user = self.user_key(user_id)?;
        let id = self.api_key_key(key_id)?;
        let t = &self.t;
        let mut sets = vec![format!("{} = ?", t.api_key_token_hash)];
        let mut args: Vec<SqlValue> = vec![token_hash.into()];
        if let Some(hint_col) = &t.api_key_token_hint {
            match token_hint.filter(|s| !s.is_empty()) {
                Some(hint) => {
                    sets.push(format!("{hint_col} = ?"));
                    args.push(hint.into());
                }
                None => sets.push(format!("{hint_col} = NULL")),
            }
        }
        args.extend([id.into(), user.into(), self.time_arg(now)]);
        let query = format!(
            "UPDATE {} SET {} WHERE {} = ? AND {} = ? AND {} IS NULL AND {} > ? RETURNING {}",
            t.api_key,
            sets.join(", "),
            t.api_key_id,
            t.api_key_user,
            t.api_key_revoked_at,
            t.api_key_expires_at,
            self.api_key_columns_for(None)
        );
        let rows = self.direct().rows(&self.sql(&query), &args).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        self.scan_api_key(row)
    }

    fn has_roles(&self) -> bool {
        self.descriptor.role.is_some()
    }

    async fn user_roles(&self, user_id: &str) -> Result<Vec<Role>, StoreError> {
        if !self.has_roles() {
            return Ok(Vec::new());
        }
        let key = self.user_key(user_id)?;
        self.read_user_roles(self.grant_tenant()?.as_deref(), &key)
            .await
    }

    async fn list_roles(&self) -> Result<Vec<Role>, StoreError> {
        self.role_codec()?;
        let rows = self.direct().rows(&self.role_select(), &[]).await?;
        let mut roles: Vec<Role> = self
            .scan_roles(&rows, false)?
            .into_iter()
            .map(|(_, role)| role)
            .collect();
        sort_roles(&mut roles);
        Ok(roles)
    }

    async fn get_role(&self, id: &str) -> Result<Role, StoreError> {
        let key = self.role_key(id)?;
        self.get_role_in(&mut self.direct(), &key).await
    }

    async fn create_role(&self, name: &str, permissions: &[String]) -> Result<Role, StoreError> {
        let codec = self.role_codec()?;
        let t = &self.t;
        let query = format!(
            "INSERT INTO {} ({}, {}) VALUES (?, ?) ON CONFLICT ({}) DO NOTHING RETURNING {}",
            t.role, t.role_name, t.role_permissions, t.role_name, t.role_key
        );
        let rows = self
            .direct()
            .rows(
                &self.sql(&query),
                &[name.into(), self.permissions_arg(permissions)],
            )
            .await?;
        let key = match rows.first() {
            Some(row) => text(row, 0)?,
            None => return Err(StoreError::RoleNameTaken),
        };
        Ok(Role {
            id: codec.to_wire(&key),
            name: name.to_owned(),
            permissions: permissions.to_vec(),
        })
    }

    async fn update_role(
        &self,
        id: &str,
        name: &str,
        permissions: &[String],
    ) -> Result<Role, StoreError> {
        let key = self.role_key(id)?;
        let mut tx = self.begin().await?;
        let result = self.update_role_in(&mut tx, &key, name, permissions).await;
        finish(tx, result).await
    }

    async fn delete_role(&self, id: &str) -> Result<(), StoreError> {
        let key = self.role_key(id)?;
        let mut tx = self.begin().await?;
        let result = self.delete_role_in(&mut tx, &key).await;
        finish(tx, result).await
    }

    async fn grant_role(
        &self,
        user_id: &str,
        role_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let tenant = self.grant_tenant()?;
        self.change_grant(tenant.as_deref(), user_id, role_id, Some(at))
            .await
    }

    async fn revoke_role(&self, user_id: &str, role_id: &str) -> Result<(), StoreError> {
        let tenant = self.grant_tenant()?;
        self.change_grant(tenant.as_deref(), user_id, role_id, None)
            .await
    }

    fn has_role_proposals(&self) -> bool {
        self.descriptor.role_proposal.is_some()
    }

    async fn create_role_proposal(&self, new: NewRoleProposal) -> Result<RoleProposal, StoreError> {
        if !self.has_role_proposals() {
            return Err(StoreError::NoRoleProposals);
        }
        let tenant = self.proposal_tenant()?;
        let role_codec = self.role_codec()?;
        let role_db = self.role_key(&new.role_id)?;
        let proposer_db = self.user_key(&new.proposed_by)?;
        let user_db = if new.kind == ROLE_PROPOSAL_KIND_GRANT_ROLE {
            let target = new.user_id.as_deref().ok_or(StoreError::NotFound)?;
            Some(self.user_key(target)?)
        } else {
            None
        };
        let mut tx = self.begin().await?;
        let result = self
            .create_role_proposal_in(
                &mut tx,
                tenant.as_deref(),
                &new,
                &role_db,
                &proposer_db,
                user_db.as_deref(),
            )
            .await;
        let id = finish(tx, result).await?;
        let is_update = new.kind == ROLE_PROPOSAL_KIND_UPDATE_ROLE;
        Ok(RoleProposal {
            id: self.proposal_key.to_wire(&id),
            kind: new.kind,
            status: ROLE_PROPOSAL_STATUS_PENDING.to_owned(),
            role_id: role_codec.to_wire(&role_db),
            user_id: user_db.as_deref().map(|u| self.user_key.to_wire(u)),
            role_name: if is_update { new.role_name } else { None },
            permissions: if is_update {
                Some(new.permissions.unwrap_or_default())
            } else {
                None
            },
            proposed_by: self.user_key.to_wire(&proposer_db),
            proposed_at: new.proposed_at,
            decided_by: None,
            decided_at: None,
        })
    }

    async fn list_role_proposals(
        &self,
        status: Option<&str>,
    ) -> Result<Vec<RoleProposal>, StoreError> {
        if !self.has_role_proposals() {
            return Err(StoreError::NoRoleProposals);
        }
        let tenant = self.proposal_tenant()?;
        let t = &self.t;
        let mut query = format!("SELECT {} FROM {} p", self.proposal_columns(), t.proposal);
        let mut args: Vec<SqlValue> = Vec::new();
        let mut clauses = Vec::new();
        if let (Some(column), Some(tenant)) = (&t.proposal_tenant, &tenant) {
            clauses.push(format!("p.{column} = ?"));
            args.push(tenant.as_str().into());
        }
        if let Some(status) = status.filter(|s| !s.is_empty()) {
            clauses.push(format!("p.{} = ?", t.proposal_status));
            args.push(status.into());
        }
        if !clauses.is_empty() {
            query.push_str(&format!(" WHERE {}", clauses.join(" AND ")));
        }
        query.push_str(&format!(
            " ORDER BY p.{} DESC, p.{} DESC",
            t.proposal_proposed_at, t.proposal_id
        ));
        let rows = self
            .rows_in_tenant(tenant.as_deref(), &self.sql(&query), &args)
            .await?;
        rows.iter()
            .map(|row| self.scan_role_proposal(row))
            .collect()
    }

    async fn approve_role_proposal(
        &self,
        id: &str,
        reviewer_id: &str,
        at: SystemTime,
    ) -> Result<RoleProposal, StoreError> {
        if !self.has_role_proposals() {
            return Err(StoreError::NoRoleProposals);
        }
        let tenant = self.proposal_tenant()?;
        let grant_tenant = self.grant_tenant()?;
        let proposal_db = self.proposal_key(id)?;
        let reviewer_db = self.user_key(reviewer_id)?;
        let mut tx = self.begin().await?;
        let result = self
            .approve_role_proposal_in(
                &mut tx,
                tenant.as_deref(),
                grant_tenant.as_deref(),
                &proposal_db,
                &reviewer_db,
                at,
            )
            .await;
        finish(tx, result).await
    }

    async fn deny_role_proposal(
        &self,
        id: &str,
        reviewer_id: &str,
        at: SystemTime,
    ) -> Result<RoleProposal, StoreError> {
        if !self.has_role_proposals() {
            return Err(StoreError::NoRoleProposals);
        }
        let tenant = self.proposal_tenant()?;
        let proposal_db = self.proposal_key(id)?;
        let reviewer_db = self.user_key(reviewer_id)?;
        let mut tx = self.begin().await?;
        let result = self
            .deny_role_proposal_in(&mut tx, tenant.as_deref(), &proposal_db, &reviewer_db, at)
            .await;
        finish(tx, result).await
    }

    fn oauth(&self) -> Option<&dyn super::oauth_store::OAuthStore> {
        self.oauth
            .as_ref()
            .map(|_| self as &dyn super::oauth_store::OAuthStore)
    }

    fn directory(&self) -> Option<&dyn super::directory_store::DirectoryStore> {
        self.directory
            .as_ref()
            .map(|_| self as &dyn super::directory_store::DirectoryStore)
    }

    fn has_external_identities(&self) -> bool {
        self.descriptor.external_identity.is_some()
    }

    async fn find_external_user(
        &self,
        external: &ExternalSubject,
    ) -> Result<ExternalUserRecord, StoreError> {
        if !self.has_external_identities() {
            return Err(StoreError::NoExternalIdentities);
        }
        let t = &self.t;
        let disabled = match &self.directory {
            Some(d) => format!("COALESCE(x.{}, c.{})", d.removed_at, t.disabled),
            None => format!("c.{}", t.disabled),
        };
        let query = format!(
            "SELECT x.{}, u.{}, u.{}, {disabled}, c.{}, x.{} FROM {} x JOIN {} u ON u.{} = x.{} LEFT JOIN {} c ON c.{} = x.{} WHERE x.{} = ? AND x.{} = ?",
            t.external_user,
            t.user_login,
            t.user_name,
            t.pending,
            t.external_last_seen_at,
            t.external,
            t.user,
            t.user_key,
            t.external_user,
            t.credential,
            t.credential_user,
            t.external_user,
            t.external_issuer,
            t.external_subject
        );
        let args = [
            external.issuer.as_str().into(),
            external.subject.as_str().into(),
        ];
        let rows = self.direct().rows(&self.sql(&query), &args).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        Ok(ExternalUserRecord {
            user: User {
                id: self.user_key.to_wire(&text(row, 0)?),
                login: text(row, 1)?,
                name: text(row, 2)?,
                disabled: optional_time(row, 3)?.is_some(),
                pending: optional_time(row, 4)?.is_some(),
                roles: Vec::new(),
            },
            last_seen_at: optional_time(row, 5)?,
        })
    }

    async fn link_external_identity(
        &self,
        login: &str,
        external: &ExternalSubject,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        if !self.has_external_identities() {
            return Err(StoreError::NoExternalIdentities);
        }
        let login = self.parse_login(login)?;
        let mut tx = self.begin().await?;
        let result = self
            .link_external_identity_in(&mut tx, &login, external, at)
            .await;
        finish(tx, result).await
    }

    async fn touch_external_identity(
        &self,
        external: &ExternalSubject,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError> {
        if !self.has_external_identities() {
            return Err(StoreError::NoExternalIdentities);
        }
        let t = &self.t;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ? AND ({} IS NULL OR {} < ?)",
            t.external,
            t.external_last_seen_at,
            t.external_issuer,
            t.external_subject,
            t.external_last_seen_at,
            t.external_last_seen_at
        );
        self.direct()
            .run(
                &self.sql(&query),
                &[
                    self.time_arg(at),
                    external.issuer.as_str().into(),
                    external.subject.as_str().into(),
                    self.time_arg(stale_before),
                ],
            )
            .await
            .map(drop)
    }

    async fn rename_user(&self, user_id: &str, name: &str) -> Result<String, StoreError> {
        let key = self.user_key(user_id)?;
        let t = &self.t;
        if self.name_is_login {
            return Ok(self.find_user(&t.user_key, key).await?.user.name);
        }
        let parsed = self.parse_name(name)?;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ?",
            t.user, t.user_name, t.user_key
        );
        let written = self
            .direct()
            .run(&self.sql(&query), &[parsed.as_str().into(), key.into()])
            .await?;
        if written == 0 {
            return Err(StoreError::NotFound);
        }
        Ok(parsed)
    }

    fn has_tenancy(&self) -> bool {
        self.descriptor.tenancy.is_some()
    }

    fn has_tenant_members(&self) -> bool {
        self.t.members_table.is_some()
    }

    fn has_tenant_role_grants(&self) -> bool {
        self.t.grant_tenant.is_some()
    }

    async fn is_tenant_member(&self, tenant_id: &str, user_id: &str) -> Result<bool, StoreError> {
        let (Some(table), Some(tenant_col), Some(user_col), Some(revoked_col)) = (
            &self.t.members_table,
            &self.t.members_tenant,
            &self.t.members_user,
            &self.t.members_revoked_at,
        ) else {
            return Ok(true);
        };
        let user = self.user_key(user_id)?;
        let query = format!(
            "SELECT 1 FROM {table} WHERE {tenant_col} = ? AND {user_col} = ? AND {revoked_col} IS NULL LIMIT 1"
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[tenant_id.into(), user.into()])
            .await?;
        Ok(!rows.is_empty())
    }

    async fn standing(
        &self,
        tenant_id: Option<&str>,
        user_id: &str,
    ) -> Result<TenantStanding, StoreError> {
        let t = &self.t;
        let user = self.user_key(user_id)?;
        let mut standing = TenantStanding {
            member: true,
            guest: false,
        };
        if let Some(guest) = &t.user_guest {
            let query = format!("SELECT {guest} FROM {} WHERE {} = ?", t.user, t.user_key);
            let rows = self
                .direct()
                .rows(&self.sql(&query), &[user.as_str().into()])
                .await?;
            standing.guest = rows.first().is_none_or(|row| !is_false(row, 0));
        }
        let (Some(table), Some(tenant_col), Some(user_col), Some(revoked_col)) = (
            &t.members_table,
            &t.members_tenant,
            &t.members_user,
            &t.members_revoked_at,
        ) else {
            return Ok(standing);
        };
        let Some(tenant_id) = tenant_id else {
            // In no tenant nothing says whether they are a guest of one.
            standing.guest |= t.members_guest.is_some();
            return Ok(standing);
        };
        let query = format!(
            "SELECT {} FROM {table} WHERE {tenant_col} = ? AND {user_col} = ? AND {revoked_col} IS NULL",
            t.members_guest.as_deref().unwrap_or("NULL"),
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[tenant_id.into(), user.into()])
            .await?;
        standing.member = !rows.is_empty();
        standing.guest |= t.members_guest.is_some() && rows.iter().any(|row| !is_false(row, 0));
        Ok(standing)
    }

    fn has_invitations(&self) -> bool {
        self.descriptor.invitation.is_some()
    }

    async fn confirmed_address(&self, user_id: &str) -> Result<Option<String>, StoreError> {
        self.confirmed_login(user_id).await
    }

    async fn open_invitations(
        &self,
        address: &str,
        tenant_id: Option<&str>,
        at: SystemTime,
    ) -> Result<Vec<OpenInvitation>, StoreError> {
        self.open_invitations_of(address, tenant_id, at).await
    }

    async fn claim_invitation(
        &self,
        invitation: &OpenInvitation,
        user_id: &str,
        address: &str,
        at: SystemTime,
    ) -> Result<bool, StoreError> {
        self.claim(invitation, user_id, address, at).await
    }

    async fn user_roles_in_tenant(
        &self,
        tenant_id: &str,
        user_id: &str,
    ) -> Result<Vec<Role>, StoreError> {
        if !self.has_roles() {
            return Ok(Vec::new());
        }
        let key = self.user_key(user_id)?;
        let tenant = self.t.grant_tenant.as_ref().map(|_| tenant_id);
        self.read_user_roles(tenant, &key).await
    }

    async fn grant_role_in_tenant(
        &self,
        tenant_id: &str,
        user_id: &str,
        role_id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let tenant = self.t.grant_tenant.as_ref().map(|_| tenant_id);
        self.change_grant(tenant, user_id, role_id, Some(at)).await
    }

    async fn revoke_role_in_tenant(
        &self,
        tenant_id: &str,
        user_id: &str,
        role_id: &str,
    ) -> Result<(), StoreError> {
        let tenant = self.t.grant_tenant.as_ref().map(|_| tenant_id);
        self.change_grant(tenant, user_id, role_id, None).await
    }

    async fn resolve_tenant_by_host(&self, host: &str) -> Result<Option<String>, StoreError> {
        let (Some(table), Some(key_col), Some(host_col)) = (
            &self.t.tenant_table,
            &self.t.tenant_key,
            &self.t.tenant_host,
        ) else {
            return Ok(None);
        };
        let Ok(normalized) = crate::tenancy::normalize_host(host) else {
            return Ok(None);
        };
        let query =
            format!("SELECT {key_col} FROM {table} WHERE LOWER({host_col}) = LOWER(?) LIMIT 1");
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[normalized.into()])
            .await?;
        rows.first().map(|row| text(row, 0)).transpose()
    }

    async fn resolve_tenant_by_key(&self, key: &str) -> Result<Option<String>, StoreError> {
        let (Some(table), Some(key_col)) = (&self.t.tenant_table, &self.t.tenant_key) else {
            return Ok(None);
        };
        let query = format!("SELECT {key_col} FROM {table} WHERE {key_col} = ? LIMIT 1");
        let rows = self.direct().rows(&self.sql(&query), &[key.into()]).await?;
        rows.first().map(|row| text(row, 0)).transpose()
    }
}
