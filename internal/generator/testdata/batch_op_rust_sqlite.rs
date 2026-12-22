//! The store of tests/batch.rs on a SQLite file of the test's own, holding
//! fixture-batch-op-db's tables.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::orm::sqlite::{rusqlite, Database};
use api::{Handlers, Implementations};

use crate::App;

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
        let dir = std::env::temp_dir().join(format!("batch-rust-sqlite-{nanos}"));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("batch.sqlite");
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

    pub fn implementations(&self, handlers: Handlers) -> Implementations {
        Implementations::new(handlers, Arc::clone(&self.database))
    }

    pub async fn execute(&self, sql: &str) {
        self.database
            .write(|connection| {
                connection.execute_batch(sql).unwrap();
                Ok::<_, api::runtime::orm::Error>(())
            })
            .unwrap();
    }

    /// The first column of the rows `sql` reads, each a text.
    pub async fn texts(&self, sql: &str) -> Vec<String> {
        self.database
            .read(|connection| {
                let mut statement = connection.prepare(sql).unwrap();
                let rows = statement.query_map([], |row| row.get(0)).unwrap();
                Ok::<_, api::runtime::orm::Error>(rows.map(Result::unwrap).collect())
            })
            .unwrap()
    }
}

/// The database's own cases, of which a file has none: one write runs at a
/// time.
pub async fn cases(_: &App, _: &str) {}
