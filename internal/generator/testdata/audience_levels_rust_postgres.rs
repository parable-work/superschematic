//! The store of tests/levels.rs on Postgres: a schema of the test's own at
//! LEVELS_TEST_DATABASE_URL, holding fixture-audience-levels-db's tables.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::database_types::orm::postgres::Repositories;
use api::runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use api::runtime::orm::{AccessCaller, Caller, Error, FindOptions, WriteOptions};
use api::runtime::postgres::Pool;
use api::runtime::bucket::InMemoryBucket;
use api::runtime::Principal;
use api::{Handlers, Implementations};
use serde_json::{json, Value};

use crate::{values, Act, Who};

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
        let url = std::env::var("LEVELS_TEST_DATABASE_URL").expect("LEVELS_TEST_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("levels_rust_{nanos}");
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

    pub fn implementations(&self, handlers: Handlers, bucket: Arc<InMemoryBucket>) -> Implementations {
        Implementations::new(handlers, self.pool.clone(), bucket)
    }

    /// Runs `act` in a transaction as `who`, which commits when it answers
    /// and rolls back when it fails.
    pub async fn run(&self, who: Who<'_>, act: Act) -> Result<Value, Error> {
        let mut client = self.pool.get().await.unwrap();
        let tx = client.transaction().await.unwrap();
        let answer = {
            let repositories = Repositories::new(&tx)?;
            let repositories = match who {
                Who::System => repositories.as_system(),
                Who::Unkept(subject) => repositories.acting(Some(subject.to_owned())),
                Who::User(subject) => {
                    let principal = Principal::new(subject, Vec::<String>::new());
                    repositories
                        .acting(Some(subject.to_owned()))
                        .with_access(AccessCaller::of(Some(&principal)))
                        .with_caller(Caller::of(Some(&principal)))
                }
            };
            let options = WriteOptions::default();
            let repositories = repositories.untyped();
            match act {
                Act::Create(table, row) => Value::Object(repositories.table(table)?.create_one(&row).await?),
                Act::Update(table, key, change) => {
                    Value::Object(repositories.table(table)?.update_one(&json!(key), &change, &options).await?)
                }
                Act::UpdateMany(table, title, change) => {
                    let filter = values(json!({"title": {"eq": title}}));
                    json!(repositories.table(table)?.update_many(Some(&filter), &change).await?)
                }
                Act::Comment(table, key) => {
                    repositories
                        .table(table)?
                        .operation("comments", "post", &json!(key), &json!({"body": "Hi"}), &options)
                        .await?
                }
                Act::Titles(table) => {
                    let options = FindOptions {
                        limit: Some(1000),
                        ..FindOptions::default()
                    };
                    let found = repositories.table(table)?.find_many(None, &options).await?;
                    found.rows.iter().map(|row| row["title"].clone()).collect()
                }
            }
        };
        tx.commit().await.unwrap();
        Ok(answer)
    }
}
