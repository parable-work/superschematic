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
use super::sql_host::{self, Input, Projection, SqlHost};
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
            return Ok(format!("\"{}\"", column.replace('"', "\"\"")));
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
        let sql = "SELECT set_config('app.tenant_id', $1, true)";
        session.traced(sql);
        client
            .execute(sql, &[&tc.tenant_id()])
            .await
            .map_err(|err| failure(sql, &err))?;
    } else if session.system_bypass {
        let sql = "SELECT set_config('app.tenant_bypass', 'on', true)";
        session.traced(sql);
        client
            .execute(sql, &[])
            .await
            .map_err(|err| failure(sql, &err))?;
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

    repository_settings!(dyn Rules<C>);

    /// The client the repositories run on.
    pub fn client(&self) -> &'a C {
        self.client
    }

    pub(super) fn sql_host(&self) -> PostgresClient<'_, C> {
        PostgresClient::new(self.client, &self.session, self.rules)
    }

    /// The repository of the table type `name`.
    pub fn table(&self, name: &str) -> Result<Repository<'_, C>, Error> {
        let table = self.definition.table(name)?;
        Ok(Repository {
            client: self.sql_host(),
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

    table_settings!(PoolRules);

    /// The pool the tables are reached through.
    pub fn pool(&self) -> &deadpool_postgres::Pool {
        &self.pool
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

    repository_methods!(postgres);

    /// Read with the usual visibility checks and hold the row until commit.
    pub(super) async fn find_one_for_update(
        &self,
        filter: &Values,
    ) -> Result<Option<Values>, Error> {
        let mut read = self.plan.find_one(Some(filter), &FindOptions::default())?;
        read.sql.push_str(" FOR UPDATE");
        self.runner().read_one(&read).await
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
    PostgresClient::new(client, &Session::default(), None)
        .raw(sql, args)
        .await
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

    typed_methods!([async] [.await]);
}

/// A Postgres client as a repository's runner drives it.
pub(super) struct PostgresClient<'a, C> {
    client: &'a C,
    rules: Option<&'a dyn Rules<C>>,
    session: &'a Session<'a>,
    tenant_local_applied: tokio::sync::OnceCell<()>,
}

impl<'a, C: GenericClient + Sync> PostgresClient<'a, C> {
    pub(super) fn new(
        client: &'a C,
        session: &'a Session<'a>,
        rules: Option<&'a dyn Rules<C>>,
    ) -> Self {
        Self {
            client,
            session,
            rules,
            tenant_local_applied: tokio::sync::OnceCell::new(),
        }
    }

    fn rules(&self, table: &str) -> Result<&dyn Rules<C>, Error> {
        self.rules.ok_or_else(|| {
            Error::Definition(format!(
                "{table} composes behaviors (D103), and the repositories were opened with nothing to run them: open them through the types crate's orm::postgres::Repositories, which binds the behaviors' core, or pass with_rules a core of your own"
            ))
        })
    }

    /// Bind using the types the prepared statement actually expects.
    async fn prepare(
        &self,
        input: Input<'_>,
    ) -> Result<(tokio_postgres::Statement, Vec<Text>), Error> {
        if let Some(table) = input.table {
            self.ensure_tenant_local(table.tenant_scoped).await?;
        }
        let prepared = self
            .client
            .prepare_cached(input.sql)
            .await
            .map_err(|err| input.failure(input.sql, |context| failure(context, &err)))?;
        let types = prepared.params();
        if types.len() != input.args.len() {
            let (expected, actual, sql) = (types.len(), input.args.len(), input.sql);
            return Err(Error::Definition(match input.table {
                Some(table) => format!(
                    "{}: the statement takes {expected} values, and the repository binds {actual}: {sql}",
                    table.name,
                ),
                None => format!("the statement takes {expected} values, and {actual} were bound: {sql}"),
            }));
        }
        let params = input
            .args
            .iter()
            .zip(types)
            .map(|(bound, ty)| {
                param_text(&bound.value, ty, bound.marks.json)
                    .map(Text)
                    .map_err(|err| input.invalid(self.dialect(), err))
            })
            .collect::<Result<Vec<_>, _>>()?;
        Ok((prepared, params))
    }
}

fn text_params(values: &[Text]) -> Vec<&(dyn ToSql + Sync)> {
    values.iter().map(|p| p as &(dyn ToSql + Sync)).collect()
}

impl<C: GenericClient + Sync> SqlHost for PostgresClient<'_, C> {
    fn dialect(&self) -> Dialect {
        Dialect::Postgres
    }

    fn session(&self) -> &Session<'_> {
        self.session
    }

    async fn ensure_tenant_local(&self, scoped: bool) -> Result<(), Error> {
        if scoped {
            // Concurrent statements wait for the setting. Failure or
            // cancellation must not mark it as applied.
            self.tenant_local_applied
                .get_or_try_init(|| apply_tenant_local(self.client, self.session))
                .await?;
        }
        Ok(())
    }

    async fn query<P: Projection>(
        &self,
        input: Input<'_>,
        projection: P,
    ) -> Result<Vec<P::Output>, Error> {
        let (prepared, params) = self.prepare(input).await?;
        let rows = self
            .client
            .query(&prepared, &text_params(&params))
            .await
            .map_err(|err| input.failure(input.sql, |context| failure(context, &err)))?;
        let limit = if P::FIRST_ONLY { 1 } else { rows.len() };
        rows.iter()
            .take(limit)
            .map(|row| {
                projection.read(row.len(), |i, column| {
                    cell(row, i, column)
                        .map_err(|err| input.conversion(self.dialect(), column, err))
                })
            })
            .collect()
    }

    async fn execute_sql(&self, input: Input<'_>) -> Result<u64, Error> {
        let (prepared, params) = self.prepare(input).await?;
        self.client
            .execute(&prepared, &text_params(&params))
            .await
            .map_err(|err| input.failure(input.sql, |context| failure(context, &err)))
    }
}

impl<C: GenericClient + Sync> Client for PostgresClient<'_, C> {
    sql_host::statements!();

    async fn core_create(&self, create: CoreCreate<'_>) -> Result<String, Error> {
        self.ensure_tenant_local(create.table.tenant_scoped).await?;
        self.rules(&create.table.name)?
            .create(self.client, create)
            .await
    }

    async fn core_update(&self, update: CoreUpdate<'_>) -> Result<(), Error> {
        self.ensure_tenant_local(update.table.tenant_scoped).await?;
        self.rules(&update.table.name)?
            .update(self.client, update)
            .await
    }

    async fn core_delete(&self, delete: CoreDelete<'_>) -> Result<(), Error> {
        self.ensure_tenant_local(delete.table.tenant_scoped).await?;
        self.rules(&delete.table.name)?
            .delete(self.client, delete)
            .await
    }

    async fn core_restore(&self, restore: CoreRestore<'_>) -> Result<(), Error> {
        self.ensure_tenant_local(restore.table.tenant_scoped)
            .await?;
        self.rules(&restore.table.name)?
            .restore(self.client, restore)
            .await
    }

    async fn core_operation(&self, operation: CoreOperation<'_>) -> Result<Value, Error> {
        self.ensure_tenant_local(operation.table.tenant_scoped)
            .await?;
        self.rules(&operation.table.name)?
            .operation(self.client, operation)
            .await
    }

    async fn core_table_operation(
        &self,
        operation: CoreTableOperation<'_>,
    ) -> Result<Value, Error> {
        self.ensure_tenant_local(operation.table.tenant_scoped)
            .await?;
        self.rules(&operation.table.name)?
            .table_operation(self.client, operation)
            .await
    }

    async fn core_read(&self, read: CoreRead<'_>) -> Result<Value, Error> {
        self.ensure_tenant_local(read.table.tenant_scoped).await?;
        self.rules(&read.table.name)?.read(self.client, read).await
    }

    async fn core_deadline(&self, deadline: CoreDeadline<'_>) -> Result<DeadlineRun, Error> {
        self.ensure_tenant_local(deadline.table.tenant_scoped)
            .await?;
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
