//! The database of the importers' server on Postgres: a schema of the
//! server's own at DATABASE_URL.

use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use api::runtime::postgres::Pool;
use api::runtime::BoxError;
use serde_json::Value;

#[derive(Clone)]
pub struct Database {
    pool: Pool,
    schema: String,
}

async fn connect(config: &tokio_postgres::Config) -> Result<tokio_postgres::Client, BoxError> {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await?;
    tokio::spawn(connection);
    Ok(client)
}

impl Database {
    pub async fn open(create: &str) -> Result<Self, BoxError> {
        let mut config: tokio_postgres::Config = std::env::var("DATABASE_URL")?.parse()?;
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH)?.as_nanos();
        let schema = format!("importer_rust_{nanos}");
        let client = connect(&config).await?;
        client.batch_execute(&format!("CREATE SCHEMA {schema}")).await?;
        config.options(format!("-c search_path={schema},public"));
        connect(&config).await?.batch_execute(create).await?;
        let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
        Ok(Self { pool: Pool::builder(manager).max_size(8).build()?, schema })
    }

    pub fn db(&self) -> Pool {
        self.pool.clone()
    }

    /// Drops the server's schema.
    pub async fn close(self) -> Result<(), BoxError> {
        let client = self.pool.get().await?;
        client.batch_execute(&format!("DROP SCHEMA {} CASCADE", self.schema)).await?;
        Ok(())
    }

    /// The rows of a statement, each an object.
    pub async fn sql(&self, text: &str) -> Result<Value, BoxError> {
        let client = self.pool.get().await?;
        if !text.trim_start().starts_with("SELECT") {
            client.batch_execute(text).await?;
            return Ok(Value::Array(Vec::new()));
        }
        let text = format!("SELECT coalesce(json_agg(t), '[]')::text FROM ({text}) t");
        let rows: String = client.query_one(&text, &[]).await?.get(0);
        Ok(serde_json::from_str(&rows)?)
    }
}
