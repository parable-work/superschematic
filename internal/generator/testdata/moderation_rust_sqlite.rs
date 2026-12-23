//! The store of tests/moderation.rs on SQLite: a file of the test's own,
//! holding fixture-moderation-db's tables.

use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::moderation::sqlite::{SqliteModerationService, SqliteServiceOptions};
use api::runtime::orm::sqlite::{rusqlite, Database};
use api::{Handlers, Implementations};
use rusqlite::Connection;

use crate::{authenticator, targets};

pub struct Store {
    connection: Arc<Mutex<Connection>>,
    dir: PathBuf,
}

impl Store {
    pub async fn open() -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let dir = std::env::temp_dir().join(format!("moderation-rust-{nanos}"));
        std::fs::create_dir_all(&dir).unwrap();
        let connection = Connection::open(dir.join("moderation.sqlite")).unwrap();
        connection.execute_batch(include_str!("../../create.sql")).unwrap();
        Self { connection: Arc::new(Mutex::new(connection)), dir }
    }

    pub async fn close(self) {
        std::fs::remove_dir_all(&self.dir).unwrap();
    }

    pub fn implementations(&self) -> Implementations {
        let service = SqliteModerationService::new(SqliteServiceOptions {
            connection: Arc::clone(&self.connection),
            reports_table: "moderation_report".to_owned(),
            restrictions_table: "moderation_restriction".to_owned(),
            audit_table: "moderation_decision".to_owned(),
            escalations_table: Some("platform_escalation_queue".to_owned()),
            targets: targets(),
            read_target: None,
            permissions_of: None,
            memory_store: None,
            notifier: None,
            clock: None,
            on_best_effort_err: None,
        });
        let handlers = Handlers { authenticator: authenticator(service.reader()) };
        let database = Arc::new(Database::open(self.dir.join("moderation.sqlite")).unwrap());
        Implementations::new(handlers, database, Arc::new(service))
    }

    pub async fn execute(&self, sql: &str) {
        self.connection.lock().unwrap().execute_batch(sql).unwrap();
    }

    /// The columns of the first row `sql` reads, each a text.
    pub async fn row(&self, sql: &str) -> Vec<String> {
        let connection = self.connection.lock().unwrap();
        let mut statement = connection.prepare(sql).unwrap();
        let columns = statement.column_count();
        statement.query_row([], |row| (0..columns).map(|i| row.get(i)).collect()).unwrap()
    }
}
