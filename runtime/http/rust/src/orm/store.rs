//! A database's repositories on either dialect (#618): what the notifier
//! (D153), the inbound path and parties (D157) and the agent dispatcher
//! (D158) run over, on Postgres through a pool's connections and
//! transactions, and on a SQLite file through its reading connections and
//! a write a task holds across its awaits ([`HeldWrite`]).
//!
//! [`Store`] is the database: a Postgres [`Tables`](super::postgres::Tables)
//! or a SQLite [`Tables`](super::sqlite::Tables). [`Store::client`] answers
//! a [`StoreClient`], a pool's connection or the file, and
//! [`StoreClient::transaction`] a [`StoreTx`], a Postgres transaction or a
//! held write. Each hands out a [`Db`], which opens
//! [`StoreRepositories`] whose repositories answer as the Postgres ones
//! do, with the same members: on Postgres they are the Postgres
//! repositories; on SQLite each statement runs on the held write's
//! connection, or for a client outside a transaction a read on a reading
//! connection and a write in a held write of its own. A SQLite statement
//! never waits, so a task holds the file's write lock only as long as its
//! statements and the callbacks it runs between them take.
//!
//! `C` is the Postgres client a [`Db`] is over: a pool's connection, a
//! transaction, or the caller's own; on SQLite it is [`PoolClient`] or
//! [`PoolTransaction`], whichever the code it runs through names.

#[cfg(any(feature = "sqlite", not(feature = "postgres")))]
use std::marker::PhantomData;
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use serde::Serialize;
use serde_json::Value;

use super::routes::{TableOperation, TableOutcome, TableRequest};
use super::rowfeatures::{
    Attachment, AttachmentBucketRef, BeginFile, FileOnto, FileRef, Reference, RowRef, Upload,
};
#[cfg(feature = "sqlite")]
use super::Table;
use super::{
    AccessCaller, Caller, DeadlineClaim, DeadlineRun, Definition, Error, FieldKeys, FindOptions,
    Found, PageOptions, RowPage, Session, Values, WriteOptions,
};
use crate::access::{ActiveGrantsFilter, IssueGrant, IssuedGrant};
use crate::auth::Principal;
use crate::error::ApiError;
use crate::queue::{QueueDefinition, QueueError};
use crate::share::SystemRows;
use crate::tenancy::TenantContext;

#[cfg(feature = "postgres")]
use super::postgres;
#[cfg(feature = "sqlite")]
use super::sqlite::{self, rusqlite::Connection, Database, HeldWrite};

/// What a Postgres client a [`Db`] runs on is: a pool's connection, a
/// transaction, the caller's own client.
#[cfg(feature = "postgres")]
pub trait PgClient: postgres::deadpool_postgres::GenericClient + Sync {}
#[cfg(feature = "postgres")]
impl<C: postgres::deadpool_postgres::GenericClient + Sync> PgClient for C {}

/// A client the core's statements and a row's references run on: a
/// pool's connection or a transaction.
#[cfg(feature = "postgres")]
pub trait PgCore: postgres::CoreClient {}
#[cfg(feature = "postgres")]
impl<C: postgres::CoreClient> PgCore for C {}

/// No Postgres client: the runtime is built without its postgres feature.
#[cfg(not(feature = "postgres"))]
#[derive(Debug)]
pub struct NoPostgres<'t>(PhantomData<&'t ()>);

/// What a Postgres client a [`Db`] runs on is; none without the postgres
/// feature.
#[cfg(not(feature = "postgres"))]
pub trait PgClient: Sync {}
#[cfg(not(feature = "postgres"))]
impl PgClient for NoPostgres<'_> {}
/// A client the core's statements run on; none without the postgres
/// feature.
#[cfg(not(feature = "postgres"))]
pub trait PgCore: PgClient {}
#[cfg(not(feature = "postgres"))]
impl PgCore for NoPostgres<'_> {}

/// A pool's connection, the client a [`StoreClient`] hands out.
#[cfg(feature = "postgres")]
pub type PoolClient = postgres::deadpool_postgres::Client;
/// A pool's connection; none without the postgres feature.
#[cfg(not(feature = "postgres"))]
pub type PoolClient = NoPostgres<'static>;
/// A transaction on a pool's connection, the client a [`StoreTx`] hands
/// out.
#[cfg(feature = "postgres")]
pub type PoolTransaction<'t> = postgres::deadpool_postgres::Transaction<'t>;
/// A transaction; none without the postgres feature.
#[cfg(not(feature = "postgres"))]
pub type PoolTransaction<'t> = NoPostgres<'t>;

/// The repositories a transaction hands out, as a callback of the app
/// (a reply action, an agent's tool) is given them.
pub type TxRepositories<'a, 't> = StoreRepositories<'a, PoolTransaction<'t>>;

/// A database's tables on either dialect.
#[derive(Clone)]
pub enum Store {
    #[cfg(feature = "postgres")]
    Postgres(postgres::Tables),
    #[cfg(feature = "sqlite")]
    Sqlite(sqlite::Tables),
}

impl std::fmt::Debug for Store {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(if self.is_sqlite() {
            "Store::Sqlite"
        } else {
            "Store::Postgres"
        })
    }
}

#[cfg(feature = "postgres")]
impl From<postgres::Tables> for Store {
    fn from(tables: postgres::Tables) -> Self {
        Store::Postgres(tables)
    }
}

#[cfg(feature = "sqlite")]
impl From<sqlite::Tables> for Store {
    fn from(tables: sqlite::Tables) -> Self {
        Store::Sqlite(tables)
    }
}

impl Store {
    /// The definition of the database's tables.
    pub fn definition(&self) -> Result<&'static Definition, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Store::Postgres(tables) => tables.definition(),
            #[cfg(feature = "sqlite")]
            Store::Sqlite(tables) => tables.definition(),
        }
    }

    /// The keys of the database's `Encrypted<T>` fields, when given.
    pub fn keys(&self) -> Option<&Arc<dyn FieldKeys>> {
        match self {
            #[cfg(feature = "postgres")]
            Store::Postgres(tables) => tables.keys(),
            #[cfg(feature = "sqlite")]
            Store::Sqlite(tables) => tables.keys(),
        }
    }

    /// Whether the database is a SQLite file.
    pub fn is_sqlite(&self) -> bool {
        #[cfg(feature = "sqlite")]
        if matches!(self, Store::Sqlite(_)) {
            return true;
        }
        false
    }

    /// The Postgres tables, on Postgres.
    #[cfg(feature = "postgres")]
    pub fn postgres(&self) -> Option<&postgres::Tables> {
        match self {
            Store::Postgres(tables) => Some(tables),
            #[cfg(feature = "sqlite")]
            Store::Sqlite(_) => None,
        }
    }

    /// The SQLite tables, on a SQLite file.
    #[cfg(feature = "sqlite")]
    pub fn sqlite(&self) -> Option<&sqlite::Tables> {
        match self {
            Store::Sqlite(tables) => Some(tables),
            #[cfg(feature = "postgres")]
            Store::Postgres(_) => None,
        }
    }

    /// The task's tenant (#923), which the tenant layer or a queue's worker
    /// sets, where the database holds a tenant's tables; none where it holds
    /// none, whose reads need neither. What [`in_task_tenant`] reads in.
    pub(crate) fn task_tenant(&self) -> Result<Option<TenantContext>, Error> {
        let definition = self.definition()?;
        Ok(crate::tenancy::current_tenant()
            .filter(|_| definition.tables.iter().any(|table| table.tenant_scoped)))
    }

    /// `tenant`, where the database holds a tenant's tables, and none where
    /// it holds none.
    pub(crate) fn tenant_to_set<'t>(
        &self,
        tenant: Option<&'t TenantContext>,
    ) -> Result<Option<&'t TenantContext>, Error> {
        let definition = self.definition()?;
        Ok(tenant.filter(|_| definition.tables.iter().any(|table| table.tenant_scoped)))
    }

    /// Runs `operation` for `principal` in a transaction of its own
    /// ([`postgres::Tables::serve`], [`sqlite::Tables::serve`]).
    pub(crate) async fn serve(
        &self,
        operation: &'static TableOperation,
        principal: Option<Principal>,
        request: TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        match self {
            #[cfg(feature = "postgres")]
            Store::Postgres(tables) => tables.serve(operation, principal, request).await,
            #[cfg(feature = "sqlite")]
            Store::Sqlite(tables) => tables.serve(operation, principal, request).await,
        }
    }

    /// A connection of the pool, or the file.
    pub async fn client(&self) -> Result<StoreClient, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Store::Postgres(tables) => tables
                .pool()
                .get()
                .await
                .map(StoreClient::Postgres)
                .map_err(|err| Error::Database(format!("the database is unreachable: {err}"))),
            #[cfg(feature = "sqlite")]
            Store::Sqlite(tables) => Ok(StoreClient::Sqlite(Arc::clone(tables.database()))),
        }
    }
}

/// Runs a read of a [`Store`] in the task's tenant (#923): the answer of
/// `$read`, over `$db` and the tenant `$tenant`, if any. On Postgres
/// row-level security reads the tenant of the transaction a statement runs
/// in, so a read in a tenant is one's; on SQLite the statements name the
/// tenant, and a transaction would hold the file's write lock.
macro_rules! in_task_tenant {
    ($store:expr, |$db:ident, $tenant:ident| $read:expr) => {{
        let store: &$crate::orm::store::Store = $store;
        let current = store.task_tenant()?;
        $crate::orm::store::in_tenant!(store, current.as_ref(), |$db, $tenant| $read)
    }};
}
pub(crate) use in_task_tenant;

/// [`in_task_tenant`], in the tenant `$of` names, which counts where the
/// database holds a tenant's tables: a request's, where no task has it yet.
macro_rules! in_tenant {
    ($store:expr, $of:expr, |$db:ident, $tenant:ident| $read:expr) => {{
        let store: &$crate::orm::store::Store = $store;
        let current = store.tenant_to_set($of)?;
        let mut client = store.client().await?;
        match current.filter(|_| !store.is_sqlite()) {
            Some(tenant) => {
                let tx = client.transaction_in_tenant(tenant).await?;
                let read = {
                    let ($db, $tenant) = (tx.db(), Some(tenant));
                    $read
                };
                tx.commit().await?;
                read
            }
            None => {
                let ($db, $tenant) = (client.db(), current);
                $read
            }
        }
    }};
}
pub(crate) use in_tenant;

/// A connection of a Postgres pool, or a SQLite file.
#[allow(clippy::large_enum_variant)]
pub enum StoreClient {
    #[cfg(feature = "postgres")]
    Postgres(PoolClient),
    #[cfg(feature = "sqlite")]
    Sqlite(Arc<Database>),
}

impl StoreClient {
    /// The client as its statements run on it: each its own on SQLite.
    pub fn db(&self) -> Db<'_, PoolClient> {
        match self {
            #[cfg(feature = "postgres")]
            StoreClient::Postgres(client) => Db::Postgres(client),
            #[cfg(feature = "sqlite")]
            StoreClient::Sqlite(database) => Db::Sqlite(LiteDb::Auto(database), PhantomData),
        }
    }

    /// A transaction: a Postgres one, or a held write of the file.
    pub async fn transaction(&mut self) -> Result<StoreTx<'_>, Error> {
        match self {
            #[cfg(feature = "postgres")]
            StoreClient::Postgres(client) => client
                .transaction()
                .await
                .map(StoreTx::Postgres)
                .map_err(|err| postgres::failure("BEGIN", &err)),
            #[cfg(feature = "sqlite")]
            StoreClient::Sqlite(database) => {
                Ok(StoreTx::Sqlite(database.begin_async().await?, PhantomData))
            }
        }
    }

    /// Starts a transaction and applies Postgres `SET LOCAL app.tenant_id` for
    /// `tenant` before returning (#923).
    pub async fn transaction_in_tenant(
        &mut self,
        tenant: &TenantContext,
    ) -> Result<StoreTx<'_>, Error> {
        let tx = self.transaction().await?;
        tx.apply_tenant(tenant).await?;
        Ok(tx)
    }
}

/// A transaction: on Postgres, on a pool's connection; on SQLite, a held
/// write.
pub enum StoreTx<'a> {
    #[cfg(feature = "postgres")]
    Postgres(PoolTransaction<'a>),
    #[cfg(feature = "sqlite")]
    Sqlite(HeldWrite, PhantomData<&'a ()>),
}

impl<'a> StoreTx<'a> {
    /// Applies transaction-local tenant settings (`SET LOCAL app.tenant_id`) on
    /// Postgres; no-op on SQLite (#923).
    pub async fn apply_tenant(&self, tenant: &TenantContext) -> Result<(), Error> {
        match self {
            #[cfg(feature = "postgres")]
            StoreTx::Postgres(tx) => {
                let session = Session::default().with_tenant(tenant.clone());
                postgres::apply_tenant_local(tx, &session).await
            }
            #[cfg(feature = "sqlite")]
            StoreTx::Sqlite(_, _) => {
                let _ = tenant;
                Ok(())
            }
        }
    }

    /// Applies transaction-local system bypass (`SET LOCAL app.tenant_bypass = 'on'`)
    /// on Postgres; no-op on SQLite (#923).
    pub async fn apply_system_bypass(&self) -> Result<(), Error> {
        match self {
            #[cfg(feature = "postgres")]
            StoreTx::Postgres(tx) => {
                let session = Session::default().with_system_bypass(true);
                postgres::apply_tenant_local(tx, &session).await
            }
            #[cfg(feature = "sqlite")]
            StoreTx::Sqlite(_, _) => Ok(()),
        }
    }
    /// The transaction as its statements run in it.
    pub fn db(&self) -> Db<'_, PoolTransaction<'a>> {
        match self {
            #[cfg(feature = "postgres")]
            StoreTx::Postgres(tx) => Db::Postgres(tx),
            #[cfg(feature = "sqlite")]
            StoreTx::Sqlite(held, _) => Db::Sqlite(LiteDb::Held(held), PhantomData),
        }
    }

    /// Commits it.
    pub async fn commit(self) -> Result<(), Error> {
        match self {
            #[cfg(feature = "postgres")]
            StoreTx::Postgres(tx) => tx
                .commit()
                .await
                .map_err(|err| postgres::failure("COMMIT", &err)),
            #[cfg(feature = "sqlite")]
            StoreTx::Sqlite(held, _) => held.commit(),
        }
    }
}

/// A parameter for a statement shared by the two store drivers.
#[derive(Clone, Debug, PartialEq)]
pub(crate) enum SqlValue {
    Text(Option<String>),
    Int(Option<i64>),
    Float(Option<f64>),
}

#[cfg(feature = "postgres")]
fn postgres_values(values: &[SqlValue]) -> Vec<&(dyn tokio_postgres::types::ToSql + Sync)> {
    values
        .iter()
        .map(|value| match value {
            SqlValue::Text(text) => text as &(dyn tokio_postgres::types::ToSql + Sync),
            SqlValue::Int(number) => number,
            SqlValue::Float(number) => number,
        })
        .collect()
}

#[cfg(feature = "sqlite")]
fn sqlite_values(values: &[SqlValue]) -> Vec<&dyn rusqlite::ToSql> {
    values
        .iter()
        .map(|value| match value {
            SqlValue::Text(text) => text as &dyn rusqlite::ToSql,
            SqlValue::Int(number) => number,
            SqlValue::Float(number) => number,
        })
        .collect()
}

/// A borrowed driver row. Statements project the same column types on
/// both databases. A bad projection is an ordinary, fallible store read.
pub(crate) enum SqlRow<'a> {
    #[cfg(feature = "postgres")]
    Postgres(&'a tokio_postgres::Row),
    #[cfg(feature = "sqlite")]
    Sqlite(&'a rusqlite::Row<'a>),
}

// Only require the decoding traits of the drivers compiled into the runtime.
macro_rules! row_get {
    ($($bounds:tt)+) => {
        pub(crate) fn get<T: $($bounds)+>(&self, index: usize) -> Result<T, Error> {
            match self {
                #[cfg(feature = "postgres")]
                Self::Postgres(row) => row.try_get(index).map_err(|err| postgres::failure("read a column", &err)),
                #[cfg(feature = "sqlite")]
                Self::Sqlite(row) => row.get(index).map_err(|err| sqlite::failure("read a column", &err)),
            }
        }
    };
}

impl SqlRow<'_> {
    #[cfg(all(feature = "postgres", feature = "sqlite"))]
    row_get!(tokio_postgres::types::FromSqlOwned + rusqlite::types::FromSql);
    #[cfg(all(feature = "postgres", not(feature = "sqlite")))]
    row_get!(tokio_postgres::types::FromSqlOwned);
    #[cfg(all(feature = "sqlite", not(feature = "postgres")))]
    row_get!(rusqlite::types::FromSql);
}

#[cfg(feature = "postgres")]
async fn postgres_query<T>(
    client: &impl PgClient,
    sql: &str,
    values: &[SqlValue],
    mut map: impl FnMut(&SqlRow<'_>) -> Result<T, Error> + Send,
) -> Result<Vec<T>, Error> {
    let failed = |err| postgres::failure("run a query", &err);
    let statement = client.prepare_cached(sql).await.map_err(failed)?;
    let rows = client
        .query(&statement, &postgres_values(values))
        .await
        .map_err(failed)?;
    rows.iter().map(|row| map(&SqlRow::Postgres(row))).collect()
}

#[cfg(feature = "sqlite")]
pub(crate) fn sqlite_query<T>(
    connection: &Connection,
    sql: &str,
    values: &[SqlValue],
    mut map: impl FnMut(&SqlRow<'_>) -> Result<T, Error>,
) -> Result<Vec<T>, Error> {
    let failed = |err| sqlite::failure("run a query", &err);
    let mut statement = connection.prepare_cached(sql).map_err(failed)?;
    let mut rows = statement
        .query(sqlite_values(values).as_slice())
        .map_err(failed)?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(failed)? {
        out.push(map(&SqlRow::Sqlite(row))?);
    }
    Ok(out)
}

#[cfg(feature = "sqlite")]
pub(crate) fn sqlite_execute(
    connection: &Connection,
    sql: &str,
    values: &[SqlValue],
) -> Result<u64, Error> {
    connection
        .prepare_cached(sql)
        .and_then(|mut statement| statement.execute(sqlite_values(values).as_slice()))
        .map(|changed| changed as u64)
        .map_err(|err| sqlite::failure("run a statement", &err))
}

impl StoreTx<'_> {
    /// Runs a statement and answers how many rows it changed.
    pub(crate) async fn execute(&self, sql: &str, values: &[SqlValue]) -> Result<u64, Error> {
        self.db().execute(sql, values).await
    }

    /// Reads or writes with RETURNING on the caller's existing transaction.
    /// The mapper can borrow local state because the connection is held.
    pub(crate) async fn query<T: Send>(
        &self,
        sql: &str,
        values: &[SqlValue],
        map: impl FnMut(&SqlRow<'_>) -> Result<T, Error> + Send,
    ) -> Result<Vec<T>, Error> {
        match self {
            #[cfg(feature = "postgres")]
            StoreTx::Postgres(tx) => postgres_query(tx, sql, values, map).await,
            #[cfg(feature = "sqlite")]
            StoreTx::Sqlite(held, _) => held.with(|conn| sqlite_query(conn, sql, values, map)),
        }
    }

    /// The rows of a statement that answers one column of text.
    pub(crate) async fn texts(&self, sql: &str, values: &[SqlValue]) -> Result<Vec<String>, Error> {
        self.query(sql, values, |row| row.get(0)).await
    }

    /// Runs a table operation of `store` for `principal` in a savepoint of
    /// the transaction, which goes on when the operation refuses.
    pub(crate) async fn serve(
        &self,
        store: &Store,
        operation: &TableOperation,
        principal: Option<&Principal>,
        request: &TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        match (self, store) {
            #[cfg(feature = "postgres")]
            (StoreTx::Postgres(tx), Store::Postgres(tables)) => {
                let point = |sql: &'static str| async move {
                    tx.batch_execute(sql)
                        .await
                        .map_err(|err| postgres::failure(sql, &err))
                };
                point("SAVEPOINT table_operation").await?;
                let served = tables.serve_on(tx, operation, principal, request).await;
                match &served {
                    Ok(_) => point("RELEASE SAVEPOINT table_operation").await?,
                    // The transaction is over, and is run again whole.
                    Err(err) if crate::batch::is_database_busy(err) => {}
                    Err(_) => {
                        point("ROLLBACK TO SAVEPOINT table_operation; RELEASE SAVEPOINT table_operation")
                            .await?;
                    }
                }
                served
            }
            #[cfg(feature = "sqlite")]
            (StoreTx::Sqlite(held, _), Store::Sqlite(tables)) => held.with(|connection| {
                sqlite::in_savepoint(connection, "table_operation", |inner| {
                    tables.serve_on(inner, operation, principal, request)
                })
            }),
            #[cfg(all(feature = "postgres", feature = "sqlite"))]
            _ => Err(ApiError::internal(
                "the transaction is of another database than the store's",
            )),
        }
    }
}

/// Where a SQLite statement runs: a reading connection or a held write of
/// its own (a client outside a transaction), or a held write. Both are
/// shared across a task's awaits, so a part's futures stay `Send`; work
/// in a caller's own rusqlite transaction goes through the parts' `_sqlite`
/// members, which take its connection.
#[cfg(feature = "sqlite")]
#[derive(Clone, Copy)]
pub enum LiteDb<'c> {
    Auto(&'c Arc<Database>),
    Held(&'c HeldWrite),
}

#[cfg(feature = "sqlite")]
impl LiteDb<'_> {
    /// Runs `work` where the statements run: a write's on the writing
    /// connection, in a transaction of its own outside a held write. A
    /// SQLite statement never waits, so it runs at once; a write outside a
    /// held write waits its turn for the writing connection, up to the
    /// file's busy timeout.
    fn run<T, E: From<Error>>(
        self,
        write: bool,
        work: impl FnOnce(&Connection) -> Result<T, E>,
    ) -> Result<T, E> {
        match self {
            LiteDb::Auto(database) if write => database.write(work),
            LiteDb::Auto(database) => database.read(work),
            LiteDb::Held(held) => held.with(work),
        }
    }
}

/// A client a part's statements run on: a Postgres client, or where a
/// SQLite statement runs.
pub enum Db<'c, C> {
    #[cfg(feature = "postgres")]
    Postgres(&'c C),
    #[cfg(feature = "sqlite")]
    Sqlite(LiteDb<'c>, PhantomData<fn() -> C>),
}

impl<C> Clone for Db<'_, C> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<C> Copy for Db<'_, C> {}

/// What converts into a [`Db`]: a Db, or a Postgres client.
pub trait IntoDb<'c> {
    type Client: PgClient + 'c;
    fn into_db(self) -> Db<'c, Self::Client>;
}

/// The future of a part's method that takes an [`IntoDb`]: the client is
/// converted before the future is built, and the future is boxed, so a
/// caller's own `Send` future (an `async_trait` method's) holds no
/// `IntoDb` bound, whose lifetime rustc cannot prove `Send` for every
/// lifetime there.
pub type DbFuture<'a, T> = std::pin::Pin<Box<dyn std::future::Future<Output = T> + Send + 'a>>;

impl<'c, C: PgClient + 'c> IntoDb<'c> for Db<'c, C> {
    type Client = C;
    fn into_db(self) -> Db<'c, C> {
        self
    }
}

#[cfg(feature = "postgres")]
impl<'c, C: PgClient> IntoDb<'c> for &'c C {
    type Client = C;
    fn into_db(self) -> Db<'c, C> {
        Db::Postgres(self)
    }
}

/// The wall time of `at` in `zone` (an IANA name), its minutes of the day,
/// its second and its date, by the zone database the runtime bundles.
#[cfg(feature = "sqlite")]
pub fn wall_in_zone(at: SystemTime, zone: &str) -> Result<(u32, u32, String), Error> {
    let timestamp = jiff::Timestamp::try_from(at)
        .map_err(|err| Error::Invalid(format!("the time {at:?}: {err}")))?;
    let tz = jiff::tz::TimeZone::get(zone)
        .map_err(|err| Error::Invalid(format!("the time zone {zone}: {err}")))?;
    let civil = timestamp.to_zoned(tz).datetime();
    Ok((
        u32::try_from(civil.hour()).unwrap_or(0) * 60 + u32::try_from(civil.minute()).unwrap_or(0),
        u32::try_from(civil.second()).unwrap_or(0),
        format!(
            "{:04}-{:02}-{:02}",
            civil.year(),
            civil.month(),
            civil.day()
        ),
    ))
}

impl<'c, C: PgClient> Db<'c, C> {
    /// Whether the statements run on SQLite.
    pub fn is_sqlite(self) -> bool {
        #[cfg(feature = "sqlite")]
        if matches!(self, Db::Sqlite(..)) {
            return true;
        }
        false
    }

    /// The repositories of `definition` over the client, acting as no
    /// one.
    pub fn repositories(
        self,
        definition: &'c Definition,
    ) -> Result<StoreRepositories<'c, C>, Error> {
        let inner = match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                Inner::Postgres(postgres::Repositories::new(client, definition)?)
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => {
                if definition.dialect != super::Dialect::Sqlite {
                    return Err(Error::Definition(format!(
                        "the ORM's definition is {}'s, and the database is a SQLite file: open its sqlite::Tables with the types crate's orm::sqlite_definition",
                        definition.dialect
                    )));
                }
                Inner::Sqlite(
                    LiteRepos {
                        db: lite,
                        definition,
                        session: Session::default(),
                        rules: None,
                    },
                    PhantomData,
                )
            }
        };
        Ok(StoreRepositories { db: self, inner })
    }

    /// Runs a statement on this connection. On SQLite a standalone
    /// write takes the file's writer on the blocking pool.
    pub(crate) async fn execute(self, sql: &str, values: &[SqlValue]) -> Result<u64, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let failed = |err| postgres::failure("run a statement", &err);
                let statement = client.prepare_cached(sql).await.map_err(failed)?;
                client
                    .execute(&statement, &postgres_values(values))
                    .await
                    .map_err(failed)
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(LiteDb::Auto(db), _) => {
                let (sql, args) = (sql.to_owned(), values.to_vec());
                db.write_async(move |conn| sqlite_execute(conn, &sql, &args))
                    .await
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(LiteDb::Held(held), _) => {
                held.with(|conn| sqlite_execute(conn, sql, values))
            }
        }
    }

    /// A standalone read uses a reading connection. For writes with
    /// RETURNING, use a transaction to keep the SQLite writer.
    pub(crate) async fn query<T: Send + 'static>(
        self,
        sql: &str,
        values: &[SqlValue],
        map: impl FnMut(&SqlRow<'_>) -> Result<T, Error> + Send + 'static,
    ) -> Result<Vec<T>, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => postgres_query(client, sql, values, map).await,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(LiteDb::Auto(db), _) => {
                let (sql, args) = (sql.to_owned(), values.to_vec());
                db.read_async(move |conn| sqlite_query(conn, &sql, &args, map))
                    .await
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(LiteDb::Held(held), _) => {
                held.with(|conn| sqlite_query(conn, sql, values, map))
            }
        }
    }

    /// The rows of a statement that answers one column of text.
    pub(crate) async fn texts(self, sql: &str, values: &[SqlValue]) -> Result<Vec<String>, Error> {
        self.query(sql, values, |row| row.get(0)).await
    }

    /// The Postgres client the statements run on; `None` on SQLite.
    #[cfg(feature = "postgres")]
    pub(crate) fn postgres_client(self) -> Option<&'c C> {
        match self {
            Db::Postgres(client) => Some(client),
            #[cfg(feature = "sqlite")]
            Db::Sqlite(..) => None,
        }
    }

    /// Runs `work` on the SQLite connection a read runs on: the held
    /// write's, in its transaction, or a reading connection of the file;
    /// `None` on Postgres.
    #[cfg(feature = "sqlite")]
    pub(crate) fn sqlite_read<T, E: From<Error>>(
        self,
        work: impl FnOnce(&Connection) -> Result<T, E>,
    ) -> Option<Result<T, E>> {
        match self {
            Db::Sqlite(lite, _) => Some(lite.run(false, work)),
            #[cfg(feature = "postgres")]
            Db::Postgres(_) => None,
        }
    }

    /// Writes `message` into `queue` on the client, in its transaction
    /// when it is one, due once `delay` has passed (D80).
    pub async fn enqueue<M: Serialize + Sync + ?Sized>(
        self,
        queue: &QueueDefinition,
        message: &M,
        delay: Duration,
    ) -> Result<(), QueueError> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => crate::queue::enqueue_in(client, queue, message, delay).await,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => lite
                .run(true, |connection| {
                    crate::queue::sqlite::enqueue_sqlite_in(connection, queue, message, delay)
                        .map_err(Queued)
                })
                .map_err(|Queued(err)| err),
        }
    }

    /// Writes `message` into a `@tenantScoped` `queue` stamped with `tenant`,
    /// due once `delay` has passed (#923).
    pub async fn enqueue_in_tenant<M: Serialize + Sync + ?Sized>(
        self,
        queue: &QueueDefinition,
        message: &M,
        delay: Duration,
        tenant: &TenantContext,
    ) -> Result<(), QueueError> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                crate::queue::enqueue_in_tenant_delayed(client, queue, message, delay, tenant).await
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => lite
                .run(true, |connection| {
                    crate::queue::sqlite::enqueue_sqlite_in_tenant_delayed(
                        connection, queue, message, delay, tenant,
                    )
                    .map_err(Queued)
                })
                .map_err(|Queued(err)| err),
        }
    }

    /// Runs `sql`, statements of no parameters and no rows: a savepoint,
    /// its release or its rollback.
    pub async fn batch_execute(self, sql: &str) -> Result<(), Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => client
                .batch_execute(sql)
                .await
                .map_err(|err| postgres::failure(sql, &err)),
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => lite.run(true, |connection| {
                connection
                    .execute_batch(sql)
                    .map_err(|err| sqlite::failure(sql, &err))
            }),
        }
    }

    /// The active grants `filter` reads (D156), as the system.
    pub async fn active_grants(
        self,
        definition: &Definition,
        filter: &ActiveGrantsFilter,
    ) -> Result<Vec<Values>, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => crate::access::active_grants(client, definition, filter).await,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => lite.run(false, |connection| {
                crate::access::sqlite::active_grants(connection, definition, filter)
            }),
        }
    }

    /// Why `grant` is not active at `now`, or none when it is (D156).
    pub async fn grant_ended(
        self,
        definition: &Definition,
        grant: &Values,
        now: SystemTime,
    ) -> Result<Option<&'static str>, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                crate::access::grant_ended(client, definition, grant, now).await
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => lite.run(false, |connection| {
                crate::access::sqlite::grant_ended(connection, definition, grant, now)
            }),
        }
    }

    /// Revokes the grant `id` at `at`, as the system.
    pub async fn revoke_grant(
        self,
        definition: &Definition,
        id: &str,
        at: SystemTime,
    ) -> Result<(), Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => crate::access::revoke_grant(client, definition, id, at).await,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(lite, _) => lite.run(true, |connection| {
                crate::access::sqlite::revoke_grant(connection, definition, id, at)
            }),
        }
    }

    /// The wall time of `at` in `zone`: its minutes of the day, its
    /// second and its date. Postgres reads its own zone database; on
    /// SQLite the runtime's bundled one does.
    pub async fn wall_of(self, at: SystemTime, zone: &str) -> Result<(u32, u32, String), Error> {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let at = super::rfc3339_millis(at);
                let sql = "SELECT to_char(($1::text)::timestamptz AT TIME ZONE $2::text, 'HH24:MI:SS YYYY-MM-DD')";
                let row = client
                    .query_one(sql, &[&at, &zone])
                    .await
                    .map_err(|err| postgres::failure(sql, &err))?;
                let wall: String = row.get(0);
                let (time, date) = wall.split_once(' ').unwrap_or((&wall, ""));
                let parts: Vec<u32> = time.split(':').filter_map(|p| p.parse().ok()).collect();
                let (hour, minute, second) = (
                    parts.first().copied().unwrap_or(0),
                    parts.get(1).copied().unwrap_or(0),
                    parts.get(2).copied().unwrap_or(0),
                );
                Ok((hour * 60 + minute, second, date.to_owned()))
            }
            #[cfg(feature = "sqlite")]
            Db::Sqlite(..) => wall_in_zone(at, zone),
        }
    }
}

/// A queue's error carried through a SQLite run, whose errors convert
/// from the ORM's.
#[cfg(feature = "sqlite")]
struct Queued(QueueError);

#[cfg(feature = "sqlite")]
impl From<Error> for Queued {
    fn from(err: Error) -> Self {
        Queued(QueueError::Failed(err.to_string()))
    }
}

/// The SQLite repositories' settings, which open them on each statement's
/// connection.
#[cfg(feature = "sqlite")]
#[doc(hidden)]
pub struct LiteRepos<'c> {
    db: LiteDb<'c>,
    definition: &'c Definition,
    session: Session<'c>,
    rules: Option<&'c dyn sqlite::Rules>,
}

#[cfg(feature = "sqlite")]
impl LiteRepos<'_> {
    fn run<T>(
        &self,
        write: bool,
        work: impl FnOnce(&sqlite::Repositories<'_>) -> Result<T, Error>,
    ) -> Result<T, Error> {
        self.db.run(write, |connection| {
            let mut repositories = sqlite::Repositories::new(connection, self.definition)?
                .with_session(self.session.clone());
            if let Some(rules) = self.rules {
                repositories = repositories.with_rules(rules);
            }
            work(&repositories)
        })
    }
}

enum Inner<'c, C> {
    #[cfg(feature = "postgres")]
    Postgres(postgres::Repositories<'c, C>),
    #[cfg(feature = "sqlite")]
    Sqlite(LiteRepos<'c>, PhantomData<fn() -> C>),
}

/// The repositories of a database on a [`Db`], acting as a user or as no
/// one: the Postgres repositories' members, on either dialect.
pub struct StoreRepositories<'c, C> {
    db: Db<'c, C>,
    inner: Inner<'c, C>,
}

/// Changes the repositories on either dialect: `$pg` the Postgres
/// repositories `$r`, `$lite` the SQLite session `$s`.
macro_rules! edit {
    ($self:ident, |$r:ident| $pg:expr, |$s:ident, $d:ident| $lite:expr) => {{
        $self.inner = match $self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres($r) => Inner::Postgres($pg),
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(mut repositories, marker) => {
                let $d = repositories.definition;
                let $s = &mut repositories.session;
                $lite;
                Inner::Sqlite(repositories, marker)
            }
        };
        $self
    }};
}

impl<C: PgClient> SystemRows for StoreRepositories<'_, C> {
    fn definition(&self) -> &Definition {
        StoreRepositories::definition(self)
    }

    fn tenant(&self) -> Option<&TenantContext> {
        self.session().tenant.as_ref()
    }

    async fn find_system(&self, table: &str, filter: &Values) -> Result<Option<Values>, Error> {
        let system = Self::of(self)?.system_in(self.session().tenant.as_ref());
        let found = system
            .table(table)?
            .find_one(Some(filter), &FindOptions::default())
            .await;
        match found {
            Err(Error::NoTenant(_)) => Ok(None),
            found => found,
        }
    }
}

impl<'c, C: PgClient> StoreRepositories<'c, C> {
    /// Repositories over the same client and keys, with no session.
    fn of(other: &Self) -> Result<Self, Error> {
        let mut repositories = other.db.repositories(other.definition())?;
        if let Some(keys) = other.session().keys {
            repositories = repositories.with_keys(keys);
        }
        Ok(repositories)
    }

    /// The repositories acting as `user` (D87); `None` acts as no one.
    #[must_use]
    pub fn acting(mut self, user: Option<String>) -> Self {
        edit!(self, |r| r.acting(user), |s, _d| s.user = user)
    }

    /// The repositories acting as the database's system actor (D87),
    /// which reads every row (D156) and enables `system_bypass` (#923).
    #[must_use]
    pub fn as_system(mut self) -> Self {
        edit!(self, |r| r.as_system(), |s, d| {
            s.user = Some(d.system_actor_id().to_owned());
            s.access = None;
            s.system_bypass = true;
        })
    }

    /// The repositories acting as the system actor in `tenant`'s rows alone
    /// (#923), as what runs for a request reads: with no tenant they refuse
    /// a tenant's table ([`Error::NoTenant`]), and never bypass row-level
    /// security, as [`StoreRepositories::as_system`] does.
    #[must_use]
    pub(crate) fn system_in(self, tenant: Option<&TenantContext>) -> Self {
        let mut system = self.as_system();
        edit!(system, |r| r.system_in(tenant), |s, _d| {
            s.system_bypass = false;
            s.tenant = tenant.cloned();
        })
    }

    /// The task's tenant (#923), where the database holds a tenant's tables.
    fn task_tenant(&self) -> Option<TenantContext> {
        crate::tenancy::current_tenant().filter(|_| {
            let tables = &self.definition().tables;
            tables.iter().any(|table| table.tenant_scoped)
        })
    }

    /// The repositories acting as the system actor in the task's tenant
    /// (#923), as the notifier, the agent dispatcher and the inbound path
    /// keep their own rows. With no tenant they refuse a tenant's table on
    /// Postgres ([`Error::NoTenant`]), whose bypass a transaction would
    /// carry to every statement after; on SQLite, which has no policies,
    /// they read as [`StoreRepositories::as_system`] does.
    #[must_use]
    pub(crate) fn system_of_task(self) -> Self {
        let tenant = self.task_tenant();
        if tenant.is_none() && self.db.is_sqlite() {
            return self.as_system();
        }
        self.system_in(tenant.as_ref())
    }

    /// The repositories in the task's tenant, if any (#923).
    #[must_use]
    pub(crate) fn in_tenant_of_task(self) -> Self {
        match self.task_tenant() {
            Some(tenant) => self.with_tenant(tenant),
            None => self,
        }
    }

    /// Scopes the repositories to `tenant` for `@tenantScoped` tables and
    /// Postgres `SET LOCAL app.tenant_id` (#923).
    #[must_use]
    pub fn with_tenant(mut self, tenant: TenantContext) -> Self {
        edit!(self, |r| r.with_tenant(tenant), |s, _d| s.tenant =
            Some(tenant))
    }

    /// The repositories keeping every read and write to what `caller`
    /// sees (D156).
    #[must_use]
    pub fn with_access(mut self, caller: AccessCaller) -> Self {
        edit!(self, |r| r.with_access(caller), |s, _d| s.access =
            Some(caller))
    }

    /// The repositories with the keys of the database's `Encrypted<T>`
    /// fields (D85).
    #[must_use]
    pub fn with_keys(mut self, keys: &'c dyn FieldKeys) -> Self {
        edit!(self, |r| r.with_keys(keys), |s, _d| s.keys = Some(keys))
    }

    /// The repositories running each behavior's command as `caller`
    /// (D103).
    #[must_use]
    pub fn with_caller(mut self, caller: Caller) -> Self {
        edit!(self, |r| r.with_caller(caller), |s, _d| s.caller =
            Some(caller))
    }

    /// The client the repositories run on.
    pub fn db(&self) -> Db<'c, C> {
        self.db
    }

    /// The definition of the database the repositories serve.
    pub fn definition(&self) -> &'c Definition {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => repositories.definition(),
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.definition,
        }
    }

    /// The session the repositories act in.
    pub fn session(&self) -> &Session<'c> {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => repositories.session(),
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => &repositories.session,
        }
    }

    /// The repository of the table type `name`.
    pub fn table(&self, name: &str) -> Result<StoreRepository<'_, C>, Error> {
        Ok(match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => StoreRepository::Postgres(repositories.table(name)?),
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => StoreRepository::Sqlite(
                repositories,
                repositories.definition.table(name)?,
                PhantomData,
            ),
        })
    }

    /// The active grants `filter` reads (D156) through the repositories as
    /// they are: the system's, in the tenant they are kept to (#923).
    pub(crate) async fn active_grants(
        &self,
        filter: &ActiveGrantsFilter,
    ) -> Result<Vec<Values>, Error> {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                crate::access::active_grants_as(repositories, filter).await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.run(false, |r| {
                crate::access::sqlite::active_grants_as(r, filter)
            }),
        }
    }

    /// Why `grant` is not active at `now`, or none when it is (D156), its
    /// target read through the repositories as they are.
    pub(crate) async fn grant_ended(
        &self,
        grant: &Values,
        now: SystemTime,
    ) -> Result<Option<&'static str>, Error> {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                crate::access::grant_ended_as(repositories, grant, now).await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.run(false, |r| {
                crate::access::sqlite::grant_ended_as(r, grant, now)
            }),
        }
    }

    /// Revokes the grant `id` at `at` through the repositories as they are.
    pub(crate) async fn revoke_grant(&self, id: &str, at: SystemTime) -> Result<(), Error> {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                crate::access::revoke_grant_as(repositories, id, at).await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => {
                repositories.run(true, |r| crate::access::sqlite::revoke_grant_as(r, id, at))
            }
        }
    }

    /// Makes a grant (D156) and its token, written through the
    /// repositories as they are.
    pub async fn issue_grant(&self, input: &IssueGrant) -> Result<IssuedGrant, Error> {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => crate::access::issue_grant(repositories, input).await,
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => {
                repositories.run(true, |r| crate::access::sqlite::issue_grant(r, input))
            }
        }
    }
}

impl<C: PgClient> StoreRepositories<'_, C> {
    /// Runs the MCP search tool (D155) as the repositories read: on SQLite
    /// over the FTS5 table beside the index (D186).
    pub async fn call_search_tool(
        &self,
        principal: Option<&crate::auth::Principal>,
        args: &serde_json::Map<String, Value>,
        options: &super::search_tables::SearchOptions,
    ) -> Result<super::search_tables::SearchResult, Error> {
        match &self.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                super::search_tables::call_search_tool(repositories, principal, args, options).await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.run(false, |r| {
                super::search_tables::sqlite::call_search_tool(r, principal, args, options)
            }),
        }
    }
}

impl<'c, 't> StoreRepositories<'c, PoolTransaction<'t>> {
    /// The repositories running the behaviors of the tables that compose
    /// them through `store`'s core (D103): a transaction's.
    #[must_use]
    pub fn with_rules_of(mut self, store: &'c Store) -> Self {
        self.inner = match (self.inner, store) {
            #[cfg(feature = "postgres")]
            (Inner::Postgres(repositories), Store::Postgres(tables)) => {
                Inner::Postgres(match tables.rules() {
                    Some(rules) => repositories.with_rules(rules.as_ref()),
                    None => repositories,
                })
            }
            #[cfg(feature = "sqlite")]
            (Inner::Sqlite(mut repositories, marker), Store::Sqlite(tables)) => {
                repositories.rules = tables
                    .rules()
                    .map(|rules| rules.as_ref() as &dyn sqlite::Rules);
                Inner::Sqlite(repositories, marker)
            }
            #[cfg(all(feature = "postgres", feature = "sqlite"))]
            (inner, _) => inner,
        };
        self
    }
}

impl<'c, C: PgCore> StoreRepositories<'c, C> {
    /// The references of the database's rows (D154).
    pub fn references(&self) -> Result<StoreReferences<'_, 'c, C>, Error> {
        if self.definition().references.is_none() {
            return Err(Error::Invalid(
                "the database keeps no references (@references or Comments)".to_owned(),
            ));
        }
        Ok(StoreReferences(self))
    }

    /// The files of the database's rows (D154).
    pub fn attachments(&self) -> Result<StoreAttachments<'_, 'c, C>, Error> {
        if self.definition().attachments.is_none() {
            return Err(Error::Invalid(
                "the database holds no files (@attachments)".to_owned(),
            ));
        }
        Ok(StoreAttachments(self))
    }
}

/// The answer of work on a SQLite connection that may await a bucket:
/// what a bucket that answers at once (a local or in-memory one) gives.
#[cfg(feature = "sqlite")]
fn ready<T>(work: impl std::future::Future<Output = Result<T, Error>>) -> Result<T, Error> {
    use std::task::{Context, Poll, Waker};
    match std::pin::pin!(work)
        .as_mut()
        .poll(&mut Context::from_waker(Waker::noop()))
    {
        Poll::Ready(out) => out,
        Poll::Pending => Err(Error::Definition(
            "a file's bucket waited inside a transaction on the SQLite file: give a bucket that answers at once there (#618)".to_owned(),
        )),
    }
}

/// The reference operations of [`StoreRepositories`] (D154).
pub struct StoreReferences<'r, 'c, C>(&'r StoreRepositories<'c, C>);

impl<C: PgCore> StoreReferences<'_, '_, C> {
    /// Makes `from` point at `to` with `role`.
    pub async fn add(&self, from: &RowRef, to: &RowRef, role: &str) -> Result<Reference, Error> {
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => repositories.references()?.add(from, to, role).await,
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => {
                repositories.run(true, |r| r.references()?.add(from, to, role))
            }
        }
    }

    /// The rows that point at `row`, as the reader reads, at most `limit`.
    pub async fn referenced_by(
        &self,
        row: &RowRef,
        limit: Option<u32>,
    ) -> Result<super::rowfeatures::Backlinks, Error> {
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                repositories.references()?.referenced_by(row, limit).await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => {
                repositories.run(false, |r| r.references()?.referenced_by(row, limit))
            }
        }
    }

    /// The references `row` holds, as the reader reads.
    pub async fn of(&self, row: &RowRef) -> Result<Vec<Reference>, Error> {
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => repositories.references()?.of(row).await,
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.run(false, |r| r.references()?.of(row)),
        }
    }
}

/// The attachment operations of [`StoreRepositories`] (D154).
pub struct StoreAttachments<'r, 'c, C>(&'r StoreRepositories<'c, C>);

impl<C: PgCore> StoreAttachments<'_, '_, C> {
    /// Starts an upload of a file to its row.
    pub async fn begin<'b>(
        &self,
        input: &BeginFile,
        bucket: impl Into<AttachmentBucketRef<'b>>,
        expires_in: Option<Duration>,
    ) -> Result<(Attachment, Option<Upload>), Error> {
        let bucket = bucket.into();
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                repositories
                    .attachments()?
                    .begin(input, bucket, expires_in)
                    .await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.run(true, |r| {
                ready(async { r.attachments()?.begin(input, bucket, expires_in).await })
            }),
        }
    }

    /// Checks an upload's bytes and makes the file ready.
    pub async fn complete<'b>(
        &self,
        file: &FileRef,
        bucket: impl Into<AttachmentBucketRef<'b>>,
    ) -> Result<Attachment, Error> {
        let bucket = bucket.into();
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => {
                repositories.attachments()?.complete(file, bucket).await
            }
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => repositories.run(true, |r| {
                ready(async { r.attachments()?.complete(file, bucket).await })
            }),
        }
    }

    /// The files of `row`.
    pub async fn list(&self, row: &RowRef) -> Result<Vec<Attachment>, Error> {
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => repositories.attachments()?.list(row).await,
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => {
                repositories.run(false, |r| r.attachments()?.list(row))
            }
        }
    }

    /// Files a file onto another row.
    pub async fn file(&self, input: &FileOnto) -> Result<Attachment, Error> {
        match &self.0.inner {
            #[cfg(feature = "postgres")]
            Inner::Postgres(repositories) => repositories.attachments()?.file(input).await,
            #[cfg(feature = "sqlite")]
            Inner::Sqlite(repositories, _) => {
                repositories.run(true, |r| r.attachments()?.file(input))
            }
        }
    }
}

/// The repository of one table on a [`Db`].
pub enum StoreRepository<'r, C> {
    #[cfg(feature = "postgres")]
    Postgres(postgres::Repository<'r, C>),
    #[cfg(feature = "sqlite")]
    #[doc(hidden)]
    Sqlite(&'r LiteRepos<'r>, &'r Table, PhantomData<fn() -> C>),
}

/// Runs a repository's member on either dialect: `$write` says whether
/// it writes, for SQLite's connection.
macro_rules! on_table {
    ($self:ident, $write:expr, |$r:ident| $call:expr) => {
        match $self {
            #[cfg(feature = "postgres")]
            StoreRepository::Postgres($r) => $call.await,
            #[cfg(feature = "sqlite")]
            StoreRepository::Sqlite(repositories, table, _) => {
                repositories.run($write, |repositories| {
                    let $r = repositories.table(&table.name)?;
                    $call
                })
            }
        }
    };
}

impl StoreRepository<'_, PoolTransaction<'_>> {
    /// The first matching row, locked for a read-modify-write in this
    /// transaction. SQLite already holds its writer before the first read.
    pub(crate) async fn find_one_for_update(
        &self,
        filter: &Values,
    ) -> Result<Option<Values>, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Self::Postgres(repo) => repo.find_one_for_update(filter).await,
            #[cfg(feature = "sqlite")]
            Self::Sqlite(..) => self.find_one(Some(filter), &FindOptions::default()).await,
        }
    }
}

impl<C: PgClient> StoreRepository<'_, C> {
    /// The live row whose key is `key`; [`Error::NotFound`] when none.
    pub async fn get_one(&self, key: &Value) -> Result<Values, Error> {
        on_table!(self, false, |r| r.get_one(key))
    }

    /// The first row `filter` finds, or none.
    pub async fn find_one(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Option<Values>, Error> {
        on_table!(self, false, |r| r.find_one(filter, options))
    }

    /// The rows `filter` finds.
    pub async fn find_many(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Found<Values>, Error> {
        on_table!(self, false, |r| r.find_many(filter, options))
    }

    /// A page of the rows `filter` finds.
    pub async fn find_page(
        &self,
        filter: Option<&Values>,
        options: &PageOptions,
    ) -> Result<RowPage<Values>, Error> {
        on_table!(self, false, |r| r.find_page(filter, options))
    }

    /// How many live rows `filter` finds.
    pub async fn count(&self, filter: Option<&Values>) -> Result<u64, Error> {
        on_table!(self, false, |r| r.count(filter))
    }

    /// Inserts a row.
    pub async fn create_one(&self, input: &Values) -> Result<Values, Error> {
        on_table!(self, true, |r| r.create_one(input))
    }

    /// Sets the members `update` sets on the live row whose key is `key`.
    pub async fn update_one(
        &self,
        key: &Value,
        update: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        on_table!(self, true, |r| r.update_one(key, update, options))
    }

    /// Refuses a caller who may not change whom the row whose key is `key`
    /// is shared with (#1360); `include_deleted` asks it of a row in the
    /// trash too.
    pub(crate) async fn require_share(
        &self,
        key: &Value,
        include_deleted: bool,
    ) -> Result<(), Error> {
        on_table!(self, false, |r| r.require_share(key, include_deleted))
    }

    /// What the caller may do with the row whose key is `key` (#1400).
    pub(crate) async fn access(&self, key: &Value) -> Result<super::RowAccess, Error> {
        on_table!(self, false, |r| r.access(key))
    }

    /// Refuses a caller who has not what `need` asks of the row whose key is
    /// `key`.
    pub(crate) async fn require_reach(
        &self,
        key: &Value,
        need: super::AudienceNeed,
    ) -> Result<(), Error> {
        on_table!(self, false, |r| r.require_reach(key, need))
    }

    /// Sets the members `update` sets on the live rows `filter` finds.
    pub async fn update_many(
        &self,
        filter: Option<&Values>,
        update: &Values,
    ) -> Result<u64, Error> {
        on_table!(self, true, |r| r.update_many(filter, update))
    }

    /// Deletes the live row whose key is `key`.
    pub async fn delete_one(&self, key: &Value, options: &WriteOptions) -> Result<(), Error> {
        on_table!(self, true, |r| r.delete_one(key, options))
    }

    /// Restores the deleted row whose key is `key`, setting `patch`'s
    /// members, and answers it (#1042, #1360).
    pub async fn restore(
        &self,
        key: &Value,
        patch: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        on_table!(self, true, |r| r.restore(key, patch, options))
    }

    /// Removes the row whose key is `key`, deleted or not.
    pub async fn hard_delete_one(&self, key: &Value) -> Result<(), Error> {
        on_table!(self, true, |r| r.hard_delete_one(key))
    }

    /// Runs `operation` of the behavior under `member` on the row `key`
    /// through the core (D103).
    pub async fn operation(
        &self,
        member: &str,
        operation: &str,
        key: &Value,
        params: &Value,
        options: &WriteOptions,
    ) -> Result<Value, Error> {
        on_table!(self, true, |r| r
            .operation(member, operation, key, params, options))
    }

    /// Runs `operation` of the behavior under `member` on the table as a
    /// whole (D104).
    pub async fn table_operation(
        &self,
        member: &str,
        operation: &str,
        params: &Value,
    ) -> Result<Value, Error> {
        on_table!(self, true, |r| r.table_operation(member, operation, params))
    }

    /// Runs a due deadline of a row of the table through the behaviors' core
    /// (D103, #622), spending `claim` in the same unit when given.
    pub async fn run_deadline(
        &self,
        deadline: &Value,
        claim: Option<DeadlineClaim>,
    ) -> Result<DeadlineRun, Error> {
        on_table!(self, true, |r| r.run_deadline(deadline, claim))
    }
}

macro_rules! on_queue {
    ($self:ident, |$q:ident| $call:expr) => {
        match $self {
            #[cfg(feature = "postgres")]
            PartQueue::Postgres($q) => $call,
            #[cfg(feature = "sqlite")]
            PartQueue::Sqlite($q) => $call,
        }
    };
}

/// A part's queue as a worker claims it (D80, D116): the Postgres queue
/// over the pool, or the SQLite queue over a connection of its own to the
/// file, which takes no slot and reads no next due time (D145).
pub enum PartQueue<M> {
    #[cfg(feature = "postgres")]
    Postgres(crate::queue::PostgresQueue<M>),
    #[cfg(feature = "sqlite")]
    Sqlite(crate::queue::sqlite::SqliteQueue<M>),
}

impl<M> Clone for PartQueue<M> {
    fn clone(&self) -> Self {
        match self {
            #[cfg(feature = "postgres")]
            PartQueue::Postgres(queue) => PartQueue::Postgres(queue.clone()),
            #[cfg(feature = "sqlite")]
            PartQueue::Sqlite(queue) => PartQueue::Sqlite(queue.clone()),
        }
    }
}

impl<M> std::fmt::Debug for PartQueue<M> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            #[cfg(feature = "postgres")]
            PartQueue::Postgres(queue) => queue.fmt(f),
            #[cfg(feature = "sqlite")]
            PartQueue::Sqlite(queue) => queue.fmt(f),
        }
    }
}

impl<M: serde::de::DeserializeOwned + Send + 'static> PartQueue<M> {
    /// The claims of the queue `definition` describes in `store`'s
    /// database; on SQLite it opens a connection of its own to the file,
    /// and refuses a descriptor with no statements there.
    pub fn of(store: &Store, definition: QueueDefinition) -> Result<Self, QueueError> {
        match store {
            #[cfg(feature = "postgres")]
            Store::Postgres(tables) => Ok(PartQueue::Postgres(crate::queue::PostgresQueue::new(
                tables.pool().clone(),
                definition,
            ))),
            #[cfg(feature = "sqlite")]
            Store::Sqlite(tables) => {
                crate::queue::sqlite::SqliteQueue::open(tables.database().path(), definition)
                    .map(PartQueue::Sqlite)
            }
        }
    }

    /// The queue's descriptor.
    pub fn definition(&self) -> &QueueDefinition {
        on_queue!(self, |q| q.definition())
    }

    /// Claims up to `n` due messages for `lease`.
    pub async fn claim(
        &self,
        n: usize,
        lease: Duration,
    ) -> Result<Vec<crate::queue::Claim<M>>, QueueError> {
        on_queue!(self, |q| q.claim(n, lease).await)
    }

    /// Marks a claimed message done.
    pub async fn complete(&self, id: &str, token: &str) -> Result<(), QueueError> {
        on_queue!(self, |q| q.complete(id, token).await)
    }

    /// Records `cause` on a claimed message; answers whether it is dead.
    pub async fn fail(&self, id: &str, token: &str, cause: &str) -> Result<bool, QueueError> {
        on_queue!(self, |q| q.fail(id, token, cause).await)
    }

    /// Gives a claimed message back, due at once.
    pub async fn release(&self, id: &str, token: &str) -> Result<(), QueueError> {
        on_queue!(self, |q| q.release(id, token).await)
    }
}

#[async_trait::async_trait]
impl<M: serde::de::DeserializeOwned + Send + 'static> crate::worker::WorkerQueue for PartQueue<M> {
    type Message = M;

    fn name(&self) -> &str {
        on_queue!(self, |q| q.name())
    }

    fn lease(&self) -> Duration {
        on_queue!(self, |q| q.lease())
    }

    async fn claim(
        &self,
        n: usize,
        lease: Duration,
    ) -> Result<Vec<crate::queue::Claim<M>>, QueueError> {
        on_queue!(self, |q| q.claim(n, lease).await)
    }

    async fn extend(&self, id: &str, token: &str, lease: Duration) -> Result<(), QueueError> {
        on_queue!(self, |q| q.extend(id, token, lease).await)
    }

    async fn complete(&self, id: &str, token: &str) -> Result<(), QueueError> {
        on_queue!(self, |q| q.complete(id, token).await)
    }

    async fn fail(&self, id: &str, token: &str, cause: &str) -> Result<bool, QueueError> {
        on_queue!(self, |q| q.fail(id, token, cause).await)
    }

    async fn release(&self, id: &str, token: &str) -> Result<(), QueueError> {
        on_queue!(self, |q| q.release(id, token).await)
    }

    async fn prune(&self, limit: usize) -> Result<u64, QueueError> {
        on_queue!(self, |q| q.prune(limit).await)
    }

    async fn slot(&self, slots: usize) -> Result<Option<crate::queue::Slot>, QueueError> {
        match self {
            #[cfg(feature = "postgres")]
            PartQueue::Postgres(queue) => queue.slot(slots).await,
            #[cfg(feature = "sqlite")]
            PartQueue::Sqlite(_) => {
                let _ = slots;
                Ok(Some(crate::queue::Slot::none()))
            }
        }
    }

    async fn next_due(&self) -> Result<Option<Duration>, QueueError> {
        on_queue!(self, |q| q.next_due().await)
    }
}

/// The grants' [`Authenticator`](crate::auth::Authenticator) of a
/// [`Store`] (D156): the Postgres `GrantAuthenticator` or the SQLite one.
pub enum StoreGrants {
    #[cfg(feature = "postgres")]
    Postgres(crate::access::GrantAuthenticator),
    #[cfg(feature = "sqlite")]
    Sqlite(crate::access::sqlite::GrantAuthenticator),
}

impl StoreGrants {
    /// The grants of `store`'s database; refuses one without the
    /// `@accessGrants` table or the UserRole table.
    pub fn new(store: Store) -> Result<Self, Error> {
        match store {
            #[cfg(feature = "postgres")]
            Store::Postgres(tables) => {
                crate::access::GrantAuthenticator::new(tables).map(StoreGrants::Postgres)
            }
            #[cfg(feature = "sqlite")]
            Store::Sqlite(tables) => {
                crate::access::sqlite::GrantAuthenticator::new(tables).map(StoreGrants::Sqlite)
            }
        }
    }

    /// The authenticator taking an agent run's token too (D158).
    pub(crate) fn admitting_runs(self) -> Self {
        match self {
            #[cfg(feature = "postgres")]
            StoreGrants::Postgres(grants) => StoreGrants::Postgres(grants.admitting_runs()),
            #[cfg(feature = "sqlite")]
            StoreGrants::Sqlite(grants) => StoreGrants::Sqlite(grants.admitting_runs()),
        }
    }

    /// The time a grant is held to, the clock's unless set.
    #[must_use]
    pub fn with_clock(self, now: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Self {
        match self {
            #[cfg(feature = "postgres")]
            StoreGrants::Postgres(grants) => StoreGrants::Postgres(grants.with_clock(now)),
            #[cfg(feature = "sqlite")]
            StoreGrants::Sqlite(grants) => StoreGrants::Sqlite(grants.with_clock(now)),
        }
    }

    /// The authenticator establishing every caller that presents no
    /// grant's token as `inner` does.
    #[must_use]
    pub fn with_inner(self, inner: Arc<dyn crate::auth::Authenticator>) -> Self {
        match self {
            #[cfg(feature = "postgres")]
            StoreGrants::Postgres(grants) => StoreGrants::Postgres(grants.with_inner(inner)),
            #[cfg(feature = "sqlite")]
            StoreGrants::Sqlite(grants) => StoreGrants::Sqlite(grants.with_inner(inner)),
        }
    }
}

macro_rules! on_grants {
    ($self:ident, |$g:ident| $call:expr) => {
        match $self {
            #[cfg(feature = "postgres")]
            StoreGrants::Postgres($g) => $call,
            #[cfg(feature = "sqlite")]
            StoreGrants::Sqlite($g) => $call,
        }
    };
}

#[async_trait::async_trait]
impl crate::auth::Authenticator for StoreGrants {
    async fn authenticate(
        &self,
        request: &http::request::Parts,
    ) -> Result<Option<crate::auth::Principal>, crate::ApiError> {
        on_grants!(self, |g| g.authenticate(request).await)
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        on_grants!(self, |g| g.permits(held, required))
    }

    fn has_own_matcher(&self) -> bool {
        on_grants!(self, |g| g.has_own_matcher())
    }

    async fn called(
        &self,
        principal: Option<&crate::auth::Principal>,
        operation: &str,
        method: &http::Method,
    ) -> Result<(), crate::ApiError> {
        on_grants!(self, |g| g.called(principal, operation, method).await)
    }
}

#[cfg(all(test, feature = "sqlite"))]
mod tests {
    use std::time::{Duration, UNIX_EPOCH};

    use super::wall_in_zone;

    #[test]
    fn a_wall_time_is_read_in_its_zone_across_a_change_of_the_clocks() {
        // 2027-03-10T23:30:00Z, Greenwich time in London.
        let winter = UNIX_EPOCH + Duration::from_secs(1_804_721_400);
        assert_eq!(
            wall_in_zone(winter, "Europe/London").unwrap(),
            (23 * 60 + 30, 0, "2027-03-10".to_owned())
        );
        // 2027-07-01T12:00:05Z, British Summer Time.
        let summer = UNIX_EPOCH + Duration::from_secs(1_814_443_205);
        assert_eq!(
            wall_in_zone(summer, "Europe/London").unwrap(),
            (13 * 60, 5, "2027-07-01".to_owned())
        );
        assert_eq!(
            wall_in_zone(winter, "America/New_York").unwrap(),
            (18 * 60 + 30, 0, "2027-03-10".to_owned())
        );
        assert!(wall_in_zone(winter, "Nowhere/Else").is_err());
    }
}
