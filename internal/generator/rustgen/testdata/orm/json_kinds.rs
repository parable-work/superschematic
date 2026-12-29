//! The repositories of fixture-json-kinds-db on a SQLite file and on
//! Postgres, over the DDL the build writes for each: one script of creates and
//! updates of columns that hold one kind of JSON, as their types say.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};

const ADA: &str = "11111111-1111-4111-8111-111111111111";

/// A depot that SQL writes: on Postgres the repository does not write changes,
/// a native array of JSON values, as an array yet.
const DEPOT: &str = "00000000-0000-4000-8000-000000000001";
const DEPOT_ROW: &str = r#"INSERT INTO depot (id, signs) VALUES ('00000000-0000-4000-8000-000000000001', '{"door": "left"}')"#;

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

/// A parcel with a value of each required member, but those given.
fn parcel(given: Value) -> Values {
    let mut members = values(json!({
        "tags": ["a"],
        "stops": [{"street": "1 Main St", "city": "Oslo"}],
        "grid": [[1.0], []],
        "steps": ["pack"],
        "labels": {"size": "S"},
        "address": {"street": "2 Main St", "city": "Oslo"},
        "payload": 1
    }));
    members.extend(values(given));
    members
}

/// Holds an answer to a refusal of the write whose message says what.
fn refused<T: std::fmt::Debug>(answer: Result<T, Error>, says: &str) {
    match &answer {
        Err(Error::Invalid(message)) if message.contains(says) => {}
        other => panic!("{other:?}, want a refusal that says {says}"),
    }
}

macro_rules! script {
    ($orm:ident, $run:ident) => {{
        let plain = WriteOptions::default();
        let parcels = $orm.parcel().unwrap();
        let parcels = parcels.untyped();

        // Null is no value of a list, a map or an object: a create refuses it
        // as it refuses a missing one, and so does an update.
        for member in ["tags", "stops", "grid", "steps", "labels", "address"] {
            refused($run!(parcels.create_one(&parcel(json!({member: null})))), &format!("{member} is required"));
            let mut missing = parcel(json!({}));
            missing.remove(member);
            refused($run!(parcels.create_one(&missing)), &format!("{member} is required"));
        }
        let given = json!({"marks": ["m"], "former": {"street": "x", "city": "y"}, "notes": {"a": 1}});
        let row = $run!(parcels.create_one(&parcel(given))).expect("a parcel");
        for member in ["tags", "labels", "address"] {
            let null = values(json!({member: null}));
            refused($run!(parcels.update_one(&row["id"], &null, &plain)), &format!("{member} cannot be null"));
        }

        // An optional one is SQL NULL, and an empty one stays empty.
        let clear = values(json!({"marks": null, "former": null, "notes": null, "tags": [], "labels": {}}));
        let cleared = $run!(parcels.update_one(&row["id"], &clear, &plain)).expect("clear them");
        for (member, value) in values(json!({"marks": null, "former": null, "notes": null, "tags": [], "labels": {}})) {
            assert_eq!(cleared[&member], value, "{member}");
        }

        // A scalar that is a map is stored and read as one.
        let depots = $orm.depot().unwrap();
        let depots = depots.untyped();
        let depot = $run!(depots.get_one(&json!(DEPOT))).expect("a depot");
        assert_eq!(depot["signs"], json!({"door": "left"}));
        let bare = $run!(depots.update_one(&depot["id"], &values(json!({"signs": {}})), &plain)).expect("no signs");
        assert_eq!(bare["signs"], json!({}));
        refused($run!(depots.create_one(&values(json!({"signs": null, "changes": []})))), "signs is required");

        // One that leaves out a list or a map with a default takes it.
        assert_eq!(row["rules"], json!(["weigh", "seal"]));
        assert_eq!(row["limits"], json!({"height": 3, "weight": 20}));
        assert_eq!(row["seen"], json!([]));
        let given = $run!(parcels.create_one(&parcel(json!({"rules": [], "limits": {}, "seen": ["x"]})))).expect("given values");
        assert_eq!((&given["rules"], &given["limits"], &given["seen"]), (&json!([]), &json!({}), &json!(["x"])));
    }};
}

#[test]
fn columns_of_one_kind_of_json_on_sqlite() {
    let connection = rusqlite::Connection::open_in_memory().expect("open");
    connection.execute_batch(include_str!("../create.sql")).expect("create the tables");
    connection.execute_batch(DEPOT_ROW).expect("a depot");
    let orm = sqlite::Repositories::new(&connection).unwrap().acting(Some(ADA.to_owned()));
    script!(orm, at_once);

    // A column of any JSON value keeps the JSON null.
    let parcels = orm.parcel().unwrap();
    let any = parcels.untyped().create_one(&parcel(json!({"payload": null}))).expect("a payload of null");
    assert_eq!(any["payload"], Value::Null);
    println!("the script ran on SQLite");
}

#[tokio::test]
async fn columns_of_one_kind_of_json_on_postgres() {
    let dsn = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL").expect("the database's URL");
    let schema = format!("orm_json_kinds_rust_{}", std::process::id());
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
        client.batch_execute(DEPOT_ROW).await.expect("a depot");
        let orm = postgres::Repositories::new(&client).unwrap().acting(Some(ADA.to_owned()));
        script!(orm, awaited);
    }
    drop(pool);
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.expect("drop the schema");
    println!("the script ran on Postgres");
}
