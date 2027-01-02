//! Sqlite moderation service and restriction reader (#931).

use async_trait::async_trait;
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::SystemTime;

use super::service::Host;
use super::sql::{self, Backend, RestrictionTable, Service};
use super::{
    ActInput, ActResult, ActiveRestriction, BestEffortErrorFn, ClockFn, ModerationHandler,
    ModerationNotifier, PermissionsOfFn, QueueItem, QueueQuery, ReadTargetFn, ReportInput,
    ReportReceipt, RestrictionReader, TargetConfig,
};
use crate::auth::Principal;
use crate::memorystore::MemoryStore;
use crate::orm::sqlite::Tables;
use crate::page::Page;
use crate::tenancy::{current_tenant, TenantContext};
use crate::ApiError;
use rusqlite::Connection;
use std::sync::Mutex;

/// Configuration for [`SqliteModerationService`].
pub struct SqliteServiceOptions {
    pub connection: Arc<Mutex<Connection>>,
    pub reports_table: String,
    pub restrictions_table: String,
    pub audit_table: String,
    pub escalations_table: Option<String>,
    pub targets: BTreeMap<String, TargetConfig>,
    /// Reads the row a report names as its caller sees it, none for one
    /// they may not see ([`read_as_caller`]). For none the row is read
    /// from its table, whoever sees it, as a moderator's decision always
    /// reads it. A row it answers without its author has the stored
    /// row's.
    pub read_target: Option<ReadTargetFn>,
    pub permissions_of: Option<PermissionsOfFn>,
    pub memory_store: Option<Arc<dyn MemoryStore>>,
    pub notifier: Option<Arc<dyn ModerationNotifier>>,
    pub clock: Option<ClockFn>,
    pub on_best_effort_err: Option<BestEffortErrorFn>,
}

/// Reads a report's target through the repositories of `tables`, as its
/// caller: none for a row that is not there, or that they may not see
/// (D156). It answers the row empty, and the service reads its author
/// from the stored row.
#[must_use]
pub fn read_as_caller(tables: Tables) -> ReadTargetFn {
    Arc::new(move |actor, target_type, id| {
        let (tables, actor) = (tables.clone(), actor.clone());
        let (target_type, id) = (target_type.to_owned(), Value::from(id));
        let tenant = current_tenant();
        Box::pin(async move {
            let seen = tables.sees(&actor, tenant, &target_type, id).await?;
            Ok(seen.then(Map::new))
        })
    })
}

/// Reads restrictions anew on every request. Only table metadata and
/// statement text are cached, independently of the caller and tenant.
pub struct SqliteRestrictions {
    connection: Arc<Mutex<Connection>>,
    table: Arc<RestrictionTable>,
}

impl SqliteRestrictions {
    #[must_use]
    pub fn new(connection: Arc<Mutex<Connection>>, restrictions_table: String) -> Self {
        Self {
            connection,
            table: Arc::new(RestrictionTable::new(restrictions_table)),
        }
    }
}

#[async_trait]
impl RestrictionReader for SqliteRestrictions {
    async fn active_restriction(
        &self,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        self.active_restriction_in(current_tenant().as_ref(), subjects, scope_id, now)
            .await
    }
    async fn active_restriction_in(
        &self,
        tenant: Option<&TenantContext>,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        if subjects.is_empty() {
            return Ok(None);
        }
        let table = Arc::clone(&self.table);
        let tenant = tenant.cloned();
        let subjects = subjects.to_vec();
        let scope = scope_id.to_owned();
        sql::on_connection(&self.connection, move |conn| {
            sql::sqlite_active(conn, &table, tenant.as_ref(), &subjects, &scope, now)
        })
        .await
    }
}

/// Restriction reader over an ORM database, including the caller's held writes.
pub struct SqliteTableRestrictions {
    tables: Tables,
    table: Arc<RestrictionTable>,
}

impl SqliteTableRestrictions {
    #[must_use]
    pub fn new(tables: Tables, restrictions_table: impl Into<String>) -> Self {
        Self {
            tables,
            table: Arc::new(RestrictionTable::new(restrictions_table.into())),
        }
    }
}

#[async_trait]
impl RestrictionReader for SqliteTableRestrictions {
    async fn active_restriction(
        &self,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        self.active_restriction_in(current_tenant().as_ref(), subjects, scope_id, now)
            .await
    }
    async fn active_restriction_in(
        &self,
        tenant: Option<&TenantContext>,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        if subjects.is_empty() {
            return Ok(None);
        }
        let table = Arc::clone(&self.table);
        let tenant = tenant.cloned();
        let subjects = subjects.to_vec();
        let scope = scope_id.to_owned();
        self.tables
            .database()
            .read_async(move |conn| {
                sql::sqlite_active(conn, &table, tenant.as_ref(), &subjects, &scope, now)
            })
            .await
    }
}

/// Moderation operations for Sqlite. A tenant-scoped operation reads and
/// writes only the task's tenant and returns 403 without one.
pub struct SqliteModerationService {
    inner: Service,
    reader: Arc<SqliteRestrictions>,
}

impl SqliteModerationService {
    #[must_use]
    pub fn new(opts: SqliteServiceOptions) -> Self {
        let reader = Arc::new(SqliteRestrictions::new(
            opts.connection.clone(),
            opts.restrictions_table,
        ));
        let host = Host {
            targets: opts.targets,
            permissions_of: opts.permissions_of,
            memory_store: opts.memory_store,
            notifier: opts.notifier,
            clock: opts.clock.unwrap_or_else(|| Arc::new(SystemTime::now)),
            on_best_effort_err: opts.on_best_effort_err,
        };
        let inner = Service::new(
            Backend::Sqlite(opts.connection),
            opts.reports_table,
            Arc::clone(&reader.table),
            opts.audit_table,
            opts.escalations_table,
            host,
            opts.read_target,
        );
        Self { inner, reader }
    }

    /// Returns a reader sharing this service's cached table metadata.
    #[must_use]
    pub fn reader(&self) -> Arc<SqliteRestrictions> {
        Arc::clone(&self.reader)
    }

    pub async fn report(
        &self,
        actor: &Principal,
        input: ReportInput,
    ) -> Result<ReportReceipt, ApiError> {
        self.inner.report(actor, input).await
    }
    pub async fn queue(
        &self,
        actor: &Principal,
        query: QueueQuery,
    ) -> Result<Page<QueueItem>, ApiError> {
        self.inner.queue(actor, query).await
    }
    pub async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
        self.inner.act(actor, input).await
    }
}

#[async_trait]
impl ModerationHandler for SqliteModerationService {
    async fn report(
        &self,
        actor: &Principal,
        input: ReportInput,
    ) -> Result<ReportReceipt, ApiError> {
        self.report(actor, input).await
    }
    async fn queue(
        &self,
        actor: &Principal,
        query: QueueQuery,
    ) -> Result<Page<QueueItem>, ApiError> {
        self.queue(actor, query).await
    }
    async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
        self.act(actor, input).await
    }
}
