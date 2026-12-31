//! The repositories of fixture-index-keys-db on a SQLite file and on
//! Postgres, over the DDL the build writes for each: one script of upserts by
//! a key of several parts, one of them an expression, and over a unique index
//! that holds deleted rows; and one of a merge over both, in a transaction.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};

const ADA: &str = "11111111-1111-4111-8111-111111111111";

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

fn taken<T: std::fmt::Debug>(answer: &Result<T, Error>) -> bool {
    matches!(answer, Err(Error::Constraint(constraint)) if constraint.kind == ConstraintKind::Unique)
}

/// A row's members named, as one JSON value.
fn members(row: &Values, names: &[&str]) -> Value {
    names.iter().map(|name| row[*name].clone()).collect()
}

/// The upserts, over repositories outside a transaction.
macro_rules! upserts {
    ($orm:ident, $run:ident) => {{
        let plain = WriteOptions::default();
        let spaces = $orm.space().unwrap();
        let here = $run!(spaces.untyped().create_one(&values(json!({"name": "here"})))).expect("a space")["id"].clone();
        let there = $run!(spaces.untyped().create_one(&values(json!({"name": "there"})))).expect("a space")["id"].clone();
        let articles = $orm.article().unwrap();
        let on = ["space", "title"];
        let article = |space: &Value, title: &str, views: u32| values(json!({"spaceId": space, "title": title, "views": views}));
        let views = |views: u32| values(json!({"views": views}));

        // A field and an expression: another case of the title is its row,
        // and another space's row is another.
        let first = $run!(articles.untyped().upsert_one(&article(&here, "Start", 1), &on, &views(1), UpsertOptions::default())).expect("the first");
        let other = $run!(articles.untyped().upsert_one(&article(&there, "START", 5), &on, &views(5), UpsertOptions::default())).expect("in another space");
        assert_eq!((first.status, other.status), (UpsertStatus::Inserted, UpsertStatus::Inserted));
        let again = $run!(articles.untyped().upsert_one(&article(&here, "sTART", 9), &on, &views(2), UpsertOptions::default())).expect("again");
        assert_eq!(again.status, UpsertStatus::Updated);
        assert_eq!(members(&again.row, &["id", "title", "views"]), json!([first.row["id"], "Start", 2.0]));
        let kept = $run!(articles.untyped().upsert_one(&article(&here, "START", 9), &on, &Values::new(), UpsertOptions::default())).expect("kept");
        assert_eq!(kept.status, UpsertStatus::Unchanged);
        assert_eq!(members(&kept.row, &["id", "title", "views"]), json!([first.row["id"], "Start", 2.0]));

        let batch = [article(&there, "start", 5), article(&here, "START", 8), article(&here, "a, \"b\"", 3)];
        let changed = UpsertManyOptions { only_if_changed: true, ..Default::default() };
        let many = $run!(articles.untyped().upsert_many(&batch, &on, &["views"], changed)).expect("a batch");
        assert_eq!(
            many.iter().map(|row| row.status).collect::<Vec<_>>(),
            [UpsertStatus::Unchanged, UpsertStatus::Updated, UpsertStatus::Inserted]
        );
        assert_eq!(members(&many[0].row, &["id", "views"]), json!([other.row["id"], 5.0]));
        assert_eq!(members(&many[1].row, &["id", "title", "views"]), json!([first.row["id"], "Start", 8.0]));
        assert_eq!(members(&many[2].row, &["title", "views"]), json!(["a, \"b\"", 3.0]));
        let twice = [article(&here, "Twice", 1), article(&here, "TWICE", 2)];
        assert!($run!(articles.untyped().upsert_many(&twice, &on, &["views"], UpsertManyOptions::default())).is_err());

        // Two expressions over one field, and one over none.
        let keywords = $orm.keyword().unwrap();
        let keyword = |word: &str, kind: &str, weight: u32| values(json!({"word": word, "kind": kind, "weight": weight}));
        let on = ["word", "kind"];
        let word = $run!(keywords.untyped().upsert_one(&keyword("Graph", "topic", 1), &on, &Values::new(), UpsertOptions::default())).expect("a word");
        let batch = [keyword("GRAPH", "topic", 7), keyword("graph", "person", 8)];
        let words = $run!(keywords.untyped().upsert_many(&batch, &on, &["weight"], UpsertManyOptions::default())).expect("words");
        assert_eq!((words[0].status, words[1].status), (UpsertStatus::Updated, UpsertStatus::Inserted));
        assert_eq!(members(&words[0].row, &["id", "word", "weight"]), json!([word.row["id"], "Graph", 7.0]));
        let runs = $orm.import_run().unwrap();
        let open = values(json!({"spaceId": here, "open": true, "step": "read"}));
        let step = values(json!({"step": "write"}));
        let run = $run!(runs.untyped().upsert_one(&open, &["space"], &step, UpsertOptions::default())).expect("a run");
        let next = $run!(runs.untyped().upsert_one(&open, &["space"], &step, UpsertOptions::default())).expect("the open run");
        assert_eq!((run.status, next.status), (UpsertStatus::Inserted, UpsertStatus::Updated));
        assert_eq!(members(&next.row, &["id", "step"]), json!([run.row["id"], "write"]));
        assert!(taken(&$run!(runs.untyped().create_one(&open))), "a second open run");

        // A unique index that holds deleted rows.
        let requests = $orm.import_request().unwrap();
        let request = values(json!({"spaceId": here, "token": "t1"}));
        let row = $run!(requests.untyped().create_one(&request)).expect("a request");
        $run!(requests.untyped().delete_one(&row["id"], &plain)).expect("delete it");
        assert!(taken(&$run!(requests.untyped().create_one(&request))), "a deleted row's token");
        let on = ["space", "token"];
        let note = values(json!({"note": "second"}));
        let met = $run!(requests.untyped().upsert_one(&request, &on, &note, UpsertOptions::default()));
        assert!(matches!(met, Err(Error::NotFound(_))), "{met:?}");
        let met = $run!(requests.untyped().upsert_many(&[request.clone()], &on, &["note"], UpsertManyOptions::default()));
        assert!(matches!(met, Err(Error::NotFound(_))), "{met:?}");
        let back = $run!(requests.untyped().restore(&row["id"], &Values::new(), &plain)).expect("restore it");
        assert_eq!(members(&back, &["id", "token", "note", "deletedAt"]), json!([row["id"], "t1", null, null]));
        let other = $run!(requests.untyped().create_one(&values(json!({"spaceId": here, "token": "t2"})))).expect("another");
        $run!(requests.untyped().delete_one(&other["id"], &plain)).expect("delete it");
        let restored = $run!(requests.untyped().restore(&other["id"], &values(json!({"token": "t1"})), &plain));
        assert!(taken(&restored), "a restore that takes a value another row holds: {restored:?}");
    }};
}

/// A merge, over repositories in a transaction.
macro_rules! merges {
    ($orm:ident, $run:ident) => {{
        let plain = WriteOptions::default();
        let spaces = $orm.space().unwrap();
        let from = $run!(spaces.untyped().create_one(&values(json!({"name": "from"})))).expect("a space")["id"].clone();
        let into = $run!(spaces.untyped().create_one(&values(json!({"name": "into"})))).expect("a space")["id"].clone();
        let requests = $orm.import_request().unwrap();
        for (token, from_gone, into_gone) in
            [("both live", false, false), ("into deleted", false, true), ("from deleted", true, false), ("both deleted", true, true)]
        {
            for (space, note, gone) in [(&from, "from", from_gone), (&into, "into", into_gone)] {
                let row = $run!(requests.untyped().create_one(&values(json!({"spaceId": space, "token": token, "note": note})))).expect("a request");
                if gone {
                    $run!(requests.untyped().delete_one(&row["id"], &plain)).expect("delete it");
                }
            }
        }
        let articles = $orm.article().unwrap();
        for (space, title) in [(&from, "Welcome"), (&from, "Only here"), (&into, "WELCOME")] {
            $run!(articles.untyped().create_one(&values(json!({"spaceId": space, "title": title})))).expect("an article");
        }
        let runs = $orm.import_run().unwrap();
        for (space, open) in [(&from, true), (&from, false), (&into, true)] {
            $run!(runs.untyped().create_one(&values(json!({"spaceId": space, "open": open})))).expect("a run");
        }
        let merged = $run!(spaces.untyped().merge_into(&from, &into)).expect("merge");
        assert_eq!(serde_json::to_value(&merged.deleted).unwrap(), json!({"Article": 1, "ImportRequest": 4, "ImportRun": 1}));
        assert_eq!(serde_json::to_value(&merged.repointed).unwrap(), json!({"Article": 1, "ImportRequest": 1, "ImportRun": 1}));
        let held = $run!(requests.untyped().find_many(
            Some(&values(json!({"spaceId": {"eq": into}}))),
            &FindOptions { include_deleted: true, ..Default::default() },
        ))
        .expect("the requests");
        let mut left: Vec<Value> = held.rows.iter().map(|row| json!([row["token"], row["note"], !row["deletedAt"].is_null()])).collect();
        left.sort_by_key(|row| row[0].as_str().unwrap().to_owned());
        assert_eq!(
            Value::Array(left),
            json!([["both deleted", "into", true], ["both live", "into", false], ["from deleted", "into", false], ["into deleted", "from", false]])
        );
    }};
}

#[test]
fn indexes_whose_keys_say_more_than_a_field_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection.execute_batch(include_str!("../create.sql")).expect("create the tables");
    {
        let orm = sqlite::Repositories::new(&connection).unwrap().acting(Some(ADA.to_owned()));
        upserts!(orm, at_once);
    }
    let transaction = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate).expect("begin");
    {
        let orm = sqlite::Repositories::new(&transaction).unwrap().acting(Some(ADA.to_owned()));
        merges!(orm, at_once);
    }
    transaction.commit().expect("commit");
    println!("the script ran on SQLite");
}

#[tokio::test]
async fn indexes_whose_keys_say_more_than_a_field_on_postgres() {
    let dsn = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL").expect("the database's URL");
    let schema = format!("orm_index_keys_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config.connect(tokio_postgres::NoTls).await.expect("connect");
    tokio::spawn(connection);
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager).max_size(2).build().expect("the pool");
    {
        let mut client = pool.get().await.expect("a connection");
        client.batch_execute(include_str!("../postgres/create.sql")).await.expect("create the tables");
        {
            let orm = postgres::Repositories::new(&client).unwrap().acting(Some(ADA.to_owned()));
            upserts!(orm, awaited);
        }
        let transaction = client.transaction().await.expect("begin");
        {
            let orm = postgres::Repositories::new(&transaction).unwrap().acting(Some(ADA.to_owned()));
            merges!(orm, awaited);
        }
        transaction.commit().await.expect("commit");
    }
    drop(pool);
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.expect("drop the schema");
    println!("the script ran on Postgres");
}
