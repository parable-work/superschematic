//! A row that breaks a `@check` of its table through the generated
//! repositories: the error names the check, for a plain table and for one
//! whose rows the rules' core writes. On a SQLite file and, with
//! SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, on Postgres, through `$run`.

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

/// The table and the check a refused write names, and its sentence.
fn broken<T: std::fmt::Debug>(refused: Result<T, Error>) -> (String, String, Vec<String>, String) {
    let error = refused.expect_err("the row breaks a check");
    let sentence = error.to_string();
    match error {
        Error::CheckViolation(broken) => (
            broken.table,
            broken.check.name,
            broken.check.under,
            sentence,
        ),
        other => panic!("{other:?} names no check"),
    }
}

/// The check `field`'s text breaks in `table`.
fn named(table: &str, field: &str) -> (String, String, Vec<String>, String) {
    (
        table.to_owned(),
        format!("allowed_{field}"),
        vec![field.to_owned()],
        format!("Choose another {field}."),
    )
}

/// A plain table's row.
macro_rules! plain {
    ($orm:expr, $run:ident) => {{
        let orm = $orm;
        let sheets = orm.sheet().unwrap();
        let sheets = sheets.untyped();
        assert_eq!(
            broken($run!(sheets.create_one(&values(json!({"name": "forbidden"}))))),
            named("Sheet", "name")
        );
    }};
}

/// A row that the core writes, which on Postgres needs a transaction.
macro_rules! through_the_core {
    ($orm:expr, $run:ident) => {{
        let orm = $orm;
        let sheets = orm.sheet().unwrap();
        let sheets = sheets.untyped();
        let sheet = $run!(sheets.create_one(&values(json!({"name": "One"})))).expect("a sheet");
        let rows = orm.row().unwrap();
        let rows = rows.untyped();
        let row = |title: &str| values(json!({"sheetId": sheet["id"], "title": title}));
        assert_eq!(
            broken($run!(rows.create_one(&row("forbidden")))),
            named("Row", "title")
        );
        let held = $run!(rows.create_one(&row("a1"))).expect("a row");
        assert_eq!(
            broken($run!(rows.update_one(
                &held["id"],
                &values(json!({"title": "forbidden"})),
                &WriteOptions::default()
            ))),
            named("Row", "title")
        );
    }};
}

#[test]
fn a_refused_row_names_its_check_on_sqlite() {
    let connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create the tables");
    plain!(sqlite::Repositories::new(&connection).unwrap(), at_once);
    through_the_core!(sqlite::Repositories::new(&connection).unwrap(), at_once);
}

#[tokio::test]
async fn a_refused_row_names_its_check_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_check_violation_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config
        .connect(tokio_postgres::NoTls)
        .await
        .expect("connect");
    tokio::spawn(connection);
    admin
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager)
        .max_size(2)
        .build()
        .expect("the pool");
    let mut client = pool.get().await.expect("a connection");
    client
        .batch_execute(include_str!("../postgres/create.sql"))
        .await
        .expect("the tables");
    plain!(postgres::Repositories::new(&client).unwrap(), awaited);
    {
        let transaction = client.transaction().await.expect("begin");
        through_the_core!(postgres::Repositories::new(&transaction).unwrap(), awaited);
        transaction.commit().await.expect("commit");
    }
    drop(client);
    drop(pool);
    admin
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .expect("drop the schema");
    println!("the repositories ran on Postgres");
}
