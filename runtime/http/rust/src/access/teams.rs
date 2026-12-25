//! A caller's teams (#735). A database's `@team` table holds teams, whose
//! rows are principals an `@audience` row's `audienceNamed` may name by
//! their ids, and its `@teamMembers` table their membership: each row puts
//! a member, a user's id or another team's, in a team.
//!
//! Teams nest: a caller's ids are its own and those of every team it
//! belongs to, directly or through another team. [`TeamAuthenticator`]
//! reads them on every call, with the membership table's one recursive
//! statement ([`Table::teams`](crate::orm::Table::teams), sqlutil's
//! `TeamsSQL`), and puts them on the principal ([`Principal::teams`]), so a
//! read of an `@audience` table, one overlap of a row's effective audience
//! with the caller's ids ([`crate::orm::audience_conditions`]), admits a row
//! named for a team to each of its members. The statement's `UNION` drops a
//! team it has found already, so a cycle in the membership ends the read.
//! Nothing is cached: a member removed from a team is refused the team's
//! rows at its next call, as a revoked grant is. An agent run's teams are
//! those of whom it acts for, beside its own, as its audience is.

use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use http::Method;

use crate::auth::{Authenticator, Principal, PrincipalKind};
use crate::orm::{Definition, Error, ACCESS_TEAM_MEMBERS};
use crate::tenancy::{tenant_of, TenantContext};
use crate::uuid62::parse_uuid;
use crate::ApiError;

/// The ids `principal`'s teams are read from: its own and, for an agent
/// run, whom it acts for, each a UUID; a subject that is no UUID belongs
/// to no team.
pub fn team_subjects(principal: &Principal) -> Vec<uuid::Uuid> {
    let acting_for = match principal.kind {
        PrincipalKind::Agent => principal.acting_for.as_ref().map(|a| a.subject.as_str()),
        _ => None,
    };
    // A share link is a member of nothing, and neither is the id of every
    // member (#1360).
    let subject = Some(principal.subject.as_str()).filter(|_| !principal.is_link());
    [subject, acting_for]
        .into_iter()
        .flatten()
        .filter(|id| !crate::share::is_members_principal(id))
        .filter_map(parse_uuid)
        .collect()
}

/// The statement of the definition's `@teamMembers` table, or the error of
/// a database with none.
pub fn teams_statement(definition: &Definition) -> Result<&str, Error> {
    definition
        .access_table(ACCESS_TEAM_MEMBERS)
        .and_then(|table| table.teams.as_deref())
        .ok_or_else(|| Error::Definition("the ORM has no @teamMembers table (#735)".to_owned()))
}

/// What reads a principal's teams on every call: the Postgres pool's, or
/// a SQLite file's.
#[async_trait]
pub trait TeamReader: Send + Sync + 'static {
    /// The teams `ids` are members of, directly or through another team,
    /// once each, hyphenated.
    async fn teams(&self, ids: Vec<uuid::Uuid>) -> Result<Vec<String>, ApiError>;

    /// The teams `ids` are members of in `tenant`, the one the request
    /// resolved, which [`TeamAuthenticator`] reads (#923). A reader of a
    /// tenant's teams implements it, and answers none with no tenant; one
    /// that does not, whose teams are no tenant's, answers its
    /// [`TeamReader::teams`].
    async fn teams_in(
        &self,
        tenant: Option<&TenantContext>,
        ids: Vec<uuid::Uuid>,
    ) -> Result<Vec<String>, ApiError> {
        let _ = tenant;
        self.teams(ids).await
    }
}

/// The router's [`Authenticator`] of a database's teams (#735): `inner`
/// establishes the caller, and the caller's teams, read on every call, go
/// on its principal ([`Principal::teams`]). A request `inner` establishes
/// no principal for stays anonymous; a principal in no team gets none.
/// Every other method is `inner`'s.
pub struct TeamAuthenticator {
    reader: Arc<dyn TeamReader>,
    inner: Arc<dyn Authenticator>,
    #[cfg(feature = "server")]
    cache: Option<crate::singleflight::SingleflightCache<Vec<String>>>,
}

impl TeamAuthenticator {
    /// The authenticator over `reader`, the teams of a database, around
    /// `inner`.
    pub fn new(reader: Arc<dyn TeamReader>, inner: Arc<dyn Authenticator>) -> Self {
        Self {
            reader,
            inner,
            #[cfg(feature = "server")]
            cache: None,
        }
    }

    /// Attaches an optional short-TTL singleflight cache for reconnect storms (#927).
    /// Zero TTL leaves caching disabled.
    #[cfg(feature = "server")]
    pub fn with_singleflight_ttl(mut self, ttl: std::time::Duration) -> Self {
        if !ttl.is_zero() {
            self.cache = Some(crate::singleflight::SingleflightCache::new(
                crate::singleflight::SingleflightOptions {
                    ttl,
                    ..Default::default()
                },
            ));
        }
        self
    }

    /// Attaches an explicit [`crate::singleflight::SingleflightCache`] (#927).
    #[cfg(feature = "server")]
    pub fn with_singleflight_cache(
        mut self,
        cache: crate::singleflight::SingleflightCache<Vec<String>>,
    ) -> Self {
        self.cache = Some(cache);
        self
    }
}

#[async_trait]
impl Authenticator for TeamAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(mut principal) = self.inner.authenticate(request).await? else {
            return Ok(None);
        };
        let ids = team_subjects(&principal);
        if ids.is_empty() {
            return Ok(Some(principal));
        }
        let tenant = tenant_of(&request.extensions);
        #[cfg(feature = "server")]
        let teams = if let Some(cache) = self.cache.as_ref() {
            let mut key_parts: Vec<String> =
                ids.iter().map(|id| id.hyphenated().to_string()).collect();
            key_parts.sort();
            // One tenant's teams never answer for another's.
            let of = tenant.as_ref().map_or("", TenantContext::tenant_id);
            key_parts.insert(0, of.to_owned());
            let cache_key = key_parts.join(",");
            let reader = Arc::clone(&self.reader);
            cache
                .get_or_load(&cache_key, move |load_ctx| {
                    let reader = Arc::clone(&reader);
                    let (tenant, ids) = (tenant.clone(), ids.clone());
                    async move {
                        load_ctx.mark_checkout();
                        reader.teams_in(tenant.as_ref(), ids).await
                    }
                })
                .await?
        } else {
            self.reader.teams_in(tenant.as_ref(), ids).await?
        };
        #[cfg(not(feature = "server"))]
        let teams = self.reader.teams_in(tenant.as_ref(), ids).await?;
        if !teams.is_empty() {
            principal.teams = Some(teams);
        }
        Ok(Some(principal))
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        self.inner.permits(held, required)
    }

    fn has_own_matcher(&self) -> bool {
        self.inner.has_own_matcher()
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        self.inner.called(principal, operation, method).await
    }
}

#[cfg(feature = "postgres")]
pub use self::postgres::*;

#[cfg(feature = "postgres")]
mod postgres {
    use async_trait::async_trait;
    use deadpool_postgres::GenericClient;

    use super::{teams_statement, TeamReader};
    use crate::orm::postgres::{begin_in_tenant, commit, Tables};
    use crate::orm::{Definition, Error, ACCESS_TEAM_MEMBERS};
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::ApiError;

    /// The teams `ids` are members of, directly or through another team,
    /// once each, hyphenated, read through the definition's `@teamMembers`
    /// table on `client` (#735). Row-level security holds a tenant's teams
    /// to the tenant the transaction `client` is names.
    pub async fn teams_of<C: GenericClient + Sync>(
        client: &C,
        definition: &Definition,
        ids: &[uuid::Uuid],
    ) -> Result<Vec<String>, Error> {
        if ids.is_empty() {
            return Ok(Vec::new());
        }
        let statement = teams_statement(definition)?;
        let rows = client
            .query(statement, &[&ids.to_vec()])
            .await
            .map_err(|err| Error::Database(format!("read the caller's teams: {err}")))?;
        Ok(rows
            .iter()
            .map(|row| row.get::<_, uuid::Uuid>(0).hyphenated().to_string())
            .collect())
    }

    /// [`teams_of`] in `tenant` (#923), on a transaction that may name
    /// another tenant, or bypass row-level security for what it read as the
    /// system: the settings it had stand again after the read.
    pub(crate) async fn teams_of_tenant<C: GenericClient + Sync>(
        client: &C,
        definition: &Definition,
        tenant: &TenantContext,
        ids: &[uuid::Uuid],
    ) -> Result<Vec<String>, Error> {
        let failed =
            |err: tokio_postgres::Error| Error::Database(format!("read the caller's teams: {err}"));
        let row = client
            .query_one(
                "SELECT COALESCE(current_setting('app.tenant_id', true), ''), COALESCE(current_setting('app.tenant_bypass', true), '')",
                &[],
            )
            .await
            .map_err(failed)?;
        let (named, bypass): (String, String) = (row.get(0), row.get(1));
        let set = "SELECT set_config('app.tenant_id', $1, true), set_config('app.tenant_bypass', $2, true)";
        client
            .execute(set, &[&tenant.tenant_id(), &""])
            .await
            .map_err(failed)?;
        let teams = teams_of(client, definition, ids).await?;
        client
            .execute(set, &[&named, &bypass])
            .await
            .map_err(failed)?;
        Ok(teams)
    }

    /// The teams of the database `tables` reaches, read on a connection of
    /// the pool for each call: what [`super::TeamAuthenticator`] takes on
    /// Postgres. Where they are a tenant's, a call reads the request's
    /// tenant's, and none with no tenant.
    pub struct PostgresTeams {
        tables: Tables,
    }

    impl PostgresTeams {
        /// The teams of `tables`' database; refuses one with no
        /// `@teamMembers` table.
        pub fn new(tables: Tables) -> Result<Self, Error> {
            teams_statement(tables.definition()?)?;
            Ok(Self { tables })
        }
    }

    #[async_trait]
    impl TeamReader for PostgresTeams {
        async fn teams(&self, ids: Vec<uuid::Uuid>) -> Result<Vec<String>, ApiError> {
            self.teams_in(current_tenant().as_ref(), ids).await
        }

        async fn teams_in(
            &self,
            tenant: Option<&TenantContext>,
            ids: Vec<uuid::Uuid>,
        ) -> Result<Vec<String>, ApiError> {
            let definition = self.tables.definition()?;
            let scoped = definition
                .access_table(ACCESS_TEAM_MEMBERS)
                .is_some_and(|table| table.tenant_scoped);
            let tenant = tenant.filter(|_| scoped);
            if scoped && tenant.is_none() {
                return Ok(Vec::new());
            }
            let mut client = self.tables.pool().get().await.map_err(|err| {
                tracing::error!(error = %err, "Database unreachable");
                ApiError::service_unavailable("The database is temporarily unavailable")
            })?;
            let Some(tenant) = tenant else {
                return Ok(teams_of(&client, definition, &ids).await?);
            };
            let tx = begin_in_tenant(&mut client, tenant).await?;
            let teams = teams_of(&tx, definition, &ids).await?;
            commit(tx).await?;
            Ok(teams)
        }
    }
}

#[cfg(feature = "sqlite")]
pub mod sqlite {
    //! A caller's teams on a SQLite file (#735), as on Postgres: the
    //! statement's one parameter is a JSON array of the ids' text.

    use async_trait::async_trait;
    use rusqlite::{params_from_iter, Connection};

    use super::{teams_statement, TeamReader};
    use crate::orm::sqlite::Tables;
    use crate::orm::{Definition, Error, Table, ACCESS_TEAM_MEMBERS};
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::uuid62::parse_uuid;
    use crate::ApiError;

    /// The teams `ids` are members of, directly or through another team,
    /// once each, hyphenated, read through the definition's `@teamMembers`
    /// table on `connection` (#735). It reads every tenant's, where the
    /// teams are a tenant's; [`teams_of_tenant`] reads one's.
    pub fn teams_of(
        connection: &Connection,
        definition: &Definition,
        ids: &[uuid::Uuid],
    ) -> Result<Vec<String>, Error> {
        read_teams(connection, teams_statement(definition)?, None, ids)
    }

    /// The teams `ids` are members of in `tenant` (#923): each step of the
    /// nesting reads the tenant's membership alone, which SQLite has no
    /// row-level security to hold it to. Where the teams are no tenant's it
    /// reads them all, and where they are, with no tenant, none.
    pub fn teams_of_tenant(
        connection: &Connection,
        definition: &Definition,
        tenant: Option<&TenantContext>,
        ids: &[uuid::Uuid],
    ) -> Result<Vec<String>, Error> {
        let members = definition
            .access_table(ACCESS_TEAM_MEMBERS)
            .filter(|table| table.tenant_scoped);
        match (members, tenant) {
            (None, _) => teams_of(connection, definition, ids),
            (Some(_), None) => Ok(Vec::new()),
            (Some(members), Some(tenant)) => read_teams(
                connection,
                &tenant_statement(members)?,
                Some(tenant.tenant_id()),
                ids,
            ),
        }
    }

    /// The statement of the `@teamMembers` table `members` (sqlutil's
    /// `SQLiteTeamsSQL`), both its arms kept to the tenant that is its
    /// second parameter.
    fn tenant_statement(members: &Table) -> Result<String, Error> {
        let column = |field: &str| {
            let mut columns = members.columns.iter();
            columns
                .find(|column| column.field == field)
                .map(|column| column.column.as_str())
                .ok_or_else(|| {
                    Error::Definition(format!(
                        "the @teamMembers table {} has no {field} column (#735)",
                        members.name
                    ))
                })
        };
        let (team, member) = (column("team")?, column("member")?);
        let table = &members.table;
        let tenant = format!("\"{}\"", members.tenant_column_name().replace('"', "\"\""));
        Ok(format!(
            "WITH RECURSIVE teams(id) AS (\
             SELECT m.{team} FROM {table} AS m \
             WHERE m.{member} IN (SELECT value FROM json_each(?1)) AND m.{tenant} = ?2 \
             UNION \
             SELECT m.{team} FROM {table} AS m JOIN teams ON m.{member} = teams.id \
             WHERE m.{tenant} = ?2\
             ) SELECT id FROM teams"
        ))
    }

    /// Runs `statement`, whose parameters are the ids and the tenant, if it
    /// names one.
    fn read_teams(
        connection: &Connection,
        statement: &str,
        tenant: Option<&str>,
        ids: &[uuid::Uuid],
    ) -> Result<Vec<String>, Error> {
        if ids.is_empty() {
            return Ok(Vec::new());
        }
        let starts: Vec<String> = ids.iter().map(|id| id.hyphenated().to_string()).collect();
        let starts =
            serde_json::to_string(&starts).map_err(|err| Error::Database(err.to_string()))?;
        let params = std::iter::once(starts.as_str()).chain(tenant);
        let fail =
            |err: rusqlite::Error| Error::Database(format!("read the caller's teams: {err}"));
        let mut prepared = connection.prepare(statement).map_err(fail)?;
        let rows = prepared
            .query_map(params_from_iter(params), |row| row.get::<_, String>(0))
            .map_err(fail)?;
        let mut teams = Vec::new();
        for row in rows {
            let text = row.map_err(fail)?;
            teams.push(parse_uuid(&text).map_or(text, |id| id.hyphenated().to_string()));
        }
        Ok(teams)
    }

    /// The teams of the SQLite file `tables` reaches, each call's read on a
    /// reading connection of the file: what [`super::TeamAuthenticator`]
    /// takes on SQLite. Where they are a tenant's, a call reads the
    /// request's tenant's, and none with no tenant.
    pub struct SqliteTeams {
        tables: Tables,
    }

    impl SqliteTeams {
        /// The teams of `tables`' file; refuses one with no `@teamMembers`
        /// table.
        pub fn new(tables: Tables) -> Result<Self, Error> {
            teams_statement(tables.definition()?)?;
            Ok(Self { tables })
        }
    }

    #[async_trait]
    impl TeamReader for SqliteTeams {
        async fn teams(&self, ids: Vec<uuid::Uuid>) -> Result<Vec<String>, ApiError> {
            self.teams_in(current_tenant().as_ref(), ids).await
        }

        async fn teams_in(
            &self,
            tenant: Option<&TenantContext>,
            ids: Vec<uuid::Uuid>,
        ) -> Result<Vec<String>, ApiError> {
            let definition = self.tables.definition()?;
            let tenant = tenant.cloned();
            Ok(self
                .tables
                .database()
                .read_async(move |connection| {
                    teams_of_tenant(connection, definition, tenant.as_ref(), &ids)
                })
                .await?)
        }
    }
}
