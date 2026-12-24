//! The store of tests/moderation.rs on Postgres: a schema of the test's own
//! at MODERATION_DATABASE_URL, holding fixture-moderation-db's tables.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::moderation::postgres::{PostgresModerationService, PostgresServiceOptions};
use api::runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use api::runtime::postgres::Pool;
use api::{Handlers, Implementations};
use tokio_postgres::SimpleQueryMessage;

use crate::{authenticator, targets};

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
        let url = std::env::var("MODERATION_DATABASE_URL").expect("MODERATION_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("moderation_rust_{nanos}");
        connect(&config).await.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
        config.options(format!("-c search_path={schema},public"));
        connect(&config).await.batch_execute(include_str!("../../create.sql")).await.unwrap();
        let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
        Self {
            pool: Pool::builder(manager).max_size(4).build().unwrap(),
            schema,
        }
    }

    /// Drops the test's schema.
    pub async fn close(self) {
        self.execute(&format!("DROP SCHEMA {} CASCADE", self.schema)).await;
    }

    pub fn implementations(&self) -> Implementations {
        let service = PostgresModerationService::new(PostgresServiceOptions {
            pool: self.pool.clone(),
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
        Implementations::new(handlers, self.pool.clone(), Arc::new(service))
    }

    pub async fn execute(&self, sql: &str) {
        self.pool.get().await.unwrap().batch_execute(sql).await.unwrap();
    }

    /// The columns of the first row `sql` reads, each as its text.
    pub async fn row(&self, sql: &str) -> Vec<String> {
        let answer = self.pool.get().await.unwrap().simple_query(sql).await.unwrap();
        let row = answer.iter().find_map(|message| match message {
            SimpleQueryMessage::Row(row) => Some(row),
            _ => None,
        });
        let row = row.unwrap_or_else(|| panic!("{sql} reads no row"));
        (0..row.len()).map(|i| row.get(i).unwrap().to_owned()).collect()
    }
}
