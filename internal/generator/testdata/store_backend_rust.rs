//! The database a test of the notifier, the inbound path or the agent
//! dispatcher runs on (#618), as tests/backend/mod.rs: RUST_E2E_STORE
//! names it. `sqlite` is a file of the test's own with the build's SQLite
//! DDL (create.sqlite.sql) applied, opened as the types crate's
//! orm::sqlite::tables; `postgres` is a schema of the test's own at the
//! URL RUST_E2E_DATABASE_URL names, with create.sql applied, opened as
//! orm::postgres::tables. Either is a runtime::orm::store::Store, which the
//! parts run over.
//!
//! `tenant` is `postgres` with a schema whose tables are a Workspace's
//! (#923): the cases run in one workspace's scope, as the tenant layer and a
//! queue's worker run a request and a message, and as a role that is no
//! superuser, which row-level security holds. `tenant-sqlite` is that
//! database as a SQLite file, whose statements name the tenant themselves.

#![allow(dead_code)]

use std::future::Future;
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use runtime::orm::sqlite::{rusqlite, Database};
use runtime::orm::store::{Db, PoolTransaction, Store, TxRepositories};
use runtime::orm::{FindOptions, OrderBy, Values};
use runtime::tenancy::{scope_tenant, TenantContext};
use serde_json::Value;

/// Which database the test runs on.
pub fn store_name() -> String {
    std::env::var("RUST_E2E_STORE").unwrap_or_else(|_| "sqlite".to_owned())
}

pub fn on_sqlite() -> bool {
    store_name().ends_with("sqlite")
}

/// The workspace the cases run in, when the database's tables are one's.
const WORKSPACE: &str = "00000000-0000-4000-8000-0000000000a1";

/// The tenant the cases run in, if any.
pub fn tenant() -> Option<TenantContext> {
    store_name().starts_with("tenant").then(|| TenantContext::for_test(WORKSPACE, None))
}

/// Runs `cases` in the tenant's scope, where there is one.
pub async fn scoped<T>(cases: impl Future<Output = T>) -> T {
    match tenant() {
        Some(tenant) => scope_tenant(tenant, Box::pin(cases)).await,
        None => Box::pin(cases).await,
    }
}

/// A line the Go test compares between the two databases' runs.
pub fn answer(case: &str, value: Value) {
    println!("answer: {case}: {value}");
}

async fn connect(config: &tokio_postgres::Config) -> tokio_postgres::Client {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    client
}

/// The database of one case: a SQLite file or a Postgres schema.
pub enum Backend {
    Sqlite {
        database: Arc<Database>,
        dir: std::path::PathBuf,
    },
    Postgres {
        /// The application's, whose role row-level security holds in a
        /// tenant's database.
        pool: deadpool_postgres::Pool,
        /// The database's own role's, which no policy holds.
        owner: deadpool_postgres::Pool,
        admin: tokio_postgres::Client,
        schema: String,
    },
}

impl Backend {
    /// A database of the case's own, `prefix` naming its file or schema.
    pub async fn open(prefix: &str, sqlite_ddl: &str, postgres_ddl: &str) -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        if on_sqlite() {
            let dir = std::env::temp_dir().join(format!("{prefix}-{nanos}"));
            std::fs::create_dir_all(&dir).unwrap();
            let path = dir.join("database.db");
            let connection = rusqlite::Connection::open(&path).unwrap();
            connection.execute_batch(sqlite_ddl).unwrap();
            if tenant().is_some() {
                connection.execute("INSERT INTO workspace (id, name) VALUES (?1, 'Alpha')", [WORKSPACE]).unwrap();
            }
            drop(connection);
            return Backend::Sqlite {
                database: Arc::new(Database::open(&path).unwrap()),
                dir,
            };
        }
        let url = std::env::var("RUST_E2E_DATABASE_URL").expect("RUST_E2E_DATABASE_URL names the database");
        let config: tokio_postgres::Config = url.parse().unwrap();
        let admin = connect(&config).await;
        let schema = format!("{prefix}_{nanos}").replace('-', "_");
        admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
        let mut scoped = config;
        scoped.options(format!("-c search_path={schema},public"));
        let client = connect(&scoped).await;
        client.batch_execute(postgres_ddl).await.unwrap();
        let pool_of = |config: &tokio_postgres::Config| {
            let manager = deadpool_postgres::Manager::new(config.clone(), tokio_postgres::NoTls);
            deadpool_postgres::Pool::builder(manager).max_size(16).build().unwrap()
        };
        let owner = pool_of(&scoped);
        let mut pool = owner.clone();
        if tenant().is_some() {
            client
                .batch_execute(&format!(
                    "INSERT INTO workspace (id, name) VALUES ('{WORKSPACE}', 'Alpha');
                     CREATE ROLE {schema} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS;
                     GRANT USAGE ON SCHEMA {schema} TO {schema};
                     GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {schema};
                     GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {schema}"
                ))
                .await
                .unwrap();
            scoped.user(&schema).password("tenancy");
            pool = pool_of(&scoped);
        }
        Backend::Postgres { pool, owner, admin, schema }
    }

    /// The database's tables as the parts take them.
    pub fn store(&self) -> Store {
        match self {
            Backend::Sqlite { database, .. } => types::orm::sqlite::tables(Arc::clone(database)).into(),
            Backend::Postgres { pool, .. } => types::orm::postgres::tables(pool.clone()).into(),
        }
    }

    /// Runs a statement of no rows: `postgres` on Postgres, its `$n`
    /// bound to `args`, and `sqlite` on SQLite, its `?n` bound to them.
    pub async fn execute(&self, postgres: &str, sqlite: &str, args: &[&str]) -> u64 {
        match self {
            Backend::Sqlite { database, .. } => database
                .write(|connection| {
                    connection
                        .execute(sqlite, rusqlite::params_from_iter(args.iter()))
                        .map_err(|err| runtime::orm::sqlite::failure(sqlite, &err))
                })
                .unwrap() as u64,
            Backend::Postgres { owner, .. } => {
                let client = owner.get().await.unwrap();
                let params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> =
                    args.iter().map(|a| a as &(dyn tokio_postgres::types::ToSql + Sync)).collect();
                client.execute(postgres, &params).await.unwrap()
            }
        }
    }

    /// Reads the first column of each row as text: `postgres` on Postgres
    /// and `sqlite` on SQLite.
    pub async fn texts(&self, postgres: &str, sqlite: &str) -> Vec<String> {
        match self {
            Backend::Sqlite { database, .. } => database
                .read(|connection| {
                    let mut statement = connection
                        .prepare(sqlite)
                        .map_err(|err| runtime::orm::sqlite::failure(sqlite, &err))?;
                    let rows = statement
                        .query_map([], |row| row.get::<_, String>(0))
                        .map_err(|err| runtime::orm::sqlite::failure(sqlite, &err))?;
                    Ok::<_, runtime::orm::Error>(rows.filter_map(Result::ok).collect())
                })
                .unwrap(),
            Backend::Postgres { owner, .. } => {
                let client = owner.get().await.unwrap();
                client
                    .query(postgres, &[])
                    .await
                    .unwrap()
                    .iter()
                    .map(|row| row.get::<_, String>(0))
                    .collect()
            }
        }
    }

    /// Drops the case's database.
    pub async fn drop_database(self) {
        match self {
            Backend::Sqlite { database, dir } => {
                drop(database);
                let _ = std::fs::remove_dir_all(dir);
            }
            Backend::Postgres { pool, owner, admin, schema } => {
                pool.close();
                owner.close();
                admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.unwrap();
                if tenant().is_some() {
                    admin.batch_execute(&format!("DROP OWNED BY {schema}; DROP ROLE {schema}")).await.unwrap();
                }
            }
        }
    }
}

/// The system's repositories of `tx`, in the tenant the cases run in.
pub fn system<'a, 't>(tx: Db<'a, PoolTransaction<'t>>, store: &'a Store) -> TxRepositories<'a, 't> {
    kept(tx.repositories(store.definition().unwrap()).unwrap().as_system().with_rules_of(store))
}

/// `repos` kept to the tenant the cases run in, where there is one.
pub fn kept<'a, 't>(repos: TxRepositories<'a, 't>) -> TxRepositories<'a, 't> {
    match tenant() {
        Some(tenant) => repos.with_tenant(tenant),
        None => repos,
    }
}

/// Runs `work` over the system's repositories in a transaction of
/// `store`'s it commits.
pub async fn in_tx<T>(store: &Store, work: impl AsyncFnOnce(&TxRepositories<'_, '_>) -> T) -> T {
    let mut client = store.client().await.unwrap();
    let tx = client.transaction().await.unwrap();
    let repos = system(tx.db(), store);
    let out = work(&repos).await;
    drop(repos);
    tx.commit().await.unwrap();
    out
}

/// The rows of `table` that `filter` finds, read as the system, in the
/// order of `order`.
pub async fn rows_of(store: &Store, table: &str, filter: Value, order: Option<&str>) -> Vec<Values> {
    let options = FindOptions {
        order_by: order.map(OrderBy::asc).into_iter().collect(),
        limit: Some(1000),
        ..FindOptions::default()
    };
    let filter = filter.as_object().cloned().unwrap();
    if tenant().is_some() {
        return in_tx(store, async |repos| repos.table(table).unwrap().find_many(Some(&filter), &options).await.unwrap().rows).await;
    }
    let client = store.client().await.unwrap();
    let repos = client.db().repositories(store.definition().unwrap()).unwrap().as_system();
    repos.table(table).unwrap().find_many(Some(&filter), &options).await.unwrap().rows
}

/// A transaction of `store`'s, for a caller that writes in it itself.
pub type Tx<'a, 't> = TxRepositories<'a, 't>;

/// The transaction type the parts' callbacks are given.
pub type PgTx<'t> = PoolTransaction<'t>;
