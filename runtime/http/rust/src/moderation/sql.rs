//! One sequence of moderation operations for both storage engines.
//! An operation binds its tenant anew, even when it reuses a prepared plan.

mod statements;

use std::collections::BTreeMap;
use std::sync::{Arc, OnceLock};
use std::time::SystemTime;

use serde_json::{Map, Value};
use tokio::sync::OnceCell;

use super::service::{report_row, restricts, Cell, Decision, Host, Resolved};
use super::{
    duplicate_report, extract_author_id, format_rfc3339, queue_page, quote_ident, stored_forms,
    validate_action_input, ActInput, ActResult, ActiveRestriction, OpenReport, QueueItem,
    QueueQuery, QueueReport, ReadTargetFn, ReportInput, ReportReceipt, RestrictionKind,
    TargetConfig,
};
use crate::auth::Principal;
#[cfg(feature = "postgres")]
use crate::orm::store::{Db, PgClient, StoreClient};
use crate::orm::store::{SqlRow, SqlValue};
use crate::orm::{ConstraintKind, Error};
use crate::page::Page;
use crate::tenancy::{current_tenant, TenantContext};
use crate::uuid62::parse_uuid;
use crate::ApiError;
use statements::{Layout, Reports, Restrictions, Target};

/// A transaction on a pooled client or a single, already locked SQLite
/// connection. The SQLite implementations always complete synchronously.
trait Driver {
    const PG: bool;
    async fn query<T: Send + 'static>(
        &self,
        sql: &str,
        args: &[SqlValue],
        map: impl FnMut(&SqlRow<'_>) -> Result<T, Error> + Send + 'static,
    ) -> Result<Vec<T>, Error>;
    async fn execute(&self, sql: &str, args: &[SqlValue]) -> Result<u64, Error>;
}

#[cfg(feature = "postgres")]
impl<C: PgClient> Driver for Db<'_, C> {
    const PG: bool = true;
    async fn query<T: Send + 'static>(
        &self,
        sql: &str,
        args: &[SqlValue],
        map: impl FnMut(&SqlRow<'_>) -> Result<T, Error> + Send + 'static,
    ) -> Result<Vec<T>, Error> {
        (*self).query(sql, args, map).await
    }
    async fn execute(&self, sql: &str, args: &[SqlValue]) -> Result<u64, Error> {
        (*self).execute(sql, args).await
    }
}

#[cfg(feature = "sqlite")]
impl Driver for rusqlite::Connection {
    const PG: bool = false;
    async fn query<T: Send + 'static>(
        &self,
        sql: &str,
        args: &[SqlValue],
        map: impl FnMut(&SqlRow<'_>) -> Result<T, Error> + Send + 'static,
    ) -> Result<Vec<T>, Error> {
        crate::orm::store::sqlite_query(self, sql, args, map)
    }
    async fn execute(&self, sql: &str, args: &[SqlValue]) -> Result<u64, Error> {
        crate::orm::store::sqlite_execute(self, sql, args)
    }
}

fn text(value: &str) -> SqlValue {
    SqlValue::Text(Some(value.to_owned()))
}

fn list(values: Vec<String>) -> SqlValue {
    SqlValue::Text(Some(Value::from(values).to_string()))
}

// Keep the service's original error classification. SQLite's only public
// constraint error here is the duplicate report handled before this point.
fn failed<D: Driver>(err: Error) -> ApiError {
    if D::PG {
        err.into()
    } else {
        ApiError::internal(err.to_string())
    }
}

fn timestamp(row: &SqlRow<'_>, n: usize) -> Result<Option<String>, Error> {
    match row {
        #[cfg(feature = "postgres")]
        SqlRow::Postgres(row) => row
            .try_get::<_, Option<SystemTime>>(n)
            .map(|value| value.map(format_rfc3339))
            .map_err(|err| crate::orm::postgres::failure("read moderation time", &err)),
        #[cfg(feature = "sqlite")]
        SqlRow::Sqlite(_) => row.get(n),
    }
}

fn required_time(row: &SqlRow<'_>, n: usize) -> Result<String, Error> {
    timestamp(row, n)?.ok_or_else(|| Error::Database("missing moderation timestamp".into()))
}

pub(super) struct Table<S> {
    name: String,
    layout: OnceCell<Layout>,
    statements: OnceLock<S>,
    insert: OnceLock<String>,
}

impl<S> Table<S> {
    pub(super) fn new(name: String) -> Self {
        Self {
            name,
            layout: OnceCell::new(),
            statements: OnceLock::new(),
            insert: OnceLock::new(),
        }
    }

    async fn describe<D: Driver>(&self, conn: &D) -> Result<&Layout, ApiError> {
        self.layout
            .get_or_try_init(|| async {
                let (sql, table) = if D::PG {
                    (
                        "SELECT attname::text, format_type(atttypid, -1) FROM pg_attribute \
                  WHERE attrelid = to_regclass($1::text) AND attnum > 0 AND NOT attisdropped",
                        quote_ident(&self.name),
                    )
                } else {
                    (
                        "SELECT name, type FROM pragma_table_info(?1)",
                        self.name.clone(),
                    )
                };
                let columns = conn
                    .query(sql, &[SqlValue::Text(Some(table))], |row| {
                        Ok((row.get(0)?, row.get(1)?))
                    })
                    .await
                    .map_err(failed::<D>)?;
                // Both catalogs return an empty set for a missing table. Never
                // cache that as an unscoped table on a transient lookup miss.
                if columns.is_empty() {
                    return Err(ApiError::internal(format!(
                        "no columns found for moderation table {}",
                        self.name
                    )));
                }
                Ok(Layout {
                    columns: columns.into_iter().collect(),
                    pg: D::PG,
                })
            })
            .await
    }

    async fn bind<'a, D: Driver>(
        &'a self,
        conn: &D,
        tenant: Option<&'a TenantContext>,
    ) -> Result<Bound<'a, S>, ApiError> {
        let layout = self.describe(conn).await?;
        let tenant = if layout.scoped() {
            Some(
                tenant
                    .ok_or_else(|| {
                        Error::NoTenant(format!("tenant context is required for {}", self.name))
                    })?
                    .tenant_id(),
            )
        } else {
            None
        };
        Ok(Bound {
            table: self,
            layout,
            tenant,
        })
    }
}

struct Bound<'a, S> {
    table: &'a Table<S>,
    layout: &'a Layout,
    tenant: Option<&'a str>,
}

impl<S> Bound<'_, S> {
    fn args(&self, mut values: Vec<SqlValue>) -> Vec<SqlValue> {
        values.extend(self.tenant.map(text));
        values
    }

    async fn insert<D: Driver>(&self, conn: &D, cells: Vec<Cell>) -> Result<(), Error> {
        let sql = self
            .table
            .insert
            .get_or_init(|| self.layout.insert(&self.table.name, &cells));
        let args = self.args(
            cells
                .into_iter()
                .map(|Cell(_, _, value)| SqlValue::Text(value))
                .collect(),
        );
        conn.execute(sql, &args).await?;
        Ok(())
    }
}

pub(super) type RestrictionTable = Table<Restrictions>;

impl Bound<'_, Restrictions> {
    fn statements(&self) -> &Restrictions {
        self.table
            .statements
            .get_or_init(|| Restrictions::new(&self.table.name, self.layout))
    }

    async fn active<D: Driver>(
        &self,
        conn: &D,
        subjects: &[String],
        scope: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        let args = self.args(vec![
            list(stored_forms(subjects)),
            text(scope),
            text(&format_rfc3339(now)),
        ]);
        let mut rows = conn
            .query(&self.statements().active, &args, |row| {
                let kind: String = row.get(2)?;
                Ok(ActiveRestriction {
                    id: row.get(0)?,
                    principal_id: row.get(1)?,
                    kind: RestrictionKind::parse(&kind).unwrap_or(RestrictionKind::Ban),
                    sanitized_reason: row.get(3)?,
                    starts_at: required_time(row, 4)?,
                    expires_at: timestamp(row, 5)?,
                })
            })
            .await
            .map_err(|err| ApiError::internal(format!("read active restriction: {err}")))?;
        Ok(rows.pop())
    }
}

#[cfg(feature = "postgres")]
async fn connect(pool: &deadpool_postgres::Pool) -> Result<StoreClient, ApiError> {
    pool.get()
        .await
        .map(StoreClient::Postgres)
        .map_err(|err| ApiError::service_unavailable(format!("the database is unreachable: {err}")))
}

#[cfg(feature = "postgres")]
pub(super) async fn postgres_active(
    pool: &deadpool_postgres::Pool,
    table: &RestrictionTable,
    tenant: Option<&TenantContext>,
    subjects: &[String],
    scope: &str,
    now: SystemTime,
) -> Result<Option<ActiveRestriction>, ApiError> {
    if subjects.is_empty() {
        return Ok(None);
    }
    let client = connect(pool).await?;
    let db = client.db();
    if tenant.is_none() && table.describe(&db).await?.scoped() {
        return Ok(None);
    }
    table
        .bind(&db, tenant)
        .await?
        .active(&db, subjects, scope, now)
        .await
}

#[cfg(feature = "sqlite")]
pub(super) fn sqlite_active(
    conn: &rusqlite::Connection,
    table: &RestrictionTable,
    tenant: Option<&TenantContext>,
    subjects: &[String],
    scope: &str,
    now: SystemTime,
) -> Result<Option<ActiveRestriction>, ApiError> {
    crate::block_on(async {
        if tenant.is_none() && table.describe(conn).await?.scoped() {
            return Ok(None);
        }
        table
            .bind(conn, tenant)
            .await?
            .active(conn, subjects, scope, now)
            .await
    })
}

#[cfg(feature = "sqlite")]
pub(super) type Connection = Arc<std::sync::Mutex<rusqlite::Connection>>;

/// The public SQLite options accept an existing connection, including an
/// in-memory one. Keep its lock and the complete transaction on one worker.
/// A host polling its own futures needs no Tokio runtime.
#[cfg(feature = "sqlite")]
pub(super) async fn on_connection<T: Send + 'static>(
    connection: &Connection,
    work: impl FnOnce(&mut rusqlite::Connection) -> Result<T, ApiError> + Send + 'static,
) -> Result<T, ApiError> {
    let connection = Arc::clone(connection);
    let run = move || {
        let mut guard = connection
            .lock()
            .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))?;
        work(&mut guard)
    };
    if tokio::runtime::Handle::try_current().is_err() {
        return run();
    }
    tokio::task::spawn_blocking(run).await.map_err(|err| {
        ApiError::internal(format!("moderation sqlite work did not finish: {err}"))
    })?
}

pub(super) enum Backend {
    #[cfg(feature = "postgres")]
    Postgres(deadpool_postgres::Pool),
    #[cfg(feature = "sqlite")]
    Sqlite(Connection),
}

struct Schema {
    reports: Table<Reports>,
    restrictions: Arc<RestrictionTable>,
    audit: Table<()>,
    escalations: Option<Table<()>>,
    targets: BTreeMap<String, Table<Target>>,
    host: Host,
}

pub(super) struct Service {
    backend: Backend,
    schema: Arc<Schema>,
    read_target: Option<ReadTargetFn>,
}

struct Session<'a, D> {
    conn: &'a D,
    schema: &'a Schema,
    tenant: Option<&'a TenantContext>,
}

/// A database-only phase. Callbacks that can call back into the service's
/// own pool always run before taking a connection or after returning it.
trait Operation: Send + 'static {
    type Output: Send + 'static;
    #[cfg(feature = "sqlite")]
    const IMMEDIATE: bool = false;
    async fn run(self, session: Session<'_, impl Driver>) -> Result<Self::Output, ApiError>;
}

impl Service {
    pub(super) fn new(
        backend: Backend,
        reports: String,
        restrictions: Arc<RestrictionTable>,
        audit: String,
        escalations: Option<String>,
        host: Host,
        read_target: Option<ReadTargetFn>,
    ) -> Self {
        let targets = host
            .targets
            .iter()
            .map(|(name, target)| (name.clone(), Table::new(target.sql_table.clone())))
            .collect();
        Self {
            backend,
            read_target,
            schema: Arc::new(Schema {
                reports: Table::new(reports),
                restrictions,
                audit: Table::new(audit),
                escalations: escalations.map(Table::new),
                targets,
                host,
            }),
        }
    }

    async fn run<O: Operation>(&self, op: O) -> Result<O::Output, ApiError> {
        let tenant = current_tenant();
        let schema = Arc::clone(&self.schema);
        match &self.backend {
            #[cfg(feature = "postgres")]
            Backend::Postgres(pool) => {
                let mut client = connect(pool).await?;
                let tx = match &tenant {
                    Some(tenant) => client.transaction_in_tenant(tenant).await?,
                    None => client.transaction().await?,
                };
                let value = op
                    .run(Session {
                        conn: &tx.db(),
                        schema: &schema,
                        tenant: tenant.as_ref(),
                    })
                    .await?;
                tx.commit().await?;
                Ok(value)
            }
            #[cfg(feature = "sqlite")]
            Backend::Sqlite(connection) => {
                on_connection(connection, move |conn| {
                    // The SQLite driver answers every operation synchronously.
                    // Do not move the mutex guard or its transaction across tasks.
                    let run = |conn: &rusqlite::Connection| {
                        crate::block_on(op.run(Session {
                            conn,
                            schema: &schema,
                            tenant: tenant.as_ref(),
                        }))
                    };
                    if !O::IMMEDIATE {
                        return run(conn);
                    }
                    let tx = conn
                        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
                        .map_err(|err| ApiError::internal(format!("begin moderation tx: {err}")))?;
                    let value = run(&tx)?;
                    tx.commit().map_err(|err| {
                        ApiError::internal(format!("commit moderation tx: {err}"))
                    })?;
                    Ok(value)
                })
                .await
            }
        }
    }

    pub(super) async fn report(
        &self,
        actor: &Principal,
        input: ReportInput,
    ) -> Result<ReportReceipt, ApiError> {
        self.schema.host.reported(&input)?;
        let hosted = match &self.read_target {
            Some(read) => Some(
                read(actor, &input.target_type, &input.target_id)
                    .await?
                    .ok_or_else(|| ApiError::not_found("Target not found"))?,
            ),
            None => None,
        };
        self.run(Report {
            actor: actor.clone(),
            input,
            hosted,
            now: (self.schema.host.clock)(),
        })
        .await
    }

    pub(super) async fn queue(
        &self,
        actor: &Principal,
        query: QueueQuery,
    ) -> Result<Page<QueueItem>, ApiError> {
        let target = self.schema.host.queued(actor, &query)?.map(str::to_owned);
        self.run(Queue {
            query,
            target,
            now: (self.schema.host.clock)(),
        })
        .await
    }

    pub(super) async fn act(
        &self,
        actor: &Principal,
        input: ActInput,
    ) -> Result<ActResult, ApiError> {
        let host = &self.schema.host;
        let target = host.target(&input.target_type)?;
        validate_action_input(
            actor,
            target,
            &input,
            self.schema
                .escalations
                .as_ref()
                .map(|table| table.name.as_str()),
        )?;
        let (snapshot, author) = self.run(ReadTarget(input.clone())).await?;
        host.restrictable(actor, target, &input, author.as_deref())
            .await?;
        let decision = Decision::new(&input, (host.clock)())?;
        let (input, decision, author, resolved) = self
            .run(Enforce {
                actor: actor.clone(),
                input,
                decision,
                author,
                snapshot,
            })
            .await?;
        Ok(host
            .decided(input, decision, author.as_deref(), resolved)
            .await)
    }
}

fn target_row(row: &SqlRow<'_>) -> Result<String, Error> {
    match row {
        // Keep the original JSON text, including full-precision numerics,
        // for escalation snapshots.
        #[cfg(feature = "postgres")]
        SqlRow::Postgres(_) => row.get(0),
        #[cfg(feature = "sqlite")]
        SqlRow::Sqlite(row) => {
            use rusqlite::types::Value as Cell;
            let mut out = Map::new();
            for (i, column) in row.as_ref().column_names().into_iter().enumerate() {
                let value = match row
                    .get::<_, Cell>(i)
                    .map_err(|err| crate::orm::sqlite::failure("read moderation target", &err))?
                {
                    Cell::Integer(n) => Value::from(n),
                    Cell::Real(n) => Value::from(n),
                    Cell::Text(s) => Value::from(s),
                    Cell::Null | Cell::Blob(_) => Value::Null,
                };
                out.insert(column.to_owned(), value);
            }
            Ok(Value::Object(out).to_string())
        }
    }
}

impl Bound<'_, Target> {
    fn plan(&self, target: &TargetConfig) -> &Target {
        self.table
            .statements
            .get_or_init(|| Target::new(target, self.layout))
    }

    fn key(&self, target: &TargetConfig, id: &str) -> Option<Vec<SqlValue>> {
        let plan = self.plan(target);
        if !self.layout.pg {
            return Some(vec![list(stored_forms(&[id])), text(id)]);
        }
        if plan.uuid_key {
            return parse_uuid(id).map(|id| vec![text(&id.hyphenated().to_string())]);
        }
        Some(vec![text(id)])
    }

    async fn row<D: Driver>(
        &self,
        conn: &D,
        target: &TargetConfig,
        id: &str,
    ) -> Result<Option<String>, ApiError> {
        let Some(values) = self.key(target, id) else {
            return Ok(None);
        };
        let mut rows = conn
            .query(&self.plan(target).row, &self.args(values), target_row)
            .await
            .map_err(failed::<D>)?;
        Ok(rows.pop())
    }

    fn author(&self, target: &TargetConfig, row: &Map<String, Value>) -> Option<String> {
        let author = extract_author_id(row, target)?;
        let uuid = parse_uuid(&author).filter(|_| self.plan(target).uuid_author);
        Some(uuid.map_or(author, |id| id.hyphenated().to_string()))
    }

    fn reported(&self, target: &TargetConfig, input: &ActInput) -> Vec<SqlValue> {
        let forms = if self.layout.pg && !self.plan(target).uuid_key {
            vec![input.target_id.clone()]
        } else {
            stored_forms(&[&input.target_id])
        };
        vec![
            text(&input.scope_id),
            text(&input.target_type),
            list(forms),
            list(stored_forms(&input.report_ids)),
        ]
    }
}

impl Bound<'_, Reports> {
    fn plan(&self) -> &Reports {
        self.table
            .statements
            .get_or_init(|| Reports::new(&self.table.name, self.layout))
    }
}

impl<D: Driver> Session<'_, D> {
    fn failed(&self, err: Error) -> ApiError {
        failed::<D>(err)
    }
    async fn target(&self, name: &str) -> Result<(&TargetConfig, Bound<'_, Target>), ApiError> {
        let target = self.schema.host.target(name)?;
        let table = self.schema.targets[name]
            .bind(self.conn, self.tenant)
            .await?;
        Ok((target, table))
    }

    async fn reports(&self) -> Result<Bound<'_, Reports>, ApiError> {
        self.schema.reports.bind(self.conn, self.tenant).await
    }
}

fn by_column(row: &str) -> Result<Map<String, Value>, ApiError> {
    serde_json::from_str(row)
        .map_err(|err| ApiError::internal(format!("read moderation target: {err}")))
}

struct Report {
    actor: Principal,
    input: ReportInput,
    hosted: Option<Map<String, Value>>,
    now: SystemTime,
}

impl Operation for Report {
    type Output = ReportReceipt;
    async fn run(self, session: Session<'_, impl Driver>) -> Result<Self::Output, ApiError> {
        let (target, table) = session.target(&self.input.target_type).await?;
        let mut author = self
            .hosted
            .as_ref()
            .and_then(|row| table.author(target, row));
        if author.is_none() {
            let row = table
                .row(session.conn, target, &self.input.target_id)
                .await?;
            if let Some(row) = row {
                author = table.author(target, &by_column(&row)?);
            } else if self.hosted.is_none() {
                return Err(ApiError::not_found("Target not found"));
            }
        }
        let report_id = uuid::Uuid::new_v4().to_string();
        let now = format_rfc3339(self.now);
        let row = report_row(&self.actor, &self.input, &report_id, author, &now);
        let report = session.reports().await?;
        match report.insert(session.conn, row).await {
            Err(Error::Constraint(refused)) if refused.kind == ConstraintKind::Unique => {
                return Err(duplicate_report(
                    "You already have an open report on this item",
                ))
            }
            Err(err) => return Err(session.failed(err)),
            Ok(()) => {}
        }
        Ok(ReportReceipt {
            report_id,
            status: "open".to_owned(),
        })
    }
}

struct Queue {
    now: SystemTime,
    query: QueueQuery,
    target: Option<String>,
}

impl Operation for Queue {
    type Output = Page<QueueItem>;
    async fn run(self, session: Session<'_, impl Driver>) -> Result<Self::Output, ApiError> {
        let reports = session.reports().await?;
        let args = reports.args(vec![
            text(&self.query.scope_id),
            SqlValue::Text(self.target),
        ]);
        let rows = session
            .conn
            .query(&reports.plan().queue, &args, |row| {
                Ok(OpenReport {
                    target_type: row.get(0)?,
                    target_id: row.get(1)?,
                    target_author_id: row.get(2)?,
                    report: QueueReport {
                        id: row.get(3)?,
                        reporter_id: row.get(4)?,
                        reason: row.get(5)?,
                        note: row.get(6)?,
                        created_at: required_time(row, 7)?,
                    },
                })
            })
            .await
            .map_err(|err| session.failed(err))?;
        let mut page = queue_page(rows, &self.query)?;
        // Postgres checks the restriction table's tenant even on an empty
        // page. SQLite consults it only when there is an author to read.
        if !reports.layout.pg
            && page
                .items
                .iter()
                .all(|item| item.target_author_id.is_none())
        {
            return Ok(page);
        }
        let table = session
            .schema
            .restrictions
            .bind(session.conn, session.tenant)
            .await?;
        let scope = &self.query.scope_id;
        let now = self.now;
        for item in &mut page.items {
            let Some(author) = item.target_author_id.as_ref() else {
                continue;
            };
            let authors = std::slice::from_ref(author);
            let args = table.args(vec![list(stored_forms(authors)), text(scope)]);
            let history = &mut item.author_history;
            history.prior_restrictions_count = session
                .conn
                .query(&table.statements().count, &args, |row| row.get::<i64>(0))
                .await
                .map_err(|err| session.failed(err))?
                .pop()
                .unwrap_or(0);
            if let Some(active) = table.active(session.conn, authors, scope, now).await? {
                history.active_restriction_kind = Some(active.kind);
                history.active_restriction_expires_at = active.expires_at;
            }
        }
        Ok(page)
    }
}

struct ReadTarget(ActInput);

impl Operation for ReadTarget {
    type Output = (Option<String>, Option<String>);
    async fn run(self, session: Session<'_, impl Driver>) -> Result<Self::Output, ApiError> {
        let input = &self.0;
        let (target, table) = session.target(&input.target_type).await?;
        let row = table.row(session.conn, target, &input.target_id).await?;
        let mut author = match &row {
            Some(row) => table.author(target, &by_column(row)?),
            None => None,
        };
        if author.is_none() && restricts(&input.action) {
            let reports = session.reports().await?;
            let args = reports.args(table.reported(target, input));
            author = session
                .conn
                .query(&reports.plan().author, &args, |row| row.get(0))
                .await
                .map_err(|err| session.failed(err))?
                .pop();
        }
        Ok((row, author))
    }
}

struct Enforce {
    actor: Principal,
    input: ActInput,
    decision: Decision,
    author: Option<String>,
    snapshot: Option<String>,
}

impl Operation for Enforce {
    type Output = (ActInput, Decision, Option<String>, Resolved);
    #[cfg(feature = "sqlite")]
    const IMMEDIATE: bool = true;
    async fn run(self, session: Session<'_, impl Driver>) -> Result<Self::Output, ApiError> {
        let Self {
            actor,
            input,
            decision,
            author,
            snapshot,
        } = self;
        let (target, table) = session.target(&input.target_type).await?;
        let reports = session.reports().await?;
        let mut args = table.reported(target, &input);
        args.extend([
            text(decision.status),
            text(&decision.now_iso),
            text(&actor.subject),
        ]);
        // Claim the still-open reports with UPDATE RETURNING under the
        // transaction. Concurrent decisions cannot claim the same report.
        let mut rows = session
            .conn
            .query(&reports.plan().resolve, &reports.args(args), |row| {
                Ok((
                    row.get::<String>(0)?,
                    row.get::<String>(1)?,
                    required_time(row, 2)?,
                ))
            })
            .await
            .map_err(|err| session.failed(err))?;
        if !reports.layout.pg {
            rows.sort_by(|a, b| (&a.2, &a.0).cmp(&(&b.2, &b.0)));
        }
        let mut resolved = Resolved::default();
        for (id, reporter, _) in rows {
            resolved.add(id, reporter);
        }
        let conn = session.conn;
        match (input.action.as_str(), &session.schema.escalations) {
            ("remove", _) => {
                if let Some(key) = table.key(target, &input.target_id) {
                    let mut args = vec![
                        text(&decision.now_iso),
                        text(&input.sanitized_reason),
                        text(&actor.subject),
                    ];
                    args.extend(key);
                    conn.execute(&table.plan(target).remove, &table.args(args))
                        .await
                        .map_err(|err| session.failed(err))?;
                }
            }
            ("timeout" | "ban", _) => {
                let row = decision.restriction_row(&actor, &input, author.as_deref());
                session
                    .schema
                    .restrictions
                    .bind(conn, session.tenant)
                    .await?
                    .insert(conn, row)
                    .await
                    .map_err(|err| session.failed(err))?;
            }
            ("escalate", Some(queue)) => {
                let row = decision.escalation_row(
                    &actor,
                    &input,
                    &resolved,
                    snapshot.unwrap_or_else(|| "{}".to_owned()),
                );
                queue
                    .bind(conn, session.tenant)
                    .await?
                    .insert(conn, row)
                    .await
                    .map_err(|err| session.failed(err))?;
            }
            _ => {}
        }
        let audit = decision.audit_row(&actor, &input, author.as_deref(), &resolved);
        session
            .schema
            .audit
            .bind(conn, session.tenant)
            .await?
            .insert(conn, audit)
            .await
            .map_err(|err| session.failed(err))?;
        Ok((input, decision, author, resolved))
    }
}
