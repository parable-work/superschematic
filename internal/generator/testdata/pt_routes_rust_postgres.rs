//! The store of tests/restores.rs on Postgres: a schema of the test's own at
//! PT_ROUTES_DATABASE_URL, holding fixture-pt-routes-db's tables.

use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use api::runtime::postgres::Pool;
use api::{Handlers, Implementations};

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
        let url = std::env::var("PT_ROUTES_DATABASE_URL").expect("PT_ROUTES_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("pt_routes_rust_{nanos}");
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
        let client = self.pool.get().await.unwrap();
        client.batch_execute(&format!("DROP SCHEMA {} CASCADE", self.schema)).await.unwrap();
    }

    pub fn implementations(&self, handlers: Handlers) -> Implementations {
        Implementations::new(handlers, self.pool.clone())
    }
}
