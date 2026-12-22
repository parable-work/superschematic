//! The store of tests/batch.rs on Postgres: a schema of the test's own at
//! BATCH_OP_DATABASE_URL, holding fixture-batch-op-db's tables.

use std::time::{Duration, SystemTime, UNIX_EPOCH};

use api::runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use api::runtime::postgres::Pool;
use api::{Handlers, Implementations};
use http::Method;
use serde_json::json;

use crate::{case, chunk, App, BATCH_UPDATE};

pub struct Store {
    pool: Pool,
    schema: String,
}

async fn connect(config: &tokio_postgres::Config) -> tokio_postgres::Client {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    client
}

impl Store {
    pub async fn open() -> Self {
        let url = std::env::var("BATCH_OP_DATABASE_URL").expect("BATCH_OP_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("batch_op_rust_{nanos}");
        connect(&config).await.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
        config.options(format!("-c search_path={schema},public"));
        connect(&config).await.batch_execute(include_str!("../../create.sql")).await.unwrap();
        let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
        Self {
            pool: Pool::builder(manager).max_size(8).build().unwrap(),
            schema,
        }
    }

    /// Drops the test's schema.
    pub async fn close(self) {
        let client = self.pool.get().await.unwrap();
        client.batch_execute(&format!("DROP SCHEMA {} CASCADE", self.schema)).await.unwrap();
    }

    pub fn implementations(&self, handlers: Handlers) -> Implementations {
        Implementations::new(handlers, self.pool.clone())
    }

    pub async fn execute(&self, sql: &str) {
        self.pool.get().await.unwrap().batch_execute(sql).await.unwrap();
    }

    /// The first column of the rows `sql` reads, each a text.
    pub async fn texts(&self, sql: &str) -> Vec<String> {
        let rows = self.pool.get().await.unwrap().query(sql, &[]).await.unwrap();
        rows.iter().map(|row| row.get(0)).collect()
    }
}

/// The database's own cases; `board` is one of more than two pages of
/// tasks.
pub async fn cases(app: &App, board: &str) {
    let owner = &app.owner;
    let pool = &app.store.pool;

    let [a, b] = &app.tasks(board, &["lock a", "lock b"]).await[..] else { unreachable!() };
    // This test's own connection is one of those the pool counts as held.
    let held = |pool: &Pool| pool.status().size - pool.status().available;
    let mut client = pool.get().await.unwrap();
    let tx = client.transaction().await.unwrap();
    tx.batch_execute("UPDATE task SET note = 'held' WHERE title = 'lock b'").await.unwrap();
    let batch = app.post(BATCH_UPDATE, owner, json!({"ids": [a, b], "input": {"title": "x"}}));
    let (batch, ()) = tokio::join!(batch, async {
        tokio::time::sleep(Duration::from_millis(300)).await;
        // Waits for the batch's lock on a, while the batch waits for b's.
        tx.batch_execute("UPDATE task SET note = 'held' WHERE title = 'lock a'").await.unwrap();
        tx.commit().await.unwrap();
    });
    assert_eq!(batch.status, 200, "{batch:?}");
    assert_eq!(app.field("title", &[a, b]).await, json!(["x", "x"]));
    assert_eq!(app.field("note", &[a, b]).await, json!(["held", "held"]));
    case("a batch the database ends to break a deadlock runs again, and is written");

    let mut body = app.export(board, "?sort=title", owner).await.into_body();
    chunk(&mut body).await.unwrap();
    // Between two pages it holds no connection, however long its client
    // takes.
    assert_eq!(held(pool), 1);
    let tx = client.transaction().await.unwrap();
    tx.batch_execute("LOCK TABLE task IN ACCESS EXCLUSIVE MODE").await.unwrap();
    let read = tokio::time::timeout(Duration::from_millis(300), chunk(&mut body)).await;
    assert!(read.is_err(), "the page was read under the lock");
    assert_eq!(held(pool), 2);
    drop(body);
    assert_eq!(held(pool), 1);
    tx.rollback().await.unwrap();
    drop(client);
    assert_eq!(app.call(Method::GET, &format!("boards/{board}/tasks"), owner, None).await.status, 200);
    case("an export reads as its client takes, and stops when the client goes");
}
