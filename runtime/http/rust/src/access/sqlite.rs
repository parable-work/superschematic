//! The grants and the table access log on a SQLite file (D156, D182,
//! #611), as the Postgres ones in [`crate::access`] are: a grant is a row
//! of the database's `@accessGrants` table, read on every call, so a grant
//! that ended or was revoked is refused at the very next one, and the
//! access log is a row of its `@accessLog` table, written as the system
//! actor. Each reads and writes through the SQLite repositories, on a
//! `rusqlite::Connection` the caller holds and in its transaction, as any
//! repository there does; [`GrantAuthenticator`] and [`TableAccessLog`]
//! open their own on the file's [`Database`](crate::orm::sqlite::Database),
//! off the caller's thread.

use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;
use http::request::Parts;
use http::Method;
use rusqlite::Connection;

use super::shared::{
    active_filter, admit_grant, ended_by_row, ended_refusal, ends_by_state, grant_principal,
    grant_row, grants_of, new_token, revoked_at, role_filter, target_filter, token_filter,
};
use super::{
    access_log_row, AccessLog, AccessLogEntry, ActiveGrantsFilter, IssueGrant, IssuedGrant,
    GRANT_TOKEN_PREFIX,
};
use crate::auth::{bearer_token, Authenticator, Principal};
use crate::orm::sqlite::{Repositories, Tables};
use crate::orm::{Definition, Error, FindOptions, Values, ACCESS_LOG, ACCESS_ROLES};
use crate::tenancy::{current_tenant, tenant_of, TenantContext};
use crate::ApiError;

grant_operations!([] [] Repositories<'_>, []);

/// Revokes the grant whose key is `id` at `at`, as the system actor: the
/// next call its token makes is refused.
pub fn revoke_grant(
    connection: &Connection,
    definition: &Definition,
    id: &str,
    at: SystemTime,
) -> Result<(), Error> {
    let system = Repositories::new(connection, definition)?.as_system();
    revoke_grant_as(&system, id, at)
}

/// Why `grant` is not active at `now`, or none when it is (D156): it was
/// revoked, it has not started, it has ended by its date, its target's
/// field holds the state that ends it, or its target is gone. The target
/// is counted as the system actor, with no value of its read.
pub fn grant_ended(
    connection: &Connection,
    definition: &Definition,
    grant: &Values,
    now: SystemTime,
) -> Result<Option<&'static str>, Error> {
    let system = Repositories::new(connection, definition)?.as_system();
    grant_ended_as(&system, grant, now)
}

/// The read of the active grants (D156): each grant that has started, has
/// not ended by its date or its target's state, and was not revoked, of a
/// holder, of a target, or every one, read as the system actor.
pub fn active_grants(
    connection: &Connection,
    definition: &Definition,
    filter: &ActiveGrantsFilter,
) -> Result<Vec<Values>, Error> {
    let system = Repositories::new(connection, definition)?.as_system();
    active_grants_as(&system, filter)
}

/// The principal the grant whose token is `token` establishes at `now`,
/// read on `connection` as the system actor; 401 for an unknown token, a
/// grant that ended or was revoked, a calendar feed's and an agent run's.
pub fn authenticate_grant(
    connection: &Connection,
    definition: &Definition,
    token: &str,
    now: SystemTime,
) -> Result<Principal, ApiError> {
    let system = Repositories::new(connection, definition)?.as_system();
    authenticate_grant_as(&system, token, now, false)
}

/// The router's [`Authenticator`] for grants on a SQLite file (D156), the
/// Postgres `GrantAuthenticator`'s twin: a request whose Authorization is
/// `Bearer grant_...` runs as the grant's holder, a party, with its role's
/// permissions and the grant's reach, read on a reading connection of the
/// file on every call; every other request is `inner`'s to establish. Where
/// the grants are a tenant's (#923), a token is its holder's in the
/// request's tenant alone, and no one's with no tenant.
pub struct GrantAuthenticator {
    tables: Tables,
    inner: Option<Arc<dyn Authenticator>>,
    now: Option<Arc<dyn Fn() -> SystemTime + Send + Sync>>,
    runs: bool,
}

impl GrantAuthenticator {
    /// The grants of the database `tables` holds, which has the
    /// `@accessGrants` table and the UserRole table its roles are rows of;
    /// refuses a database with neither.
    pub fn new(tables: Tables) -> Result<Self, Error> {
        let definition = tables.definition()?;
        grants_of(definition)?;
        if definition.access_table(ACCESS_ROLES).is_none() {
            return Err(Error::Definition(
                "the ORM has no UserRole table, whose rows a grant's role names (D156)".to_owned(),
            ));
        }
        Ok(Self {
            tables,
            inner: None,
            now: None,
            runs: false,
        })
    }

    /// The authenticator taking an agent run's token too, as its run: the
    /// agent dispatcher's alone (D158, #618).
    pub(crate) fn admitting_runs(mut self) -> Self {
        self.runs = true;
        self
    }

    /// The authenticator establishing every caller that presents no
    /// grant's token as `inner` does.
    #[must_use]
    pub fn with_inner(mut self, inner: Arc<dyn Authenticator>) -> Self {
        self.inner = Some(inner);
        self
    }

    /// The time a grant is held to, the clock's unless set.
    #[must_use]
    pub fn with_clock(mut self, now: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Self {
        self.now = Some(now);
        self
    }

    async fn grant(
        &self,
        token: &str,
        tenant: Option<TenantContext>,
    ) -> Result<Principal, ApiError> {
        let definition = self.tables.definition()?;
        let now = self.now.as_ref().map_or_else(SystemTime::now, |now| now());
        let token = token.to_owned();
        let runs = self.runs;
        self.tables
            .database()
            .read_async(move |connection| {
                let system = Repositories::new(connection, definition)?.system_in(tenant.as_ref());
                authenticate_grant_as(&system, &token, now, runs)
            })
            .await
    }
}

#[async_trait]
impl Authenticator for GrantAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        match bearer_token(&request.headers) {
            Some(token) if token.starts_with(GRANT_TOKEN_PREFIX) => {
                let tenant = tenant_of(&request.extensions);
                self.grant(token, tenant).await.map(Some)
            }
            _ => match &self.inner {
                Some(inner) => inner.authenticate(request).await,
                None => Ok(None),
            },
        }
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        match &self.inner {
            Some(inner) => inner.permits(held, required),
            None => crate::auth::has_any_permission(held, required),
        }
    }

    fn has_own_matcher(&self) -> bool {
        self.inner
            .as_ref()
            .is_some_and(|inner| inner.has_own_matcher())
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        match &self.inner {
            Some(inner) => inner.called(principal, operation, method).await,
            None => Ok(()),
        }
    }
}

/// Records `entry` in the database's `@accessLog` table on `connection`,
/// as the system actor, stamped `at`: the row the table access log writes.
pub fn record_access(
    connection: &Connection,
    definition: &Definition,
    entry: &AccessLogEntry,
    at: SystemTime,
) -> Result<Values, Error> {
    let system = Repositories::new(connection, definition)?.as_system();
    record_access_as(&system, entry, at)
}

/// Records `entry` through `system`, the system's repositories, in the
/// tenant they are kept to.
fn record_access_as(
    system: &Repositories<'_>,
    entry: &AccessLogEntry,
    at: SystemTime,
) -> Result<Values, Error> {
    let log = system
        .definition()
        .access_table(ACCESS_LOG)
        .map(|table| table.name.clone())
        .ok_or_else(|| Error::Definition("the ORM has no @accessLog table (D156)".to_owned()))?;
    system.table(&log)?.create_one(&access_log_row(entry, at))
}

/// The access log over a SQLite database's `@accessLog` table (D156),
/// written as the system actor, each entry in a write transaction of its
/// own. Where it is a tenant's (#923), an entry is written in the task's
/// tenant, which the tenant layer sets for a request.
pub struct TableAccessLog {
    tables: Tables,
}

/// The access log of the database `tables` holds, or none for one with no
/// `@accessLog` table, so a router that takes it logs nothing.
pub fn access_log_of(tables: &Tables) -> Result<Option<TableAccessLog>, Error> {
    Ok(tables
        .definition()?
        .access_table(ACCESS_LOG)
        .map(|_| TableAccessLog {
            tables: tables.clone(),
        }))
}

#[async_trait]
impl AccessLog for TableAccessLog {
    async fn record(&self, entry: AccessLogEntry) -> Result<(), ApiError> {
        let definition = self.tables.definition()?;
        let tenant = current_tenant();
        self.tables
            .database()
            .write_async(move |connection| {
                let system = Repositories::new(connection, definition)?.system_in(tenant.as_ref());
                record_access_as(&system, &entry, SystemTime::now())
                    .map(|_| ())
                    .map_err(ApiError::from)
            })
            .await
    }
}
