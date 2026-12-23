//! The store of tests/restores.rs on a SQLite file of the test's own,
//! holding fixture-pt-routes-db's tables.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::orm::sqlite::{rusqlite, Database};
use api::{Handlers, Implementations};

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
        let dir = std::env::temp_dir().join(format!("pt-routes-rust-sqlite-{nanos}"));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("restores.sqlite");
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
}
