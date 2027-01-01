//! Serves fixture-nulls-api over the SQLite file it is given, where it makes
//! the tables of the DDL it is given, and writes the address it listens on.
//! Every request's caller is one user.

use std::sync::Arc;

use api::runtime::orm::sqlite::{rusqlite, Database};
use api::runtime::{ApiError, Authenticator, Principal};
use api::{build_router, Handlers, Implementations};
use async_trait::async_trait;

struct One;

#[async_trait]
impl Authenticator for One {
    async fn authenticate(&self, _request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(Some(Principal::new("00000000-0000-4000-8000-000000000001", [""; 0])))
    }
}

#[tokio::main]
async fn main() {
    let mut args = std::env::args().skip(1);
    let (ddl, path) = (args.next().unwrap(), args.next().unwrap());
    let ddl = std::fs::read_to_string(ddl).unwrap();
    rusqlite::Connection::open(&path)
        .and_then(|connection| connection.execute_batch(&ddl))
        .unwrap();
    let database = Arc::new(Database::open(std::path::Path::new(&path)).unwrap());
    let keys = api::tables::field_keys(&api::config::load_env_config().unwrap()).unwrap();
    let handlers = Handlers {
        authenticator: Arc::new(One),
    };
    let router = build_router(Implementations::new(handlers, database, keys));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    println!("{}", listener.local_addr().unwrap());
    axum::serve(listener, router).await.unwrap();
}
