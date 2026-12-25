//! The store of tests/shares.rs on a SQLite file of the test's own, holding
//! fixture-share-db's tables.

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::identity::{Client, Rusqlite};
use api::runtime::orm::search_tables::sqlite::{reindex_search, search_tables};
use api::runtime::orm::search_tables::{SearchOptions, SearchRequest};
use api::runtime::orm::sqlite::{rusqlite, Database, Repositories, Tables};
use api::runtime::orm::{AccessCaller, Definition};
use api::runtime::tenancy::{TenantContext, TenantResolutionConfig};
use api::runtime::Principal;
use api::{Handlers, Implementations};
use serde_json::{json, Value};

static STORES: AtomicU64 = AtomicU64::new(0);

pub struct Store {
    pub db: Arc<Database>,
    dir: std::path::PathBuf,
}

impl Store {
    /// The file has one writer at a time.
    pub const WRITERS_WAIT: bool = false;

    pub async fn open() -> Self {
        Self::holding(include_str!("../../create.sql")).await
    }

    /// A file that holds the tables of `ddl`.
    pub async fn holding(ddl: &str) -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let name = format!("pl-rust-share-{nanos}-{}", STORES.fetch_add(1, Ordering::Relaxed));
        let dir = std::env::temp_dir().join(name);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("shares.sqlite");
        rusqlite::Connection::open(&path)
            .and_then(|connection| connection.execute_batch(ddl))
            .unwrap();
        Self { db: Arc::new(Database::open(&path).unwrap()), dir }
    }

    /// Removes the test's file.
    pub async fn close(&self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }

    /// What an identity store runs its statements through.
    pub fn identities(&self) -> Arc<dyn Client> {
        Arc::new(Rusqlite::open(self.dir.join("shares.sqlite")).unwrap())
    }

    fn connection(&self) -> rusqlite::Connection {
        let connection = rusqlite::Connection::open(self.dir.join("shares.sqlite")).unwrap();
        connection.busy_timeout(std::time::Duration::from_secs(10)).unwrap();
        connection.execute_batch("PRAGMA foreign_keys = ON").unwrap();
        connection
    }

    /// Runs statements on a connection of the test's own.
    pub async fn exec(&self, sql: &str) {
        self.connection().execute_batch(sql).unwrap_or_else(|err| panic!("{err:?}: {sql}"));
    }

    /// The rows of a statement whose every column is text.
    pub async fn rows(&self, sql: &str) -> Vec<Vec<Option<String>>> {
        let connection = self.connection();
        let mut statement = connection.prepare(sql).unwrap_or_else(|err| panic!("{err:?}: {sql}"));
        let width = statement.column_count();
        let rows = statement.query_map([], |row| (0..width).map(|at| row.get(at)).collect()).unwrap();
        rows.collect::<Result<_, _>>().unwrap()
    }

    /// Has the database refuse every change of a page from now on.
    pub async fn refuse_changes(&self) {
        self.exec("CREATE TRIGGER pl_rust_refuses BEFORE UPDATE ON page BEGIN SELECT RAISE(ABORT, 'refused'); END").await;
    }

    /// A list of ids as a column holds it.
    pub fn list(ids: &[String]) -> String {
        format!("'{}'", json!(ids))
    }

    pub fn implementations(&self, handlers: Handlers, tenancy: TenantResolutionConfig) -> Implementations {
        Implementations::new(handlers, Arc::clone(&self.db), tenancy)
    }

    pub fn tables(&self) -> Tables {
        api::database_types::orm::sqlite::tables(Arc::clone(&self.db))
    }

    pub fn definition(&self) -> &'static Definition {
        self.tables().definition().unwrap()
    }

    /// Indexes every row of the searchable tables.
    pub async fn index(&self) {
        reindex_search(&self.connection(), self.definition(), None, None, &SearchOptions::default()).unwrap();
    }

    /// The keys a search finds, asked of the runtime itself.
    pub async fn search(&self, tenant: &str, principal: Option<&Principal>, request: &SearchRequest) -> Vec<String> {
        let connection = self.connection();
        let tenant = TenantContext::for_test(tenant, None);
        let repositories = Repositories::new(&connection, self.definition()).unwrap().with_tenant(tenant);
        let found = search_tables(&repositories, principal, request, &SearchOptions::default()).unwrap();
        found.items.into_iter().map(|hit| hit.key).collect()
    }

    /// The titles of `table`'s rows a caller finds: by findMany, by counting
    /// them, and by the declared query `titles` of `definition`.
    pub async fn found(&self, definition: &Definition, tenant: &str, caller: AccessCaller, table: &str) -> [Vec<String>; 2] {
        let connection = self.connection();
        let repositories = Repositories::new(&connection, definition)
            .unwrap()
            .with_tenant(TenantContext::for_test(tenant, None))
            .with_access(caller);
        let options = api::runtime::orm::FindOptions { limit: Some(1000), ..Default::default() };
        let held = repositories.table(table).unwrap();
        let rows = held.find_many(None, &options).unwrap().rows;
        assert_eq!(rows.len() as u64, held.count(None).unwrap(), "{table}: a count of the rows a caller finds");
        for row in &rows {
            let by = serde_json::Map::from_iter([("id".to_owned(), json!({ "eq": row["id"] }))]);
            assert!(held.find_one(Some(&by), &Default::default()).unwrap().is_some());
        }
        let asked: Vec<serde_json::Map<String, Value>> =
            repositories.query_many(&format!("titles{table}"), &json!({})).unwrap();
        [
            rows.iter().map(|row| row["title"].as_str().unwrap().to_owned()).collect(),
            asked.iter().map(|row| row["title"].as_str().unwrap().to_owned()).collect(),
        ]
    }
}
