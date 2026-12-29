//! fixture-checks-db's repositories on a SQLite file and on Postgres: a delete
//! of a member empties the link of a grant, which then breaks a `@check` of the
//! grants, and the error names that check and its table.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};

/// A call of a SQLite repository, which answers at once.
macro_rules! at_once {
    ($call:expr) => {
        $call
    };
}

/// A call of a Postgres repository, which is awaited.
macro_rules! awaited {
    ($call:expr) => {
        $call.await
    };
}

/// A map of members.
fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

macro_rules! script {
    ($orm:ident, $run:ident) => {{
        let members = $orm.member().unwrap();
        let members = members.untyped();
        let grants = $orm.grant().unwrap();
        let grants = grants.untyped();
        let ada = $run!(members.create_one(&values(json!({"email": "ada@example.com"})))).expect("ada");
        let ben = $run!(members.create_one(&values(json!({"email": "ben@example.com"})))).expect("ben");
        // Before 2026, so the check proof says nothing of it.
        let grant = json!({
            "scope": "personal", "requesterId": ada["id"], "memberId": ben["id"], "createdFor": "2025-06-01T09:00:00Z"
        });
        $run!(grants.create_one(&values(grant))).expect("a grant");
        match $run!(members.delete_one(&ben["id"], &WriteOptions::default())) {
            Err(Error::CheckViolation(broken)) => {
                assert_eq!((broken.table.as_str(), broken.check.name.as_str()), ("Grant", "personal"));
                assert_eq!(broken.check.message, "Choose whose access it is.");
            }
            other => panic!("{other:?} names no check"),
        }
    }};
}

#[test]
fn a_delete_names_the_check_of_another_table_on_sqlite() {
    let connection = rusqlite::Connection::open_in_memory().expect("open");
    connection.execute_batch(include_str!("../create.sql")).expect("create the tables");
    connection.execute_batch("PRAGMA foreign_keys = ON").expect("hold the links");
    let orm = sqlite::Repositories::new(&connection).unwrap();
    script!(orm, at_once);
    println!("the script ran on SQLite");
}

#[tokio::test]
async fn a_delete_names_the_check_of_another_table_on_postgres() {
    let dsn = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL").expect("the database's URL");
    let schema = format!("orm_check_other_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config.connect(tokio_postgres::NoTls).await.expect("connect");
    tokio::spawn(connection);
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager).max_size(2).build().expect("the pool");
    {
        let client = pool.get().await.expect("a connection");
        client.batch_execute(include_str!("../postgres/create.sql")).await.expect("create the tables");
        let orm = postgres::Repositories::new(&client).unwrap();
        script!(orm, awaited);
    }
    drop(pool);
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.expect("drop the schema");
    println!("the script ran on Postgres");
}
