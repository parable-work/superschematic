//! The store of tests/shares.rs on Postgres: a schema of the test's own at
//! PL_RUST_DATABASE_URL, holding fixture-share-db's tables. The server runs
//! as a role of its own that no policy lets past, so a tenant's rows are kept
//! by row-level security as they are in production.

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::identity::{Client, PostgresPool};
use api::runtime::orm::postgres::{deadpool_postgres, tokio_postgres, Repositories, Tables};
use api::runtime::orm::search_tables::{reindex_search, search_tables, SearchOptions, SearchRequest};
use api::runtime::orm::{AccessCaller, Definition};
use api::runtime::postgres::Pool;
use api::runtime::tenancy::{TenantContext, TenantResolutionConfig};
use api::runtime::Principal;
use api::{Handlers, Implementations};
use serde_json::{json, Value};

static STORES: AtomicU64 = AtomicU64::new(0);

pub struct Store {
    pub db: Pool,
    owner: tokio_postgres::Client,
    schema: String,
}

async fn connect(config: &tokio_postgres::Config) -> tokio_postgres::Client {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    client
}

impl Store {
    /// Two transactions may write at once, and wait for each other.
    pub const WRITERS_WAIT: bool = true;

    pub async fn open() -> Self {
        Self::holding(include_str!("../../create.sql")).await
    }

    /// A schema that holds the tables of `ddl`.
    pub async fn holding(ddl: &str) -> Self {
        let url = std::env::var("PL_RUST_DATABASE_URL").expect("PL_RUST_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("pl_rust_{nanos}_{}", STORES.fetch_add(1, Ordering::Relaxed));
        connect(&config)
            .await
            .batch_execute(&format!("CREATE SCHEMA {schema}; CREATE ROLE {schema} LOGIN PASSWORD '{schema}'"))
            .await
            .unwrap();
        config.options(format!("-c search_path={schema},public"));
        let owner = connect(&config).await;
        owner.batch_execute(ddl).await.unwrap();
        owner
            .batch_execute(&format!(
                "GRANT USAGE ON SCHEMA {schema} TO {schema}; \
                 GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {schema}; \
                 GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {schema}"
            ))
            .await
            .unwrap();
        config.user(&schema).password(&schema);
        let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
        Self {
            db: Pool::builder(manager).max_size(8).build().unwrap(),
            owner,
            schema,
        }
    }

    /// Drops the test's schema and its role.
    pub async fn close(&self) {
        self.db.close();
        self.owner
            .batch_execute(&format!("DROP SCHEMA {0} CASCADE; DROP ROLE {0}", self.schema))
            .await
            .unwrap();
    }

    /// What an identity store runs its statements through: the server's own
    /// pool, and its role.
    pub fn identities(&self) -> Arc<dyn Client> {
        Arc::new(PostgresPool::new(self.db.clone()))
    }

    /// Runs statements as the tables' owner, past every policy.
    pub async fn exec(&self, sql: &str) {
        self.owner.batch_execute(sql).await.unwrap_or_else(|err| panic!("{err:?}: {sql}"));
    }

    /// The rows of a statement whose every column is text.
    pub async fn rows(&self, sql: &str) -> Vec<Vec<Option<String>>> {
        let rows = self.owner.query(sql, &[]).await.unwrap_or_else(|err| panic!("{err:?}: {sql}"));
        rows.iter().map(|row| (0..row.len()).map(|at| row.get(at)).collect()).collect()
    }

    /// Has the database refuse every change of a page from now on.
    pub async fn refuse_changes(&self) {
        self.exec(
            "CREATE FUNCTION pl_rust_refuses() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$; \
             CREATE TRIGGER pl_rust_refuses BEFORE UPDATE ON page FOR EACH ROW EXECUTE FUNCTION pl_rust_refuses()",
        )
        .await;
    }

    /// A list of ids as a column holds it.
    pub fn list(ids: &[String]) -> String {
        format!("'{{{}}}'", ids.join(","))
    }

    pub fn implementations(&self, handlers: Handlers, tenancy: TenantResolutionConfig) -> Implementations {
        Implementations::new(handlers, self.db.clone(), tenancy)
    }

    pub fn tables(&self) -> Tables {
        api::database_types::orm::postgres::tables(self.db.clone())
    }

    pub fn definition(&self) -> &'static Definition {
        self.tables().definition().unwrap()
    }

    /// Indexes every row of the searchable tables.
    pub async fn index(&self) {
        let mut client = self.db.get().await.unwrap();
        reindex_search(&mut client, self.definition(), None, None, &SearchOptions::default()).await.unwrap();
    }

    /// The keys a search finds, asked of the runtime itself.
    pub async fn search(&self, tenant: &str, principal: Option<&Principal>, request: &SearchRequest) -> Vec<String> {
        let mut client = self.db.get().await.unwrap();
        let tx = client.transaction().await.unwrap();
        tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&tenant]).await.unwrap();
        let tenant = TenantContext::for_test(tenant, None);
        let repositories = Repositories::new(&tx, self.definition()).unwrap().with_tenant(tenant);
        let found = search_tables(&repositories, principal, request, &SearchOptions::default()).await.unwrap();
        found.items.into_iter().map(|hit| hit.key).collect()
    }

    /// The titles of `table`'s rows a caller finds: by findMany, by counting
    /// them, and by the declared query `titles` of `definition`.
    pub async fn found(&self, definition: &Definition, tenant: &str, caller: AccessCaller, table: &str) -> [Vec<String>; 2] {
        let mut client = self.db.get().await.unwrap();
        let tx = client.transaction().await.unwrap();
        tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&tenant]).await.unwrap();
        let repositories =
            Repositories::new(&tx, definition).unwrap().with_tenant(TenantContext::for_test(tenant, None)).with_access(caller);
        let options = api::runtime::orm::FindOptions { limit: Some(1000), ..Default::default() };
        let held = repositories.table(table).unwrap();
        let rows = held.find_many(None, &options).await.unwrap().rows;
        let count = held.count(None).await.unwrap();
        assert_eq!(rows.len() as u64, count, "{table}: a count of the rows a caller finds");
        for row in &rows {
            let by = serde_json::Map::from_iter([("id".to_owned(), json!({ "eq": row["id"] }))]);
            assert!(held.find_one(Some(&by), &Default::default()).await.unwrap().is_some());
        }
        let titles = |rows: Vec<serde_json::Map<String, Value>>| rows.iter().map(|row| row["title"].as_str().unwrap().to_owned()).collect();
        let asked = repositories.query_many::<_, serde_json::Map<String, Value>>(&format!("titles{table}"), &json!({})).await;
        [rows.iter().map(|row| row["title"].as_str().unwrap().to_owned()).collect(), titles(asked.unwrap())]
    }
}
