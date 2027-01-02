//! The repositories on Postgres (D116): asynchronous, over a
//! tokio-postgres client its caller holds, the statements the Go ORM and
//! the TypeScript repositories run (D79).
//!
//! The client is a deadpool connection of the server's pool or a
//! transaction on one, whose statements are prepared once a connection. A write
//! that takes more than one statement, an upsert that reads back a row it
//! left as it was and a write of a table that composes behaviors, runs in
//! the caller's transaction, so its statements see one state.
//!
//! A value crosses as the queue client's do (D65): each parameter as text,
//! which Postgres reads by the type it gives the parameter, and each
//! column back by its type, a UUID in base62 and a `NUMERIC` as its text.

use std::future::Future;
use std::marker::PhantomData;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

use async_trait::async_trait;
use deadpool_postgres::GenericClient;
use serde::de::DeserializeOwned;
use serde::Serialize;
use serde_json::Value;
use tokio_postgres::error::SqlState;
use tokio_postgres::types::{FromSql, ToSql, Type};
use tokio_postgres::Row;

use super::plan::{Plan, Statement};
use super::routes::{self, Routes, TableOperation, TableOutcome, TableRequest};
use super::run::{Client, Runner};
use super::{
    row, values, wire, AccessCaller, AudienceNeed, Bound, Caller, Column, Constraint,
    ConstraintKind, CoreCreate, CoreDeadline, CoreDelete, CoreOperation, CoreRead, CoreRestore,
    CoreTableOperation, CoreUpdate, CreateOptions, CreatedKeys, DeadlineClaim, DeadlineRun,
    Definition, Dialect, Error, FieldKeys, FindOptions, Found, PageOptions, RowPage, Session,
    Table, UpsertManyOptions, UpsertOptions, Upserted, Values, WriteOptions,
};
use crate::auth::Principal;
use crate::batch::{ended, run_on_pool, Batch, BatchResult, BatchRows};
use crate::error::{chain, ApiError};
use crate::queue::codec::{numeric, param_text, Column as Cell, Text};
use crate::sql_text::{BYPASS_TENANT, SET_TENANT};
use crate::tenancy::TenantContext;
use crate::uuid62::{parse_uuid, uuid_to_base62};

// The Postgres clients the repositories run on, for a types crate's `orm`
// module and its callers to name without a version of their own.
pub use deadpool_postgres;
pub use tokio_postgres;

/// What a behavior's command answers with, once its work is done.
pub type CoreFuture<'a, T> = Pin<Box<dyn Future<Output = Result<T, Error>> + Send + 'a>>;

/// What runs a table's behaviors on a Postgres client (D103): the
/// behaviors' core, through its adapter's `postgres` module, which a
/// generated types crate binds (its `orm::postgres::Rules`) for a client
/// that says whether it is a transaction ([`CoreClient`]). Each runs in
/// the caller's transaction, writes the row with the columns the command
/// carries ([`core_columns`]), and answers the core's refusal as
/// [`Error::Refused`].
pub trait Rules<C>: Send + Sync {
    /// Creates a row, and answers its key in its wire form.
    fn create<'a>(&'a self, client: &'a C, create: CoreCreate<'a>) -> CoreFuture<'a, String>;
    /// Updates the live row a command names.
    fn update<'a>(&'a self, client: &'a C, update: CoreUpdate<'a>) -> CoreFuture<'a, ()>;
    /// Deletes the live row a command names, or stamps it deleted.
    fn delete<'a>(&'a self, client: &'a C, delete: CoreDelete<'a>) -> CoreFuture<'a, ()>;
    /// Restores the soft-deleted row a command names (#1360). Rules written
    /// before they could restore one refuse it.
    fn restore<'a>(&'a self, client: &'a C, restore: CoreRestore<'a>) -> CoreFuture<'a, ()> {
        let _ = client;
        let refused = super::no_restores(&restore);
        Box::pin(async move { Err(refused) })
    }
    /// Runs an operation of one of the table's behaviors on the live row
    /// a command names, and answers its result.
    fn operation<'a>(
        &'a self,
        client: &'a C,
        operation: CoreOperation<'a>,
    ) -> CoreFuture<'a, Value>;
    /// Runs an operation of one of the table's behaviors on the table as a
    /// whole (D104), and answers its result. Rules written before they
    /// could run one refuse it.
    fn table_operation<'a>(
        &'a self,
        client: &'a C,
        operation: CoreTableOperation<'a>,
    ) -> CoreFuture<'a, Value> {
        let _ = client;
        let refused = super::no_table_operations(&operation);
        Box::pin(async move { Err(refused) })
    }
    /// Reads the live row a read names through the core as its caller
    /// (#713), and answers the use's fields it computes through its reads.
    /// Rules written before they could read one refuse it.
    fn read<'a>(&'a self, client: &'a C, read: CoreRead<'a>) -> CoreFuture<'a, Value> {
        let _ = client;
        let refused = super::no_reads(&read);
        Box::pin(async move { Err(refused) })
    }
    /// Runs a due deadline of a row through the core (D103, #622). Rules
    /// written before they could run one refuse it.
    fn deadline<'a>(
        &'a self,
        client: &'a C,
        deadline: CoreDeadline<'a>,
    ) -> CoreFuture<'a, DeadlineRun> {
        let _ = client;
        let refused = super::no_deadlines(&deadline);
        Box::pin(async move { Err(refused) })
    }
}

/// A client a behavior's command may run on (D103): either client the
/// repositories take, which says whether it is a transaction. The core's
/// adapter applies a change set in a savepoint, so a command runs in a
/// transaction its caller opened.
pub trait CoreClient: GenericClient + Sync {
    /// The transaction the client is, or none for a connection outside
    /// one.
    fn as_transaction(&self) -> Option<&tokio_postgres::Transaction<'_>>;
}

impl CoreClient for deadpool_postgres::Transaction<'_> {
    fn as_transaction(&self) -> Option<&tokio_postgres::Transaction<'_>> {
        Some(&**self)
    }
}

impl CoreClient for deadpool_postgres::Client {
    fn as_transaction(&self) -> Option<&tokio_postgres::Transaction<'_>> {
        None
    }
}

/// The transaction a command through the core of `table`'s behaviors runs
/// in, or the refusal of a client that is none.
pub fn core_transaction<'c, C: CoreClient>(
    client: &'c C,
    table: &Table,
) -> Result<&'c tokio_postgres::Transaction<'c>, Error> {
    client.as_transaction().ok_or_else(|| {
        Error::Invalid(format!(
            "a write of {}, which composes behaviors (D103), runs in a transaction, since the core applies its change set in a savepoint: open the repositories over one",
            table.name
        ))
    })
}

/// The columns a command through the behaviors' core writes of its own
/// row (D103), as the core's adapter binds them on Postgres: each value
/// the text the repository's own statement would bind for its column's
/// type, which a statement over the columns is prepared to read, once a
/// connection, and NULL null.
pub async fn core_columns<C: GenericClient + Sync>(
    client: &C,
    table: &Table,
    columns: &[(String, Option<Bound>)],
) -> Result<Values, Error> {
    let mut out = Values::new();
    if columns.is_empty() {
        return Ok(out);
    }
    let quoted = |column: &String| {
        if let Some(candidate) = table
            .columns
            .iter()
            .find(|candidate| candidate.unquoted() == column)
        {
            return Ok(candidate.column.clone());
        }
        if table.tenant_scoped && column == table.tenant_column_name() {
            return Ok(crate::sql_text::quote_identifier(column));
        }
        Err(Error::Definition(format!(
            "{} has no column {column}",
            table.name
        )))
    };
    let names = columns
        .iter()
        .map(|(column, _)| quoted(column))
        .collect::<Result<Vec<_>, _>>()?;
    let sql = format!("SELECT {} FROM {}", names.join(", "), table.table);
    let prepared = client
        .prepare_cached(&sql)
        .await
        .map_err(|err| failure(&format!("{}: {sql}", table.name), &err))?;
    for ((column, bound), read) in columns.iter().zip(prepared.columns()) {
        let value = match bound {
            None => Value::Null,
            Some(bound) => param_text(&bound.value, read.type_(), bound.marks.json)
                .map_err(|err| Error::Invalid(format!("{}: {column}: {err}", table.name)))?
                .map_or(Value::Null, Value::String),
        };
        out.insert(column.clone(), value);
    }
    Ok(out)
}

/// Name a tenant to row-level security for the rest of the transaction.
/// An absent tenant leaves the current scope alone. Bypass is explicit.
pub(crate) async fn enter_tenant<C: GenericClient + Sync>(
    client: &C,
    tenant: Option<&str>,
) -> Result<(), tokio_postgres::Error> {
    if let Some(tenant) = tenant {
        client.execute(SET_TENANT, &[&tenant]).await?;
    }
    Ok(())
}

/// Allow a system transaction to reach all tenants.
pub(crate) async fn bypass_tenant<C: GenericClient + Sync>(
    client: &C,
) -> Result<(), tokio_postgres::Error> {
    client.execute(BYPASS_TENANT, &[]).await?;
    Ok(())
}

/// Apply both settings together when temporarily entering a tenant in a
/// transaction that might already have bypassed row-level security.
pub(crate) async fn set_tenant_scope<C: GenericClient + Sync>(
    client: &C,
    tenant: &str,
    bypass: &str,
) -> Result<(), tokio_postgres::Error> {
    client.execute(
        "SELECT set_config('app.tenant_id', $1, true), set_config('app.tenant_bypass', $2, true)",
        &[&tenant, &bypass],
    ).await?;
    Ok(())
}

/// Applies transaction-local Postgres RLS tenant settings (`SET LOCAL`) for
/// `session` (#923):
/// - If `session.tenant` is `Some(tc)`: sets `app.tenant_id` to `tc.tenant_id()`.
/// - Else if `session.system_bypass` is true: sets `app.tenant_bypass` to `'on'`.
/// - Otherwise: no-op.
pub async fn apply_tenant_local<C: GenericClient + Sync>(
    client: &C,
    session: &Session<'_>,
) -> Result<(), Error> {
    if let Some(tc) = &session.tenant {
        session.traced(SET_TENANT);
        enter_tenant(client, Some(tc.tenant_id()))
            .await
            .map_err(|err| failure(SET_TENANT, &err))?;
    } else if session.system_bypass {
        session.traced(BYPASS_TENANT);
        bypass_tenant(client)
            .await
            .map_err(|err| failure(BYPASS_TENANT, &err))?;
    }
    Ok(())
}

/// The tenant a read made for a request sets (#923), in a transaction of
/// its own ([`begin_in_tenant`]): `tenant`, where the database holds a
/// tenant's tables; none where it holds none, whose reads need neither.
pub(crate) fn tenant_to_set<'t>(
    definition: &Definition,
    tenant: Option<&'t TenantContext>,
) -> Option<&'t TenantContext> {
    tenant.filter(|_| definition.tables.iter().any(|table| table.tenant_scoped))
}

/// Opens a transaction that names `tenant` to row-level security (#923),
/// which holds its statements to the tenant's rows: the setting lasts no
/// longer than a transaction, so on a client outside one it is lost.
pub(crate) async fn begin_in_tenant<'c>(
    client: &'c mut deadpool_postgres::Client,
    tenant: &TenantContext,
) -> Result<deadpool_postgres::Transaction<'c>, Error> {
    let tx = client
        .transaction()
        .await
        .map_err(|err| failure("BEGIN", &err))?;
    apply_tenant_local(&tx, &Session::default().with_tenant(tenant.clone())).await?;
    Ok(tx)
}

/// Commits a transaction [`begin_in_tenant`] opened.
pub(crate) async fn commit(tx: deadpool_postgres::Transaction<'_>) -> Result<(), Error> {
    tx.commit().await.map_err(|err| failure("COMMIT", &err))
}

/// The repositories of a database on a Postgres client, acting as a user
/// or as no one.
pub struct Repositories<'a, C> {
    client: &'a C,
    definition: &'a Definition,
    session: Session<'a>,
    rules: Option<&'a dyn Rules<C>>,
}

impl<'a, C: GenericClient + Sync> Repositories<'a, C> {
    /// The repositories of `definition`'s tables over `client`, the
    /// caller's: a connection of its pool, or a transaction on one. They
    /// act as no one until [`Repositories::acting`] names a user.
    pub fn new(client: &'a C, definition: &'a Definition) -> Result<Self, Error> {
        if definition.dialect != Dialect::Postgres {
            return Err(Error::Definition(format!(
                "the ORM's definition is {}'s, and the client is Postgres's",
                definition.dialect
            )));
        }
        Ok(Self {
            client,
            definition,
            session: Session::default(),
            rules: None,
        })
    }

    /// The repositories acting as `user`, whose id a create, an update and
    /// a delete stamp (D87); `None` acts as no one.
    #[must_use]
    pub fn acting(mut self, user: Option<String>) -> Self {
        self.session.user = user;
        self
    }

    /// The repositories acting as the database's system actor (D87),
    /// which reads every row (D156) and enables `app.tenant_bypass` (#923).
    #[must_use]
    pub fn as_system(mut self) -> Self {
        self.session.user = Some(self.definition.system_actor_id().to_owned());
        self.session.access = None;
        self.session.system_bypass = true;
        self
    }

    /// The repositories acting as the system actor in `tenant`'s rows alone
    /// (#923), as what runs for a request reads. With no tenant they refuse
    /// a tenant's table ([`Error::NoTenant`]), where
    /// [`Repositories::as_system`] bypasses row-level security, which would
    /// answer one tenant's rows to another.
    #[must_use]
    pub(crate) fn system_in(self, tenant: Option<&TenantContext>) -> Self {
        let mut system = self.as_system();
        system.session.system_bypass = false;
        system.session.tenant = tenant.cloned();
        system
    }

    /// Scopes the repositories to `tenant` for `@tenantScoped` tables and
    /// Postgres `SET LOCAL app.tenant_id` (#923).
    #[must_use]
    pub fn with_tenant(mut self, tenant: TenantContext) -> Self {
        self.session.tenant = Some(tenant);
        self
    }

    /// The repositories keeping every read and write to what `caller` sees
    /// (D156): an `@audience` table's rows whose audience holds it, and for
    /// a party or an agent run the rows its grants reach. A table
    /// operation's repositories keep to the route's caller; a hand-written
    /// implementation opens its own with `AccessCaller::of(ctx.principal)`.
    #[must_use]
    pub fn with_access(mut self, caller: AccessCaller) -> Self {
        self.session.access = Some(caller);
        self
    }

    /// The repositories with the session's settings: who a behavior's
    /// command runs as, the keys of the encrypted fields and a clock.
    #[must_use]
    pub fn with_session(mut self, session: Session<'a>) -> Self {
        self.session = session;
        self
    }

    /// The repositories telling `trace` each statement's text as it runs.
    #[must_use]
    pub fn with_trace(mut self, trace: &'a (dyn Fn(&str) + Sync)) -> Self {
        self.session.trace = Some(trace);
        self
    }

    /// The repositories with the keys of the database's `Encrypted<T>`
    /// fields (D85).
    #[must_use]
    pub fn with_keys(mut self, keys: &'a dyn FieldKeys) -> Self {
        self.session.keys = Some(keys);
        self
    }

    /// The repositories with what runs the behaviors of the tables that
    /// compose them (D103).
    #[must_use]
    pub fn with_rules(mut self, rules: &'a dyn Rules<C>) -> Self {
        self.rules = Some(rules);
        self
    }

    /// The repositories running each behavior's command as `caller`, whose
    /// permissions the core's guards read (D103); the acting user, holding
    /// none, unless set.
    #[must_use]
    pub fn with_caller(mut self, caller: Caller) -> Self {
        self.session.caller = Some(caller);
        self
    }

    /// The client the repositories run on.
    pub fn client(&self) -> &'a C {
        self.client
    }

    /// The definition of the database the repositories serve.
    pub fn definition(&self) -> &'a Definition {
        self.definition
    }

    /// The session the repositories act in.
    pub fn session(&self) -> &Session<'a> {
        &self.session
    }

    /// The repository of the table type `name`.
    pub fn table(&self, name: &str) -> Result<Repository<'_, C>, Error> {
        let table = self.definition.table(name)?;
        Ok(Repository {
            client: PostgresClient {
                client: self.client,
                rules: self.rules,
                session: &self.session,
                tenant_local_applied: AtomicBool::new(false),
            },
            plan: Plan::new(self.definition, table, &self.session)?,
            table,
        })
    }

    /// The repository of the table type `name`, its rows, inputs, filters
    /// and keys as their Rust types: what a types crate's `orm` module
    /// names each table's repository as.
    pub fn typed<Row, Create, Update, Filter, Key>(
        &self,
        name: &str,
    ) -> Result<Typed<'_, C, Row, Create, Update, Filter, Key>, Error> {
        Ok(Typed {
            repository: self.table(name)?,
            types: PhantomData,
        })
    }
}

impl<'a, C: CoreClient> Repositories<'a, C> {
    /// The references of the database's rows (D154), as the repositories
    /// read: an [`Error::Invalid`] for a database that keeps none.
    pub fn references(&self) -> Result<super::rowfeatures::References<'_, 'a, C>, Error> {
        super::rowfeatures::References::new(self)
    }

    /// The files of the database's rows (D154), as the repositories read:
    /// an [`Error::Invalid`] for a database that holds none.
    pub fn attachments(&self) -> Result<super::rowfeatures::Attachments<'_, 'a, C>, Error> {
        super::rowfeatures::Attachments::new(self)
    }
}

impl<C: GenericClient + Sync> Repositories<'_, C> {
    /// Runs a table operation (D106) on its table's repository, for the
    /// route's caller, and answers the row's view or a page of views. The
    /// repositories act as whom the caller of this names: a route's
    /// caller, by [`routes::acting`].
    pub async fn table_operation(
        &self,
        operation: &TableOperation,
        principal: Option<&Principal>,
        request: &TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        let repository = self.table(&operation.table)?;
        // A membership is the request's tenant's (#1123).
        let held = super::routes::held_to_tenant(operation, request)?;
        let (operation, request) = match &held {
            Some((operation, request)) => (operation, request),
            None => (operation, request),
        };
        let routes = Routes {
            runner: repository.runner(),
            operation,
            principal,
        };
        routes.serve(request).await
    }
}

/// What runs a table's behaviors in a transaction of a server's pool.
pub type PoolRules = dyn for<'t> Rules<deadpool_postgres::Transaction<'t>>;

/// What a generated router serves its table operations from on Postgres
/// (D106, D116): the server's pool, the database's definition, and what
/// its repositories seal with and run behaviors through.
#[derive(Clone)]
pub struct Tables {
    pool: deadpool_postgres::Pool,
    definition: fn() -> Result<&'static Definition, Error>,
    keys: Option<Arc<dyn FieldKeys>>,
    rules: Option<Arc<PoolRules>>,
    tenant: Option<TenantContext>,
}

impl Tables {
    /// The tables in the database `pool` reaches, of the definition
    /// `definition` answers: a types crate's `orm::postgres_definition`.
    pub fn new(
        pool: deadpool_postgres::Pool,
        definition: fn() -> Result<&'static Definition, Error>,
    ) -> Self {
        Self {
            pool,
            definition,
            keys: None,
            rules: None,
            tenant: None,
        }
    }

    /// Returns a clone of these tables scoped to `tenant` (#923).
    #[must_use]
    pub fn in_tenant(&self, tenant: TenantContext) -> Self {
        let mut cloned = self.clone();
        cloned.tenant = Some(tenant);
        cloned
    }

    /// The tenant the tables are scoped to ([`Tables::in_tenant`]), if any.
    pub(crate) fn tenant(&self) -> Option<&TenantContext> {
        self.tenant.as_ref()
    }

    /// The tables with the keys of the database's `Encrypted<T>` fields.
    #[must_use]
    pub fn with_keys(mut self, keys: Arc<dyn FieldKeys>) -> Self {
        self.keys = Some(keys);
        self
    }

    /// The tables with what runs the behaviors of the tables that compose
    /// them.
    #[must_use]
    pub fn with_rules(mut self, rules: Arc<PoolRules>) -> Self {
        self.rules = Some(rules);
        self
    }

    /// The pool the tables are reached through.
    pub fn pool(&self) -> &deadpool_postgres::Pool {
        &self.pool
    }

    /// The keys of the database's `Encrypted<T>` fields, when given.
    pub fn keys(&self) -> Option<&Arc<dyn FieldKeys>> {
        self.keys.as_ref()
    }

    /// What runs the behaviors of the tables that compose them, when
    /// given: what a write across tables of its own (a reply's action,
    /// D191) opens its repositories with.
    pub fn rules(&self) -> Option<&Arc<PoolRules>> {
        self.rules.as_ref()
    }

    /// The definition of the database's tables.
    pub fn definition(&self) -> Result<&'static Definition, Error> {
        (self.definition)()
    }

    /// Runs `operation` for `principal` in one transaction of the pool,
    /// scoped to `tenant` (#923).
    pub async fn serve_in_tenant(
        &self,
        operation: &TableOperation,
        principal: Option<Principal>,
        tenant: TenantContext,
        mut request: TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        request.tenant = Some(tenant);
        self.serve(operation, principal, request).await
    }

    /// Runs `operation` for `principal` in one transaction of the pool,
    /// which commits when the operation answers and rolls back when it
    /// refuses.
    pub async fn serve(
        &self,
        operation: &TableOperation,
        principal: Option<Principal>,
        request: TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        let unreachable = |err: &dyn std::error::Error| {
            tracing::error!(error = %err, "database unreachable");
            ApiError::service_unavailable("The database is temporarily unavailable")
        };
        let mut client = self.pool.get().await.map_err(|err| unreachable(&err))?;
        let transaction = client
            .transaction()
            .await
            .map_err(|err| unreachable(&err))?;
        let outcome = self
            .serve_on(&transaction, operation, principal.as_ref(), &request)
            .await?;
        transaction.commit().await.map_err(|err| {
            tracing::error!(error = %chain(&err), "transaction commit failed");
            ApiError::internal("An unexpected error occurred")
        })?;
        Ok(outcome)
    }

    /// Runs `operation` once for each id of `batch`, each the `key` of the
    /// request's path, in one transaction of the pool (#819).
    pub async fn serve_batch(
        &self,
        operation: &TableOperation,
        principal: Option<Principal>,
        request: TableRequest,
        key: &str,
        batch: Batch,
    ) -> Result<BatchResult, ApiError> {
        let rows = TableRows {
            tables: self,
            operation,
            principal,
            request,
            key,
        };
        run_on_pool(&self.pool, &batch, &rows).await
    }

    /// Whether `principal` may see the live row of `table` whose key is
    /// `id` (D156), in `tenant` or the tables' own: not when there is none.
    pub async fn sees(
        &self,
        principal: &Principal,
        tenant: Option<TenantContext>,
        table: &str,
        id: &Value,
    ) -> Result<bool, Error> {
        let mut client = self.pool.get().await.map_err(|err| {
            tracing::error!(error = %err, "database unreachable");
            Error::Database(format!("the database is unreachable: {err}"))
        })?;
        let transaction = client
            .transaction()
            .await
            .map_err(|err| failure("BEGIN", &err))?;
        let repositories = self.repositories(&transaction, Some(principal), tenant)?;
        apply_tenant_local(&transaction, repositories.session()).await?;
        match repositories.table(table)?.get_one(id).await {
            Ok(_) => Ok(true),
            Err(Error::NotFound(_)) => Ok(false),
            Err(err) => Err(err),
        }
    }

    /// The repositories in `transaction`, which act as `principal` and see
    /// what it sees (D156), in `tenant` or the tables' own.
    fn repositories<'a, 't>(
        &'a self,
        transaction: &'a deadpool_postgres::Transaction<'t>,
        principal: Option<&Principal>,
        tenant: Option<TenantContext>,
    ) -> Result<Repositories<'a, deadpool_postgres::Transaction<'t>>, Error> {
        let mut repositories = Repositories::new(transaction, (self.definition)()?)?
            .acting(routes::acting(principal))
            .with_access(AccessCaller::of(principal));
        if let Some(tenant) = tenant.or_else(|| self.tenant.clone()) {
            repositories = repositories.with_tenant(tenant);
        }
        if let Some(keys) = self.keys.as_deref() {
            repositories = repositories.with_keys(keys);
        }
        if let Some(rules) = self.rules.as_deref() {
            repositories = repositories.with_rules(rules);
        }
        Ok(repositories)
    }

    /// Runs `operation` for `principal` in `transaction`.
    pub(crate) async fn serve_on(
        &self,
        transaction: &deadpool_postgres::Transaction<'_>,
        operation: &TableOperation,
        principal: Option<&Principal>,
        request: &TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        // The route's caller acts, and runs a behavior's command with the
        // permissions it holds, as the TypeScript server's table routes
        // bind it. Every read and write keeps to what the caller sees
        // (D156), the anonymous caller's for a route with no principal.
        let repositories = self
            .repositories(transaction, principal, request.tenant.clone())?
            .with_caller(routes::caller(principal, request.service_caller.as_ref()));
        apply_tenant_local(transaction, repositories.session()).await?;
        repositories
            .table_operation(operation, principal, request)
            .await
    }
}

/// The rows of a batch of a table's operation (#819).
struct TableRows<'a> {
    tables: &'a Tables,
    operation: &'a TableOperation,
    principal: Option<Principal>,
    request: TableRequest,
    key: &'a str,
}

#[async_trait]
impl BatchRows for TableRows<'_> {
    async fn run(
        &self,
        savepoint: &deadpool_postgres::Transaction<'_>,
        id: &Value,
    ) -> Result<Value, ApiError> {
        let mut request = self.request.clone();
        request.path.insert(self.key.to_owned(), id.clone());
        self.tables
            .serve_on(savepoint, self.operation, self.principal.as_ref(), &request)
            .await?
            .row()
    }
}

/// The repository of one table on a Postgres client.
pub struct Repository<'a, C> {
    client: PostgresClient<'a, C>,
    plan: Plan<'a>,
    table: &'a Table,
}

impl<C: GenericClient + Sync> Repository<'_, C> {
    fn runner(&self) -> Runner<'_, PostgresClient<'_, C>> {
        Runner {
            plan: self.plan.clone(),
            table: self.table,
            client: &self.client,
        }
    }

    /// The live row whose key is `key`; [`Error::NotFound`] when there is
    /// none.
    pub async fn get_one(&self, key: &Value) -> Result<Values, Error> {
        self.runner().get_one(key).await
    }

    /// The first row `filter` finds, in the options' order, or none.
    pub async fn find_one(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Option<Values>, Error> {
        self.runner().find_one(filter, options).await
    }

    /// Read with the usual visibility checks and hold the row until commit.
    pub(super) async fn find_one_for_update(
        &self,
        filter: &Values,
    ) -> Result<Option<Values>, Error> {
        let mut read = self.plan.find_one(Some(filter), &FindOptions::default())?;
        read.sql.push_str(" FOR UPDATE");
        self.runner().read_one(&read).await
    }

    /// The rows `filter` finds, in the options' order, a limit of them at
    /// a time, and how many it finds in all, unless the options skip the
    /// count.
    pub async fn find_many(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Found<Values>, Error> {
        self.runner().find_many(filter, options).await
    }

    /// A page of the rows `filter` finds, in the sort's order, after the
    /// key of the page before (D60, amended).
    pub async fn find_page(
        &self,
        filter: Option<&Values>,
        options: &PageOptions,
    ) -> Result<RowPage<Values>, Error> {
        self.runner().find_page(filter, options).await
    }

    /// How many live rows `filter` finds, read with no row's value, so no
    /// encrypted field is opened (D156).
    pub async fn count(&self, filter: Option<&Values>) -> Result<u64, Error> {
        self.runner().count_of(filter).await
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for each key in `keys`, grouped by canonical owner key text (D107).
    pub async fn read_many(
        &self,
        relation: &str,
        keys: &[Value],
    ) -> Result<std::collections::BTreeMap<String, Vec<Values>>, Error> {
        self.runner().read_many(relation, keys).await
    }

    /// Recomputes a materialized projection view (#664). Pass
    /// `concurrently = true` to run `REFRESH MATERIALIZED VIEW CONCURRENTLY`
    /// (cannot run inside a transaction block).
    pub async fn refresh(&self, concurrently: bool) -> Result<(), Error> {
        let s = &self.table.statements;
        let sql = if concurrently {
            &s.refresh_concurrently
        } else {
            &s.refresh
        };
        if !self.table.materialized || sql.is_empty() {
            return Err(Error::Invalid(format!(
                "{} is not a materialized projection",
                self.table.name
            )));
        }
        self.client
            .execute(
                self.table,
                &Statement {
                    sql: sql.clone(),
                    args: Vec::new(),
                },
            )
            .await?;
        Ok(())
    }

    /// Inserts a row; a member left unset takes its column's default, or
    /// the schema's.
    pub async fn create_one(&self, input: &Values) -> Result<Values, Error> {
        self.runner().create_one(input).await
    }

    /// Inserts a row as `create_one` does, with each use's create
    /// parameters, by its member (#729): the behaviors' core checks them
    /// and each use's initializer runs in the create's command.
    pub async fn create_one_with(
        &self,
        input: &Values,
        options: &CreateOptions,
    ) -> Result<Values, Error> {
        self.runner().create_one_with(input, options).await
    }

    /// Inserts the rows in one statement, DEFAULT for each column a row
    /// leaves unset that another sets.
    pub async fn create_many(&self, inputs: &[Values]) -> Result<Vec<Values>, Error> {
        self.runner().create_many(inputs).await
    }

    /// Sets the members `update` sets, null setting a column NULL, on the
    /// live row whose key is `key`; [`Error::NotFound`] when there is none,
    /// and [`Error::VersionConflict`] when the options fence the write on
    /// a version the row has moved from.
    pub async fn update_one(
        &self,
        key: &Value,
        update: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        self.runner().update_one(key, update, options).await
    }

    /// Sets the members `update` sets on the live rows `filter` finds, and
    /// answers how many. On a table that composes behaviors it reads the
    /// rows and runs the core's update of each, in the key's order, so each
    /// behavior's guards hold every row (D103); a refusal of any is the
    /// call's, and the caller's transaction rolls back the rows before it.
    pub async fn update_many(
        &self,
        filter: Option<&Values>,
        update: &Values,
    ) -> Result<u64, Error> {
        self.runner().update_many(filter, update).await
    }

    /// Inserts `input`, or, when a row already holds its value of the
    /// unique key `on`, applies `update` to that row instead (D79, D89).
    /// On a soft-deletable table a deleted row that holds the key is left
    /// as it is, and the upsert is [`Error::NotFound`]. On a table that
    /// composes behaviors it reads whether a row holds the key, then runs
    /// the core's create of `input` or the core's update of that row
    /// (D103), and an update that sets no field writes nothing (D105).
    pub async fn upsert_one(
        &self,
        input: &Values,
        on: &[&str],
        update: &Values,
        options: UpsertOptions,
    ) -> Result<Upserted<Values>, Error> {
        self.runner().upsert_one(input, on, update, options).await
    }

    /// Inserts each of `inputs`, or, when a row already holds its value of
    /// the unique key `on`, sets on that row each field `fields` names to
    /// the value the input would have inserted (D89), a statement a batch,
    /// and answers each input's row and what the upsert did with it, in
    /// order. More rows than a batch take a statement each, which the
    /// caller's transaction holds together. Two inputs of one batch that
    /// hold one key are refused before it runs, and a table that composes
    /// behaviors upserts a row at a time with [`Repository::upsert_one`].
    pub async fn upsert_many(
        &self,
        inputs: &[Values],
        on: &[&str],
        fields: &[&str],
        options: UpsertManyOptions,
    ) -> Result<Vec<Upserted<Values>>, Error> {
        self.runner().upsert_many(inputs, on, fields, options).await
    }

    /// Deletes the live row whose key is `key`, stamping it on a
    /// soft-deletable table; [`Error::NotFound`] when there is none.
    pub async fn delete_one(&self, key: &Value, options: &WriteOptions) -> Result<(), Error> {
        self.runner().delete_one(key, options).await
    }

    /// Restores the deleted row whose key is `key`, setting `patch`'s
    /// members in the same statement, and answers it (#1042, #1360): held to
    /// what `delete_one` is, and the patch to what `update_one` holds it to.
    /// [`Error::NotFound`] when the key holds no deleted row, a live row's
    /// among them.
    pub async fn restore(
        &self,
        key: &Value,
        patch: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        self.runner().restore(key, patch, options).await
    }

    /// Removes the row whose key is `key`, deleted or not, whatever the
    /// table; [`Error::NotFound`] when there is none. On a table that
    /// composes behaviors a live row is removed by the core's delete, with
    /// its sub-table rows and its queues' messages (D103).
    pub async fn hard_delete_one(&self, key: &Value) -> Result<(), Error> {
        self.runner().hard_delete_one(key).await
    }

    /// Folds the row `from` into the row `into`, in a savepoint of the
    /// caller's transaction (D147): for each relation of the schema that
    /// references the table it deletes the rows a unique index of their
    /// table would refuse once repointed, stamping one deleted where the
    /// index holds live rows alone, repoints the rest, moves an Aliased
    /// field's aliases and names, and then deletes `from` as `delete_one`
    /// does. It answers the rows repointed and deleted by table.
    /// [`Error::NotFound`] when either is no live row, or opened for a
    /// caller (D156) one the caller may not write; [`Error::Merge`] when
    /// they are one row, when `into` references `from` through a relation
    /// of the table to itself, and opened for a caller when a row it would
    /// repoint or delete is one the caller may not write (`out_of_reach`);
    /// [`Error::NoUser`] when it stamps a row deleted and no user acts;
    /// [`Error::Invalid`] for a table that does not implement Mergeable,
    /// and for a client outside a transaction.
    pub async fn merge_into(
        &self,
        from: &Value,
        into: &Value,
    ) -> Result<super::MergeResult, Error> {
        self.runner().merge_into(from, into).await
    }

    /// Runs `operation` of the behavior under `member`, the use's field
    /// or the behavior's own member, on the live row whose key is `key`,
    /// through the behaviors' core (D103), in the caller's transaction: a
    /// Workflow's `transition` of `status`, say, with its parameters in
    /// their wire form. It answers the operation's result; the core's
    /// refusal is [`Error::Refused`], and a key no live row holds
    /// [`Error::NotFound`], as is, opened for a caller (D156), a row the
    /// caller may not write, or for an operation that writes nothing does
    /// not see.
    pub async fn operation(
        &self,
        member: &str,
        operation: &str,
        key: &Value,
        params: &Value,
        options: &WriteOptions,
    ) -> Result<Value, Error> {
        self.runner()
            .operation(member, operation, key, params, options)
            .await
    }

    /// Refuses, as [`Error::NotFound`], the row whose key is `key` when the
    /// caller the repositories keep to (D156) does not see it, or with
    /// `write` may not write it, as an update, a delete and a behavior's
    /// operation are refused before they run: the check of a caller that
    /// runs the behaviors' core itself, a Rust server's behavior route
    /// (D181). On a table whose `@audience` lists levels (#1324) `write` may
    /// be one ([`AudienceNeed`]), and a row the caller sees and may not
    /// write so is [`Error::AccessRefused`] with what it needs. Opened for no caller, and as the system, every row passes.
    pub async fn reach(&self, key: &Value, write: impl Into<AudienceNeed>) -> Result<(), Error> {
        self.runner().require_reach(key, write).await
    }

    /// Refuses the rows an operation made beside its own (Tree's copy,
    /// #1360), whose keys `created` takes, unless the grants the caller calls
    /// through reach each (D156), as a create of one is refused:
    /// [`Self::operation`] asks it itself, and a caller that runs the
    /// behaviors' core, a Rust server's behavior route, asks it here before
    /// it commits.
    pub async fn reach_created(&self, created: &CreatedKeys) -> Result<(), Error> {
        self.runner().reach_created(created).await
    }

    /// Refuses `change`, members of the row whose key is `key` by name, when
    /// the row's audience asks more of an update of them than writing the
    /// row (#1324): a parent the caller may not write, or whom the row is
    /// shared with, which its owner changes. An update asks it itself; a
    /// caller that runs the behaviors' core on a proposal of Revisions, a
    /// Rust server's behavior route, asks it here.
    pub async fn require_change(&self, key: &Value, change: &Values) -> Result<(), Error> {
        self.runner().require_change(key, change).await
    }

    /// Refuses a caller who may not change whom the row whose key is `key`
    /// is shared with, before a link or an invitation is made (#1360);
    /// `include_deleted` asks it of a row in the trash too.
    pub(crate) async fn require_share(
        &self,
        key: &Value,
        include_deleted: bool,
    ) -> Result<(), Error> {
        self.runner().require_share(key, include_deleted).await
    }

    /// What the caller may do with the live row whose key is `key` (#1400).
    pub(crate) async fn access(&self, key: &Value) -> Result<crate::orm::RowAccess, Error> {
        self.runner().access(key).await
    }

    /// Reads the live row whose key is `key` if the caller has what `need`
    /// asks of it, and refuses otherwise as a write of it does.
    pub(crate) async fn require_reach(
        &self,
        key: &Value,
        need: crate::orm::AudienceNeed,
    ) -> Result<(), Error> {
        self.runner().require_tenant_reach(key, need).await
    }

    /// Runs `operation` of the behavior under `member` on the table as a
    /// whole, a command without a row, through the behaviors' core (D104),
    /// in the caller's transaction: a Pool's `pick`, say. It answers the
    /// operation's result; the core's refusal is [`Error::Refused`].
    pub async fn table_operation(
        &self,
        member: &str,
        operation: &str,
        params: &Value,
    ) -> Result<Value, Error> {
        self.runner()
            .table_operation(member, operation, params)
            .await
    }

    /// Reads the row whose key is `key` through the behaviors' core as the
    /// repositories' caller (the core's read, #713), in the caller's
    /// transaction, and answers the fields of the use under `member` each
    /// reader reads its own of (Comments' `unread`). A key no live row
    /// holds is [`Error::NotFound`].
    pub async fn view(&self, member: &str, key: &Value) -> Result<Values, Error> {
        self.runner().view(member, key).await
    }

    /// Runs a due deadline of a row of the table through the behaviors' core
    /// (D103, #622), in the caller's transaction, spending `claim` in the same
    /// unit when given.
    pub async fn run_deadline(
        &self,
        deadline: &Value,
        claim: Option<DeadlineClaim>,
    ) -> Result<DeadlineRun, Error> {
        self.runner().run_deadline(deadline, claim).await
    }

    /// Holds `answer`, what the behaviors' core answered `operation` of the
    /// behavior under `member` on the table as a whole, to the caller the
    /// repositories keep to (D156), as [`Repository::table_operation`]
    /// holds its own: the row an answer names (Aliased's `resolve`, Pool's
    /// `pick`) is null for a caller who does not see it. The check of a
    /// caller that runs the core itself, a Rust server's behavior route
    /// (D181). Opened for no caller, and as the system, every row is seen.
    pub async fn keep_answer(
        &self,
        member: &str,
        operation: &str,
        answer: &mut Value,
    ) -> Result<(), Error> {
        self.runner().keep_answer(member, operation, answer).await
    }

    /// Reseals under the current field key every envelope of the table's
    /// `Encrypted<T>` columns another key of the keyring sealed, `batch`
    /// rows at a time (the definition's default limit unless set), deleted
    /// rows among them, and answers how many rows it resealed (D85). Run it
    /// after a rotation puts a new key first, before the old one leaves the
    /// secret. A row a write changes between the read and the reseal keeps
    /// the write's envelope.
    pub async fn reencrypt(&self, batch: Option<u32>) -> Result<u64, Error> {
        self.runner().reencrypt(batch).await
    }

    /// The conditions that keep a read of the table's rows to what the
    /// repositories' caller sees (D156), each value appended to `args` and
    /// each column qualified by the table: an `@audience` table's audience,
    /// and for a caller with grants the rows they reach, `FALSE` for a
    /// table none reaches. None for repositories opened for no caller. What
    /// a read across tables holds a table's rows to, as a search does with
    /// an `EXISTS` back to the table (D155, D188), the TypeScript
    /// repositories' `conditions(null, args, offset)`.
    pub fn conditions(&self, args: &mut Vec<Bound>) -> Result<Vec<String>, Error> {
        self.plan.read_conditions(self.table, args)
    }
}

/// Runs `sql` on `client` with `args` bound, each as the text of the type
/// Postgres gave its parameter, and answers each row's columns in order as
/// a repository reads a column: a UUID in base62, a decimal as its text.
/// What a read across tables runs its own statement through (D152, D155,
/// D188), with the conditions of [`Repository::conditions`] among its
/// values.
pub async fn query_rows<C: GenericClient + Sync>(
    client: &C,
    sql: &str,
    args: &[Bound],
) -> Result<Vec<Vec<Value>>, Error> {
    let prepared = client
        .prepare_cached(sql)
        .await
        .map_err(|err| failure(sql, &err))?;
    if prepared.params().len() != args.len() {
        return Err(Error::Definition(format!(
            "the statement takes {} values, and {} were bound: {sql}",
            prepared.params().len(),
            args.len()
        )));
    }
    let params = args
        .iter()
        .zip(prepared.params())
        .map(|(bound, ty)| {
            param_text(&bound.value, ty, bound.marks.json)
                .map(Text)
                .map_err(Error::Invalid)
        })
        .collect::<Result<Vec<_>, _>>()?;
    let refs: Vec<&(dyn ToSql + Sync)> = params.iter().map(|p| p as &(dyn ToSql + Sync)).collect();
    let rows = client
        .query(&prepared, &refs)
        .await
        .map_err(|err| failure(sql, &err))?;
    rows.iter()
        .map(|row| {
            (0..row.len())
                .map(|i| {
                    cell(row, i, &Column::default())
                        .map_err(|err| Error::Definition(format!("{sql}: {err}")))
                })
                .collect()
        })
        .collect()
}

/// The Rust types a typed repository reads and writes, which it holds
/// none of.
type Types<Row, Create, Update, Filter, Key> =
    PhantomData<fn() -> (Row, Create, Update, Filter, Key)>;

/// The repository of one table on a Postgres client, over its Rust types:
/// `Row` a row, `Create` what a create sets, `Update` what an update sets,
/// `Filter` the rows a read or a write finds, and `Key` the primary key.
pub struct Typed<'a, C, Row, Create, Update, Filter, Key> {
    repository: Repository<'a, C>,
    types: Types<Row, Create, Update, Filter, Key>,
}

impl<'a, C, Row, Create, Update, Filter, Key> Typed<'a, C, Row, Create, Update, Filter, Key>
where
    C: GenericClient + Sync,
    Row: DeserializeOwned,
    Create: Serialize + Sync,
    Update: Serialize + Sync,
    Filter: Serialize + Sync,
    Key: Serialize + Sync,
{
    /// The repository over JSON objects, which this one reads and writes
    /// through.
    pub fn untyped(&self) -> &Repository<'a, C> {
        &self.repository
    }

    fn filter(filter: Option<&Filter>) -> Result<Option<Values>, Error> {
        filter.map(values).transpose()
    }

    /// The live row whose key is `key`; [`Error::NotFound`] when there is
    /// none.
    pub async fn get_one(&self, key: &Key) -> Result<Row, Error> {
        row(self.repository.get_one(&wire(key)?).await?)
    }

    /// The first row `filter` finds, in the options' order, or none.
    pub async fn find_one(
        &self,
        filter: Option<&Filter>,
        options: &FindOptions,
    ) -> Result<Option<Row>, Error> {
        let filter = Self::filter(filter)?;
        self.repository
            .find_one(filter.as_ref(), options)
            .await?
            .map(row)
            .transpose()
    }

    /// The rows `filter` finds, in the options' order, a limit of them at
    /// a time, and how many it finds in all, unless the options skip the
    /// count.
    pub async fn find_many(
        &self,
        filter: Option<&Filter>,
        options: &FindOptions,
    ) -> Result<Found<Row>, Error> {
        let filter = Self::filter(filter)?;
        let found = self.repository.find_many(filter.as_ref(), options).await?;
        Ok(Found {
            rows: found.rows.into_iter().map(row).collect::<Result<_, _>>()?,
            total: found.total,
        })
    }

    /// A page of the rows `filter` finds, in the sort's order, after the
    /// key of the page before (D60, amended).
    pub async fn find_page(
        &self,
        filter: Option<&Filter>,
        options: &PageOptions,
    ) -> Result<RowPage<Row>, Error> {
        let filter = Self::filter(filter)?;
        let page = self.repository.find_page(filter.as_ref(), options).await?;
        Ok(RowPage {
            rows: page.rows.into_iter().map(row).collect::<Result<_, _>>()?,
            next: page.next,
        })
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for each key in `keys`, grouped by canonical owner key text (D107).
    pub async fn read_many<Target: DeserializeOwned>(
        &self,
        relation: &str,
        keys: &[Key],
    ) -> Result<std::collections::BTreeMap<String, Vec<Target>>, Error> {
        let wire_keys: Vec<Value> = keys.iter().map(wire).collect::<Result<_, _>>()?;
        let grouped = self.repository.read_many(relation, &wire_keys).await?;
        let mut out = std::collections::BTreeMap::new();
        for (k, rows) in grouped {
            out.insert(k, rows.into_iter().map(row).collect::<Result<Vec<_>, _>>()?);
        }
        Ok(out)
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for a single owner `key` (D107).
    pub async fn read_many_of<Target: DeserializeOwned>(
        &self,
        relation: &str,
        key: &Key,
    ) -> Result<Vec<Target>, Error> {
        let wire_key = wire(key)?;
        let grouped = self
            .repository
            .read_many(relation, std::slice::from_ref(&wire_key))
            .await?;
        let rows = grouped.into_values().next().unwrap_or_default();
        rows.into_iter().map(row).collect()
    }

    /// Inserts a row; a member left unset takes its column's default, or
    /// the schema's.
    pub async fn create_one(&self, input: &Create) -> Result<Row, Error> {
        row(self.repository.create_one(&values(input)?).await?)
    }

    /// Inserts a row as `create_one` does, with each use's create
    /// parameters, by its member (#729).
    pub async fn create_one_with(
        &self,
        input: &Create,
        options: &CreateOptions,
    ) -> Result<Row, Error> {
        row(self
            .repository
            .create_one_with(&values(input)?, options)
            .await?)
    }

    /// Inserts the rows in one statement.
    pub async fn create_many(&self, inputs: &[Create]) -> Result<Vec<Row>, Error> {
        let inputs = inputs.iter().map(values).collect::<Result<Vec<_>, _>>()?;
        self.repository
            .create_many(&inputs)
            .await?
            .into_iter()
            .map(row)
            .collect()
    }

    /// Sets the members `update` sets on the live row whose key is `key`.
    pub async fn update_one(
        &self,
        key: &Key,
        update: &Update,
        options: &WriteOptions,
    ) -> Result<Row, Error> {
        row(self
            .repository
            .update_one(&wire(key)?, &values(update)?, options)
            .await?)
    }

    /// Sets the members `update` sets on the live rows `filter` finds, and
    /// answers how many.
    pub async fn update_many(
        &self,
        filter: Option<&Filter>,
        update: &Update,
    ) -> Result<u64, Error> {
        let filter = Self::filter(filter)?;
        self.repository
            .update_many(filter.as_ref(), &values(update)?)
            .await
    }

    /// Inserts `input`, or, when a row already holds its value of the
    /// unique key `on`, applies `update` to that row instead.
    pub async fn upsert_one(
        &self,
        input: &Create,
        on: &[&str],
        update: &Update,
        options: UpsertOptions,
    ) -> Result<Upserted<Row>, Error> {
        let upserted = self
            .repository
            .upsert_one(&values(input)?, on, &values(update)?, options)
            .await?;
        Ok(Upserted {
            row: row(upserted.row)?,
            status: upserted.status,
        })
    }

    /// Inserts each of `inputs`, or, when a row already holds its value of
    /// the unique key `on`, sets on that row each field `fields` names, by
    /// its member or its field, to the value the input would have inserted
    /// (D89); each input's row and what the upsert did with it, in order.
    pub async fn upsert_many(
        &self,
        inputs: &[Create],
        on: &[&str],
        fields: &[&str],
        options: UpsertManyOptions,
    ) -> Result<Vec<Upserted<Row>>, Error> {
        let inputs = inputs.iter().map(values).collect::<Result<Vec<_>, _>>()?;
        self.repository
            .upsert_many(&inputs, on, fields, options)
            .await?
            .into_iter()
            .map(|upserted| {
                Ok(Upserted {
                    row: row(upserted.row)?,
                    status: upserted.status,
                })
            })
            .collect()
    }

    /// Deletes the live row whose key is `key`, stamping it on a
    /// soft-deletable table.
    pub async fn delete_one(&self, key: &Key, options: &WriteOptions) -> Result<(), Error> {
        self.repository.delete_one(&wire(key)?, options).await
    }

    /// Restores the deleted row whose key is `key`, setting `patch`'s
    /// members in the same statement, and answers it (#1042, #1360): held to
    /// what `delete_one` is, and the patch to what `update_one` holds it to.
    /// [`Error::NotFound`] when the key holds no deleted row, a live row's
    /// among them.
    pub async fn restore(
        &self,
        key: &Key,
        patch: &Update,
        options: &WriteOptions,
    ) -> Result<Row, Error> {
        row(self
            .repository
            .restore(&wire(key)?, &values(patch)?, options)
            .await?)
    }

    /// Removes the row whose key is `key`, deleted or not.
    pub async fn hard_delete_one(&self, key: &Key) -> Result<(), Error> {
        self.repository.hard_delete_one(&wire(key)?).await
    }

    /// Folds the row `from` into the row `into` (D147), as the untyped
    /// repository's `merge_into` does.
    pub async fn merge_into(&self, from: &Key, into: &Key) -> Result<super::MergeResult, Error> {
        self.repository.merge_into(&wire(from)?, &wire(into)?).await
    }

    /// Runs `operation` of the behavior under `member` on the live row
    /// whose key is `key`, through the behaviors' core (D103), with
    /// `params`, and answers its result as `R`.
    pub async fn operation<P, R>(
        &self,
        member: &str,
        operation: &str,
        key: &Key,
        params: &P,
        options: &WriteOptions,
    ) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let result = self
            .repository
            .operation(member, operation, &wire(key)?, &wire(params)?, options)
            .await?;
        serde_json::from_value(result)
            .map_err(|err| Error::Definition(format!("the result of {member}.{operation}: {err}")))
    }

    /// Runs `operation` of the behavior under `member` on the table as a
    /// whole, through the behaviors' core (D104), with `params`, and
    /// answers its result as `R`.
    pub async fn table_operation<P, R>(
        &self,
        member: &str,
        operation: &str,
        params: &P,
    ) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let result = self
            .repository
            .table_operation(member, operation, &wire(params)?)
            .await?;
        serde_json::from_value(result)
            .map_err(|err| Error::Definition(format!("the result of {member}.{operation}: {err}")))
    }

    /// Reads the live row whose key is `key` through the behaviors' core
    /// as the repositories' caller (#713), and answers the fields of the
    /// use under `member` each reader reads its own of.
    pub async fn view(&self, member: &str, key: &Key) -> Result<Values, Error> {
        self.repository.view(member, &wire(key)?).await
    }

    /// Runs a due deadline of a row of the table through the behaviors' core
    /// (D103, #622), in the caller's transaction, spending `claim` in the same
    /// unit when given.
    pub async fn run_deadline<D: Serialize + ?Sized>(
        &self,
        deadline: &D,
        claim: Option<DeadlineClaim>,
    ) -> Result<DeadlineRun, Error> {
        self.repository.run_deadline(&wire(deadline)?, claim).await
    }

    /// Reseals under the current field key every envelope another key
    /// sealed, `batch` rows at a time, deleted rows among them, and answers
    /// how many rows it resealed (D85).
    pub async fn reencrypt(&self, batch: Option<u32>) -> Result<u64, Error> {
        self.repository.reencrypt(batch).await
    }
}

/// A Postgres client as a repository's runner drives it.
struct PostgresClient<'a, C> {
    client: &'a C,
    rules: Option<&'a dyn Rules<C>>,
    session: &'a Session<'a>,
    tenant_local_applied: AtomicBool,
}

impl<C: GenericClient + Sync> PostgresClient<'_, C> {
    async fn ensure_tenant_local(&self, table: &Table) -> Result<(), Error> {
        if !table.tenant_scoped {
            return Ok(());
        }
        if self.tenant_local_applied.swap(true, Ordering::Relaxed) {
            return Ok(());
        }
        apply_tenant_local(self.client, self.session).await
    }

    fn rules(&self, table: &str) -> Result<&dyn Rules<C>, Error> {
        self.rules.ok_or_else(|| {
            Error::Definition(format!(
                "{table} composes behaviors (D103), and the repositories were opened with nothing to run them: open them through the types crate's orm::postgres::Repositories, which binds the behaviors' core, or pass with_rules a core of your own"
            ))
        })
    }

    /// Prepares the statement, once a connection, binds each value as the
    /// text of the type Postgres gave its parameter, and runs `run`.
    async fn bound(&self, table: &Table, statement: &Statement) -> Result<Vec<Row>, Error> {
        self.ensure_tenant_local(table).await?;
        let context = || format!("{}: {}", table.name, statement.sql);
        let prepared = self
            .client
            .prepare_cached(&statement.sql)
            .await
            .map_err(|err| failure(&context(), &err).on(table))?;
        let params = params(table, statement, prepared.params())?;
        let refs: Vec<&(dyn ToSql + Sync)> =
            params.iter().map(|p| p as &(dyn ToSql + Sync)).collect();
        self.client
            .query(&prepared, &refs)
            .await
            .map_err(|err| failure(&context(), &err).on(table))
    }
}

/// Each value a statement binds, as the text of the type Postgres gave its
/// parameter.
fn params(table: &Table, statement: &Statement, types: &[Type]) -> Result<Vec<Text>, Error> {
    if types.len() != statement.args.len() {
        return Err(Error::Definition(format!(
            "{}: the statement takes {} values, and the repository binds {}: {}",
            table.name,
            types.len(),
            statement.args.len(),
            statement.sql
        )));
    }
    statement
        .args
        .iter()
        .zip(types)
        .map(|(bound, ty)| {
            param_text(&bound.value, ty, bound.marks.json)
                .map(Text)
                .map_err(|err| Error::Invalid(format!("{}: {err}", table.name)))
        })
        .collect()
}

impl<C: GenericClient + Sync> Client for PostgresClient<'_, C> {
    async fn rows(
        &self,
        table: &Table,
        statement: &Statement,
        extra: usize,
    ) -> Result<Vec<(Values, Vec<Value>)>, Error> {
        let rows = self.bound(table, statement).await?;
        let mut out = Vec::with_capacity(rows.len());
        for row in &rows {
            let mut members = Values::new();
            for (i, column) in table.columns.iter().enumerate() {
                let value = cell(row, i, column).map_err(|err| {
                    Error::Definition(format!("{}.{}: {err}", table.name, column.name))
                })?;
                members.insert(column.name.clone(), value);
            }
            let mut extras = Vec::with_capacity(extra);
            for i in table.columns.len()..table.columns.len() + extra {
                extras.push(
                    cell(row, i, &Column::default())
                        .map_err(|err| Error::Definition(format!("{}: {err}", table.name)))?,
                );
            }
            out.push((members, extras));
        }
        Ok(out)
    }

    async fn cells(
        &self,
        table: &Table,
        statement: &Statement,
        columns: &[&Column],
    ) -> Result<Vec<Vec<Value>>, Error> {
        let rows = self.bound(table, statement).await?;
        let mut out = Vec::with_capacity(rows.len());
        for row in &rows {
            let mut cells = Vec::with_capacity(columns.len());
            for (i, column) in columns.iter().enumerate() {
                cells.push(cell(row, i, column).map_err(|err| {
                    Error::Definition(format!("{}.{}: {err}", table.name, column.name))
                })?);
            }
            out.push(cells);
        }
        Ok(out)
    }

    async fn execute(&self, table: &Table, statement: &Statement) -> Result<u64, Error> {
        self.ensure_tenant_local(table).await?;
        let context = || format!("{}: {}", table.name, statement.sql);
        let prepared = self
            .client
            .prepare_cached(&statement.sql)
            .await
            .map_err(|err| failure(&context(), &err).on(table))?;
        let params = params(table, statement, prepared.params())?;
        let refs: Vec<&(dyn ToSql + Sync)> =
            params.iter().map(|p| p as &(dyn ToSql + Sync)).collect();
        self.client
            .execute(&prepared, &refs)
            .await
            .map_err(|err| failure(&context(), &err).on(table))
    }

    async fn scalar(&self, table: &Table, statement: &Statement) -> Result<Option<i64>, Error> {
        let rows = self.bound(table, statement).await?;
        let Some(row) = rows.first() else {
            return Ok(None);
        };
        let value = cell(row, 0, &Column::default())
            .map_err(|err| Error::Definition(format!("{}: {err}", table.name)))?;
        match value {
            Value::Bool(held) => Ok(Some(i64::from(held))),
            Value::Number(number) => number.as_i64().map(Some).ok_or_else(|| {
                Error::Definition(format!("{}: {number} is no integer", table.name))
            }),
            other => Err(Error::Definition(format!(
                "{}: the statement read {other}, no integer: {}",
                table.name, statement.sql
            ))),
        }
    }

    async fn core_create(&self, create: CoreCreate<'_>) -> Result<String, Error> {
        self.ensure_tenant_local(create.table).await?;
        self.rules(&create.table.name)?
            .create(self.client, create)
            .await
    }

    async fn core_update(&self, update: CoreUpdate<'_>) -> Result<(), Error> {
        self.ensure_tenant_local(update.table).await?;
        self.rules(&update.table.name)?
            .update(self.client, update)
            .await
    }

    async fn core_delete(&self, delete: CoreDelete<'_>) -> Result<(), Error> {
        self.ensure_tenant_local(delete.table).await?;
        self.rules(&delete.table.name)?
            .delete(self.client, delete)
            .await
    }

    async fn core_restore(&self, restore: CoreRestore<'_>) -> Result<(), Error> {
        self.ensure_tenant_local(restore.table).await?;
        self.rules(&restore.table.name)?
            .restore(self.client, restore)
            .await
    }

    async fn core_operation(&self, operation: CoreOperation<'_>) -> Result<Value, Error> {
        self.ensure_tenant_local(operation.table).await?;
        self.rules(&operation.table.name)?
            .operation(self.client, operation)
            .await
    }

    async fn core_table_operation(
        &self,
        operation: CoreTableOperation<'_>,
    ) -> Result<Value, Error> {
        self.ensure_tenant_local(operation.table).await?;
        self.rules(&operation.table.name)?
            .table_operation(self.client, operation)
            .await
    }

    async fn core_read(&self, read: CoreRead<'_>) -> Result<Value, Error> {
        self.ensure_tenant_local(read.table).await?;
        self.rules(&read.table.name)?.read(self.client, read).await
    }

    async fn core_deadline(&self, deadline: CoreDeadline<'_>) -> Result<DeadlineRun, Error> {
        self.ensure_tenant_local(deadline.table).await?;
        self.rules(&deadline.table.name)?
            .deadline(self.client, deadline)
            .await
    }
}

/// A `NUMERIC` as its digits' text, which a decimal's row member holds,
/// where the queue client reads it as a number.
struct Decimal(Option<String>);

impl<'a> FromSql<'a> for Decimal {
    fn from_sql(
        _ty: &Type,
        raw: &'a [u8],
    ) -> Result<Self, Box<dyn std::error::Error + Sync + Send>> {
        numeric(raw).map(|text| Decimal(Some(text)))
    }

    fn from_sql_null(_ty: &Type) -> Result<Self, Box<dyn std::error::Error + Sync + Send>> {
        Ok(Decimal(None))
    }

    fn accepts(ty: &Type) -> bool {
        *ty == Type::NUMERIC
    }
}

/// Column `i` of `row` as its row's member: a UUID in base62, a decimal
/// as its text, and the rest as a queue's message reads a column.
/// A column of a row as the JSON value it holds, as a repository reads
/// one: what the references and attachments read their statements by.
pub(crate) fn cell_value(row: &Row, i: usize, column: &Column) -> Result<Value, String> {
    cell(row, i, column)
}

fn cell(row: &Row, i: usize, column: &Column) -> Result<Value, String> {
    let ty = row
        .columns()
        .get(i)
        .map(tokio_postgres::Column::type_)
        .ok_or_else(|| format!("the statement returned no column {i}"))?;
    if *ty == Type::NUMERIC {
        let Decimal(text) = row.try_get(i).map_err(|err| chain(&err))?;
        return Ok(text.map_or(Value::Null, Value::String));
    }
    let value = row
        .try_get::<_, Option<Cell>>(i)
        .map_err(|err| chain(&err))?
        .map_or(Value::Null, |Cell(value)| value);
    let base62 = |text: String| {
        parse_uuid(&text)
            .map(|uuid| Value::String(uuid_to_base62(uuid)))
            .ok_or_else(|| format!("the column holds {text:?}, no UUID"))
    };
    match value {
        Value::String(text) if *ty == Type::UUID => base62(text),
        Value::Array(elements) if *ty == Type::UUID_ARRAY && !column.json => elements
            .into_iter()
            .map(|element| match element {
                Value::String(text) => base62(text),
                other => Ok(other),
            })
            .collect::<Result<Vec<_>, _>>()
            .map(Value::Array),
        other => Ok(other),
    }
}

/// A tokio-postgres error as a repository's: the constraint that refused
/// a row, or the database's failure.
pub fn failure(context: &str, err: &tokio_postgres::Error) -> Error {
    if let Some(refused) = err.as_db_error() {
        if *refused.code() == SqlState::INSUFFICIENT_PRIVILEGE {
            return Error::AccessRefused {
                message: "Access denied".to_owned(),
                needs: None,
            };
        }
        // The statement of a transaction Postgres ended so another could go
        // on: nothing of it was written, and it may run again (#819), as
        // the engine's client classes both.
        if ended(err) {
            return Error::Busy(format!("{context}: {}", chain(err)));
        }
        let kind = match *refused.code() {
            SqlState::UNIQUE_VIOLATION => Some(ConstraintKind::Unique),
            SqlState::FOREIGN_KEY_VIOLATION => Some(ConstraintKind::ForeignKey),
            SqlState::NOT_NULL_VIOLATION => Some(ConstraintKind::NotNull),
            SqlState::CHECK_VIOLATION => Some(ConstraintKind::Check),
            _ => None,
        };
        if let Some(kind) = kind {
            let columns = match (kind, refused.column()) {
                (ConstraintKind::NotNull, Some(column)) => vec![column.to_owned()],
                _ => key_columns(refused.detail().unwrap_or_default()),
            };
            return Error::Constraint(Constraint {
                kind,
                columns,
                constraint: refused.constraint().map(str::to_owned),
                message: refused.message().to_owned(),
            });
        }
    }
    Error::Database(format!("{context}: {}", chain(err)))
}

/// The columns Postgres's detail of a key names, `Key (account_id,
/// external_id)=(...) already exists.`; none for a detail that names none,
/// or names an expression.
fn key_columns(detail: &str) -> Vec<String> {
    let Some(list) = detail
        .strip_prefix("Key (")
        .and_then(|rest| rest.split_once(")=("))
        .map(|(list, _)| list)
    else {
        return Vec::new();
    };
    let columns: Vec<String> = list
        .split(", ")
        .map(|name| name.trim_matches('"').to_owned())
        .collect();
    let plain = |name: &String| {
        !name.is_empty() && name.chars().all(|c| c.is_ascii_alphanumeric() || c == '_')
    };
    if columns.iter().all(plain) {
        columns
    } else {
        Vec::new()
    }
}

impl<C: GenericClient + Sync> Repositories<'_, C> {
    /// Runs the declared query `name` and returns all decoded rows (D86).
    pub async fn query_many<P, R>(&self, name: &str, params: &P) -> Result<Vec<R>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        super::queries::postgres::run_many(self, name, params).await
    }

    /// Runs the declared query `name` expecting exactly one row (`Error::NotFound`
    /// on zero, `Error::TooManyRows` on more than one, D95).
    pub async fn query_one<P, R>(&self, name: &str, params: &P) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        super::queries::postgres::run_one(self, name, params).await
    }

    /// Runs the declared query `name` expecting zero or one row (`Error::TooManyRows`
    /// on more than one, D95).
    pub async fn query_optional<P, R>(&self, name: &str, params: &P) -> Result<Option<R>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        super::queries::postgres::run_optional(self, name, params).await
    }

    /// Runs the paged declared query `name` and returns one page of rows and its
    /// next cursor key when more rows follow (D86).
    pub async fn query_page<P, R, K>(
        &self,
        name: &str,
        params: &P,
        page: Option<&super::queries::QueryPageOptions<K>>,
    ) -> Result<super::queries::QueryPage<R, K>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
        K: Serialize + DeserializeOwned,
    {
        super::queries::postgres::run_page(self, name, params, page).await
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn tenant_scope_and_bypass_are_explicit_and_transaction_local() {
        use crate::stackconfig::Database;
        const SETTINGS: &str = "SELECT COALESCE(current_setting('app.tenant_id', true), ''), COALESCE(current_setting('app.tenant_bypass', true), '')";
        let Some(url) = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
            .ok()
            .filter(|url| !url.is_empty())
        else {
            return;
        };
        let pool = crate::postgres::connect(&Database::Url(url)).unwrap();
        let mut client = pool.get().await.unwrap();
        let read = |row: Row| (row.get::<_, String>(0), row.get::<_, String>(1));
        let before = read(client.query_one(SETTINGS, &[]).await.unwrap());
        let tx = client.transaction().await.unwrap();
        enter_tenant(&tx, Some("one")).await.unwrap();
        enter_tenant(&tx, None).await.unwrap();
        let first = read(tx.query_one(SETTINGS, &[]).await.unwrap());
        assert_eq!(first, ("one".to_owned(), before.1.clone()));
        bypass_tenant(&tx).await.unwrap();
        let original = read(tx.query_one(SETTINGS, &[]).await.unwrap());
        assert_eq!(original, ("one".to_owned(), "on".to_owned()));
        set_tenant_scope(&tx, "two", "").await.unwrap();
        assert_eq!(
            read(tx.query_one(SETTINGS, &[]).await.unwrap()),
            ("two".to_owned(), String::new())
        );
        set_tenant_scope(&tx, &original.0, &original.1)
            .await
            .unwrap();
        assert_eq!(read(tx.query_one(SETTINGS, &[]).await.unwrap()), original);
        tx.commit().await.unwrap();
        assert_eq!(read(client.query_one(SETTINGS, &[]).await.unwrap()), before);
    }

    /// A server on tokio awaits a repository on any of its threads.
    #[test]
    fn a_repository_future_is_send() {
        fn send<T: Send>(_: T) {}
        fn check(repository: &Repository<'_, deadpool_postgres::Transaction<'_>>, key: &Value) {
            let update = Values::new();
            send(repository.get_one(key));
            send(repository.find_page(None, &PageOptions::default()));
            send(repository.update_one(key, &update, &WriteOptions::default()));
            send(repository.upsert_one(&update, &["id"], &update, UpsertOptions::default()));
            send(repository.hard_delete_one(key));
        }
        let _ = check;
    }

    #[test]
    fn a_key_violation_names_its_columns() {
        assert_eq!(
            key_columns("Key (account_id, external_id)=(a, b) already exists."),
            vec!["account_id", "external_id"]
        );
        assert_eq!(
            key_columns("Key (account_id)=(a) is not present in table \"account\"."),
            vec!["account_id"]
        );
        assert!(key_columns("Key (lower(code))=(k1) already exists.").is_empty());
        assert!(key_columns("").is_empty());
    }

    #[test]
    fn vector_array_round_trips_through_postgres_codec() {
        use tokio_postgres::types::Kind;

        let elem_ty = Type::new(
            "vector".to_owned(),
            16_385,
            Kind::Simple,
            "public".to_owned(),
        );
        let array_ty = Type::new(
            "_vector".to_owned(),
            16_386,
            Kind::Array(elem_ty.clone()),
            "public".to_owned(),
        );

        let vectors = serde_json::json!([[0.5, -1.0], [1.25, 2.0]]);
        assert_eq!(
            param_text(&vectors, &array_ty, false).expect("encode vector[]"),
            Some("{\"[0.5,-1]\",\"[1.25,2]\"}".to_owned())
        );

        let pg_vec = |vals: &[f32]| -> Vec<u8> {
            let mut buf = Vec::with_capacity(4 + vals.len() * 4);
            buf.extend_from_slice(&(vals.len() as u16).to_be_bytes());
            buf.extend_from_slice(&0u16.to_be_bytes());
            for v in vals {
                buf.extend_from_slice(&v.to_be_bytes());
            }
            buf
        };
        let e1 = pg_vec(&[0.5, -1.0]);
        let e2 = pg_vec(&[1.25, 2.0]);
        let mut raw = Vec::new();
        raw.extend_from_slice(&1i32.to_be_bytes()); // ndim
        raw.extend_from_slice(&0i32.to_be_bytes()); // has_null
        raw.extend_from_slice(&elem_ty.oid().to_be_bytes());
        raw.extend_from_slice(&2i32.to_be_bytes()); // dim len
        raw.extend_from_slice(&1i32.to_be_bytes()); // lbound
        raw.extend_from_slice(&(e1.len() as i32).to_be_bytes());
        raw.extend_from_slice(&e1);
        raw.extend_from_slice(&(e2.len() as i32).to_be_bytes());
        raw.extend_from_slice(&e2);

        let Cell(decoded) = Cell::from_sql(&array_ty, &raw).expect("decode binary vector[]");
        assert_eq!(decoded, vectors);
    }
}
