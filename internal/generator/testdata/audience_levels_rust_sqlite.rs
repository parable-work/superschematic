//! The store of tests/levels.rs on a SQLite file of the test's own, holding
//! fixture-audience-levels-db's tables.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::database_types::orm::sqlite::Repositories;
use api::runtime::orm::sqlite::{rusqlite, Database};
use api::runtime::orm::{AccessCaller, Caller, Error, FindOptions, WriteOptions};
use api::runtime::bucket::InMemoryBucket;
use api::runtime::Principal;
use api::{Handlers, Implementations};
use serde_json::{json, Value};

use crate::{values, Act, Who};

pub struct Store {
    database: Arc<Database>,
    dir: std::path::PathBuf,
}

impl Drop for Store {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

impl Store {
    pub async fn open() -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let dir = std::env::temp_dir().join(format!("levels-rust-sqlite-{nanos}"));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("levels.sqlite");
        rusqlite::Connection::open(&path)
            .and_then(|connection| connection.execute_batch(include_str!("../../create.sql")))
            .unwrap();
        Self {
            database: Arc::new(Database::open(&path).unwrap()),
            dir,
        }
    }

    /// Removes the test's file, as a drop does.
    pub async fn close(self) {}

    pub fn implementations(&self, handlers: Handlers, bucket: Arc<InMemoryBucket>) -> Implementations {
        Implementations::new(handlers, Arc::clone(&self.database), bucket)
    }

    /// Runs `act` in a transaction as `who`, which commits when it answers
    /// and rolls back when it fails.
    pub async fn run(&self, who: Who<'_>, act: Act) -> Result<Value, Error> {
        self.database.write(|connection| {
            let repositories = Repositories::new(connection)?;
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
            Ok(match act {
                Act::Create(table, row) => Value::Object(repositories.table(table)?.create_one(&row)?),
                Act::Update(table, key, change) => {
                    Value::Object(repositories.table(table)?.update_one(&json!(key), &change, &options)?)
                }
                Act::UpdateMany(table, title, change) => {
                    let filter = values(json!({"title": {"eq": title}}));
                    json!(repositories.table(table)?.update_many(Some(&filter), &change)?)
                }
                Act::Comment(table, key) => {
                    repositories
                        .table(table)?
                        .operation("comments", "post", &json!(key), &json!({"body": "Hi"}), &options)?
                }
                Act::Titles(table) => {
                    let options = FindOptions {
                        limit: Some(1000),
                        ..FindOptions::default()
                    };
                    let found = repositories.table(table)?.find_many(None, &options)?;
                    found.rows.iter().map(|row| row["title"].clone()).collect()
                }
            })
        })
    }
}
