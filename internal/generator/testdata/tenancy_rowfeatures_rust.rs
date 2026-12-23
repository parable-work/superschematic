//! What the Rust runtime reads across a tenant's tables by statements of
//! its own, references() and attachments() (D154) and search_tables (D155),
//! under row-level security, run by TestRustTenantScopedRowFeaturesEndToEnd: tenant-rows-db's
//! Project is a Workspace's, is searched by its title and references Task.
//! The generated create.sql is applied in a schema of each test's own at
//! TENANCY_TEST_DATABASE_URL, whose rows the database's own role seeds, and
//! the reads run as a role that is no superuser, which the policies hold.
//!
//! Row-level security shows a statement the rows of the tenant its
//! transaction names, and none when it names no tenant. So each of these
//! reads names it, as a repository's read does, when it is its
//! transaction's first statement.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use runtime::orm::rowfeatures::{FileRef, RowRef};
use runtime::orm::search_tables::{
    index_search, reindex_search, search_tables, Embedder, SearchEmbeddings, SearchIndexing, SearchOptions, SearchRequest,
};
use runtime::orm::{Error, Values};
use runtime::tenancy::TenantContext;
use runtime::BoxError;
use serde_json::json;
use types::orm::postgres::Repositories;
use types::orm::postgres_definition;

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";

type Repos<'a> = Repositories<'a, deadpool_postgres::Transaction<'a>>;

/// A tenant's project, and the task it references, by their keys.
struct Rows {
    tenant: &'static str,
    project: String,
    task: String,
}

struct Database {
    /// The database's own role, a superuser no policy holds.
    owner: deadpool_postgres::Pool,
    /// The application's role, which the policies hold.
    app: deadpool_postgres::Pool,
    admin: tokio_postgres::Client,
    schema: String,
}

fn pool(config: &tokio_postgres::Config) -> deadpool_postgres::Pool {
    let manager = deadpool_postgres::Manager::new(config.clone(), tokio_postgres::NoTls);
    deadpool_postgres::Pool::builder(manager).max_size(2).build().unwrap()
}

/// Runs `work` in a transaction of the pool's repositories, kept to
/// `tenant`, or to none as the system, and commits it.
async fn tx<T>(pool: &deadpool_postgres::Pool, tenant: Option<&str>, work: impl AsyncFnOnce(&Repos<'_>) -> Result<T, Error>) -> Result<T, Error> {
    let mut client = pool.get().await.unwrap();
    let tx = client.transaction().await.unwrap();
    let repos = Repositories::new(&tx)?;
    let repos = match tenant {
        Some(id) => repos.with_tenant(TenantContext::for_test(id, None)),
        None => repos.as_system(),
    };
    let out = work(&repos).await?;
    drop(repos);
    tx.commit().await.unwrap();
    Ok(out)
}

impl Database {
    async fn open(name: &str) -> Self {
        let url = std::env::var("TENANCY_TEST_DATABASE_URL").expect("TENANCY_TEST_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let (admin, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
        tokio::spawn(connection);
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("tenancy_{name}_{nanos}");
        admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
        config.options(format!("-c search_path={schema},public"));
        let owner = pool(&config);
        let client = owner.get().await.unwrap();
        client.batch_execute(include_str!("../create.sql")).await.unwrap();
        client
            .batch_execute(&format!(
                "INSERT INTO workspace (id, name) VALUES ('{ALPHA}', 'Alpha'), ('{BETA}', 'Beta');
                 CREATE ROLE {schema} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS;
                 GRANT USAGE ON SCHEMA {schema} TO {schema};
                 GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {schema};
                 GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {schema}"
            ))
            .await
            .unwrap();
        drop(client);
        config.user(&schema).password("tenancy");
        Self { owner, app: pool(&config), admin, schema }
    }

    /// A project titled `title` that references a task, both the tenant's.
    async fn rows(&self, tenant: &'static str, title: &str) -> Rows {
        tx(&self.owner, Some(tenant), async |r| {
            let row = |title: &str| -> Values { json!({ "title": title }).as_object().unwrap().clone() };
            let project = r.untyped().table("Project")?.create_one(&row(title)).await?["id"].as_str().unwrap().to_owned();
            let task = r.untyped().table("Task")?.create_one(&row("A task")).await?["id"].as_str().unwrap().to_owned();
            r.references()?.add(&RowRef::new("Project", &project), &RowRef::new("Task", &task), "tracks").await?;
            Ok(Rows { tenant, project, task })
        })
        .await
        .unwrap()
    }

    /// The index rows, and how many of them hold an embedding.
    async fn indexed(&self) -> (i64, i64) {
        let client = self.owner.get().await.unwrap();
        let row = client.query_one("SELECT count(*), count(embedding) FROM search_index", &[]).await.unwrap();
        (row.get(0), row.get(1))
    }

    async fn drop(self) {
        let Self { owner, app, admin, schema } = self;
        app.close();
        owner.close();
        admin
            .batch_execute(&format!("DROP OWNED BY {schema}; DROP SCHEMA {schema} CASCADE; DROP ROLE {schema}"))
            .await
            .unwrap();
    }
}

struct OneWay;

#[async_trait]
impl Embedder for OneWay {
    async fn embed(&self, texts: &[String]) -> Result<Vec<Vec<f64>>, BoxError> {
        Ok(texts.iter().map(|_| vec![1.0, 0.0]).collect())
    }
}

fn case(name: &str) {
    println!("case: {name}");
}

#[tokio::test]
async fn references_are_the_tenants() {
    case("references as a transaction's first statement answer the rows of the tenant alone");
    let db = Database::open("references").await;
    let ours = db.rows(ALPHA, "Harbour lights").await;
    let theirs = db.rows(BETA, "Harbour bridge").await;
    for (own, other) in [(&ours, &theirs), (&theirs, &ours)] {
        let of = tx(&db.app, Some(own.tenant), async |r| r.references()?.of(&RowRef::new("Project", &own.project)).await).await.unwrap();
        assert_eq!(of.iter().map(|r| (r.to.key.as_str(), r.role.as_str())).collect::<Vec<_>>(), [(own.task.as_str(), "tracks")]);
        let by = tx(&db.app, Some(own.tenant), async |r| r.references()?.referenced_by(&RowRef::new("Task", &own.task), None).await).await.unwrap();
        assert_eq!(by.items.iter().map(|b| b.key.as_str()).collect::<Vec<_>>(), [own.project.as_str()]);
        // Another tenant's row is none of its own.
        let refused = tx(&db.app, Some(own.tenant), async |r| r.references()?.of(&RowRef::new("Project", &other.project)).await).await;
        assert!(matches!(refused, Err(Error::NotFound(_))), "{refused:?}");
    }
    db.drop().await;
}

#[tokio::test]
async fn a_file_is_the_tenants() {
    case("a file read by its id as a transaction's first statement is the tenant's alone");
    let db = Database::open("files").await;
    let ours = db.rows(ALPHA, "Harbour lights").await;
    let id: String = db
        .owner
        .get()
        .await
        .unwrap()
        .query_one(
            "INSERT INTO task_attachments (tenant_id, task_id, name, media_type, size, content_hash, object_key, state)
             SELECT tenant_id, id, 'plan.txt', 'text/plain', 1, repeat('0', 64), 'task/plan.txt', 'ready' FROM task RETURNING id::text",
            &[],
        )
        .await
        .unwrap()
        .get(0);
    let read = async |tenant| tx(&db.app, Some(tenant), async |r| r.attachments()?.get(&FileRef::new("Task", &id)).await).await;
    assert_eq!(read(ALPHA).await.unwrap().key, ours.task);
    let refused = read(BETA).await;
    assert!(matches!(refused, Err(Error::NotFound(_))), "{refused:?}");
    db.drop().await;
}

#[tokio::test]
async fn an_index_write_reads_the_row() {
    case("an index write reads the row row-level security holds, and a reindex every tenant's");
    let db = Database::open("index").await;
    db.rows(ALPHA, "Harbour lights").await;
    db.rows(BETA, "Harbour bridge").await;
    let definition = postgres_definition().unwrap();
    let options = SearchOptions {
        embeddings: Some(SearchEmbeddings { model: "one-way".to_owned(), embedder: Arc::new(OneWay), max_chars: None }),
        ..SearchOptions::default()
    };
    let key: String = db.owner.get().await.unwrap().query_one("SELECT id::text FROM project LIMIT 1", &[]).await.unwrap().get(0);
    let mut client = db.app.get().await.unwrap();
    let message = SearchIndexing { source_table: "Project".to_owned(), source_key: key };
    index_search(&mut client, definition, &message, &options).await.unwrap();
    assert_eq!(db.indexed().await, (1, 1));
    assert_eq!(reindex_search(&mut client, definition, None, Some(1), &options).await.unwrap(), 2);
    assert_eq!(db.indexed().await, (2, 2));
    // The setting is the transaction's: the connection keeps none.
    let left: Option<String> = client.query_one("SELECT current_setting('app.tenant_bypass', true)", &[]).await.unwrap().get(0);
    assert_eq!(left.unwrap_or_default(), "");
    drop(client);
    db.drop().await;
}

#[tokio::test]
async fn search_is_the_tenants() {
    case("search as a transaction's first statement answers the rows of the tenant alone");
    let db = Database::open("search").await;
    let ours = db.rows(ALPHA, "Harbour lights").await;
    let theirs = db.rows(BETA, "Harbour bridge").await;
    let options = SearchOptions::default();
    let mut client = db.owner.get().await.unwrap();
    assert_eq!(reindex_search(&mut client, postgres_definition().unwrap(), None, None, &options).await.unwrap(), 2);
    drop(client);
    let request = SearchRequest { q: "harbour".to_owned(), ..SearchRequest::default() };
    for own in [&ours, &theirs] {
        let found = tx(&db.app, Some(own.tenant), async |r| search_tables(r.untyped(), None, &request, &options).await).await.unwrap();
        assert_eq!(found.items.iter().map(|hit| hit.key.as_str()).collect::<Vec<_>>(), [own.project.as_str()]);
    }
    let found = tx(&db.app, None, async |r| search_tables(r.untyped(), None, &request, &options).await).await.unwrap();
    assert_eq!(found.total, 2);
    db.drop().await;
}
