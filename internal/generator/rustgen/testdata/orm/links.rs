//! The repositories of fixture-links-db on a SQLite file and on Postgres, over
//! the DDL the build writes for each: one script of plain IDs that a foreign
//! key holds (ForeignKey), one of them by a value, and pairs of fields that
//! hold the same value on both rows (within).

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};

const ADA: &str = "11111111-1111-4111-8111-111111111111";
const NOBODY: &str = "99999999-9999-4999-8999-999999999999";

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

/// A comment of Ada's under a photo, with the members given.
fn comment(album: &Value, photo: &Value, more: Value) -> Values {
    let mut members = values(json!({"albumId": album, "photoId": photo, "text": "fine", "author": ADA}));
    members.extend(values(more));
    members
}

/// Holds an answer to the refusal of a foreign key.
fn refused<T: std::fmt::Debug>(step: &str, answer: Result<T, Error>) {
    match &answer {
        Err(Error::Constraint(constraint)) if constraint.kind == ConstraintKind::ForeignKey => {}
        other => panic!("{step}: {other:?}, want the refusal of a foreign key"),
    }
}

/// Holds an answer to the refusal of a merge that would part a pair.
fn parted(step: &str, answer: Result<MergeResult, Error>) {
    match &answer {
        Err(Error::Merge { code, .. }) if *code == "parted" => {}
        other => panic!("{step}: {other:?}, want a merge refused as parted"),
    }
}

/// The rows both scripts begin with: Ada, two albums of hers and a photo of
/// each, then a comment and one that answers it.
macro_rules! rows {
    ($orm:ident, $run:ident) => {{
        let members = $orm.member().unwrap();
        if $run!(members.untyped().find_one(Some(&values(json!({"id": {"eq": ADA}}))), &FindOptions::default())).expect("read Ada").is_none() {
            $run!(members.untyped().create_one(&values(json!({"id": ADA, "name": "Ada", "email": "ada@example.com"})))).expect("Ada");
        }
        let albums = $orm.album().unwrap();
        let trip = $run!(albums.untyped().create_one(&values(json!({"title": "Trip"})))).expect("an album")["id"].clone();
        let party = $run!(albums.untyped().create_one(&values(json!({"title": "Party"})))).expect("an album")["id"].clone();
        let photos = $orm.photo().unwrap();
        let pier = $run!(photos.untyped().create_one(&values(json!({"albumId": trip, "slot": "pier"})))).expect("a photo")["id"].clone();
        let cake = $run!(photos.untyped().create_one(&values(json!({"albumId": party, "slot": "cake"})))).expect("a photo")["id"].clone();
        let comments = $orm.comment().unwrap();
        let first = $run!(comments.untyped().create_one(&comment(&trip, &pier, json!({})))).expect("a comment")["id"].clone();
        let answer = $run!(comments.untyped().create_one(&comment(&trip, &pier, json!({"replyTo": first})))).expect("an answer")["id"].clone();
        (trip, party, pier, cake, first, answer)
    }};
}

/// Writes that the database refuses, each on its own, and a delete.
macro_rules! writes {
    ($orm:ident, $run:ident) => {{
        let plain = WriteOptions::default();
        let (trip, party, pier, cake, first, answer) = rows!($orm, $run);
        let comments = $orm.comment().unwrap();
        let comments = comments.untyped();
        let frames = $orm.frame().unwrap();
        let labels = $orm.label().unwrap();
        let photos = $orm.photo().unwrap();
        let members = $orm.member().unwrap();

        // A write that names nothing, by a key and by a value.
        refused("an author nobody is", $run!(comments.create_one(&comment(&trip, &pier, json!({"author": NOBODY})))));
        refused("an address nobody has", $run!(comments.create_one(&comment(&trip, &pier, json!({"reviewer": "nobody@example.com"})))));
        refused("an answer to no comment", $run!(comments.create_one(&comment(&trip, &pier, json!({"replyTo": NOBODY})))));
        refused("a frame of no photo", $run!(frames.untyped().create_one(&values(json!({"wall": "north", "place": "1", "photo": NOBODY})))));

        // A pair holds the same value on both rows, whichever side changes.
        refused("another album than the photo's", $run!(comments.create_one(&comment(&party, &pier, json!({})))));
        refused("another album than the comment's", $run!(comments.create_one(&comment(&party, &cake, json!({"replyTo": first})))));
        refused("a comment that moves alone", $run!(comments.update_one(&answer, &values(json!({"albumId": party})), &plain)));
        refused("a photo of another album", $run!(comments.update_one(&answer, &values(json!({"photoId": cake})), &plain)));
        refused("a photo that moves alone", $run!(photos.untyped().update_one(&pier, &values(json!({"albumId": party})), &plain)));
        $run!(frames.untyped().create_one(&values(json!({"wall": "west", "place": "1", "photo": pier})))).expect("a frame");
        refused("a label on another wall", $run!(labels.untyped().create_one(&values(json!({"wall": "east", "place": "1", "text": "Pier"})))));
        $run!(labels.untyped().create_one(&values(json!({"wall": "west", "place": "1", "text": "Pier"})))).expect("a label");

        // A plain ID is filtered as any other field is.
        let held = $run!(comments.find_many(Some(&values(json!({"author": {"eq": ADA}, "replyTo": {"eq": first}}))), &FindOptions::default())).expect("the answer");
        assert_eq!(held.rows.iter().map(|row| row["id"].clone()).collect::<Vec<_>>(), [answer.clone()]);

        // A delete does what onDelete says, and SET NULL leaves the pair.
        let eve = $run!(members.untyped().create_one(&values(json!({"name": "Eve", "email": "eve@example.com"})))).expect("Eve")["id"].clone();
        let theirs = $run!(comments.create_one(&comment(&trip, &pier, json!({"author": eve})))).expect("Eve's comment")["id"].clone();
        let asked = $run!(comments.create_one(&comment(&trip, &pier, json!({"replyTo": first, "reviewer": "eve@example.com"})))).expect("a comment")["id"].clone();
        $run!(comments.delete_one(&first, &plain)).expect("delete the comment");
        $run!(members.untyped().delete_one(&eve, &plain)).expect("delete Eve");
        let row = $run!(comments.get_one(&asked)).expect("read it");
        assert_eq!(json!([row["albumId"], row["photoId"], row["replyTo"], row["reviewer"]]), json!([trip, pier, null, null]));
        assert!($run!(comments.find_one(Some(&values(json!({"id": {"eq": theirs}}))), &FindOptions::default())).expect("look for it").is_none());
        refused("who made an album", $run!(members.untyped().delete_one(&json!(ADA), &plain)));
        refused("a photo in a frame", $run!(photos.untyped().delete_one(&pier, &plain)));
    }};
}

/// Merges, over repositories in a transaction.
macro_rules! merges {
    ($orm:ident, $run:ident) => {{
        let (trip, party, pier, cake, first, answer) = rows!($orm, $run);
        let comments = $orm.comment().unwrap();
        let comments = comments.untyped();
        let photos = $orm.photo().unwrap();
        let members = $orm.member().unwrap();
        let links = |row: &Values| json!([row["albumId"], row["photoId"], row["replyTo"]]);

        parted("a photo of another album", $run!(photos.untyped().merge_into(&pier, &cake)));
        let dune = $run!(photos.untyped().create_one(&values(json!({"albumId": trip, "slot": "dune", "originalId": pier})))).expect("a photo")["id"].clone();
        let crop = $run!(photos.untyped().create_one(&values(json!({"albumId": trip, "slot": "crop"})))).expect("a photo")["id"].clone();
        let merged = $run!(photos.untyped().merge_into(&pier, &crop)).expect("a merge in one album");
        assert_eq!(serde_json::to_value(&merged.repointed).unwrap(), json!({"Comment": 2, "Photo": 1}));
        assert_eq!($run!(photos.untyped().get_one(&dune)).expect("read it")["originalId"], crop);

        // Both sides of the pairs move with their album.
        $run!($orm.album().unwrap().untyped().merge_into(&trip, &party)).expect("a merge of two albums");
        let row = $run!(comments.get_one(&answer)).expect("read it");
        assert_eq!(links(&row), json!([party, crop, first]));

        // A link by a value moves to the value of the row that stays.
        let cyd = $run!(members.untyped().create_one(&values(json!({"name": "Cyd", "email": "cyd@example.com"})))).expect("Cyd")["id"].clone();
        let dee = $run!(members.untyped().create_one(&values(json!({"name": "Dee"})))).expect("Dee")["id"].clone();
        let asked = $run!(comments.create_one(&comment(&party, &cake, json!({"author": cyd, "reviewer": "cyd@example.com"})))).expect("a comment")["id"].clone();
        parted("a member with no address", $run!(members.untyped().merge_into(&cyd, &dee)));
        $run!(members.untyped().merge_into(&cyd, &json!(ADA))).expect("a merge of two members");
        let row = $run!(comments.get_one(&asked)).expect("read it");
        assert_eq!(row["reviewer"], json!("ada@example.com"));
    }};
}

#[test]
fn links_beyond_a_relation_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection.execute_batch("PRAGMA foreign_keys = ON").expect("hold the keys");
    connection.execute_batch(include_str!("../create.sql")).expect("create the tables");
    {
        let orm = sqlite::Repositories::new(&connection).unwrap().acting(Some(ADA.to_owned()));
        writes!(orm, at_once);
    }
    let transaction = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate).expect("begin");
    {
        let orm = sqlite::Repositories::new(&transaction).unwrap().acting(Some(ADA.to_owned()));
        merges!(orm, at_once);
        // A merge of two albums has the keys wait until the commit.
        orm.comment().unwrap().untyped().update_many(None, &values(json!({"photoId": NOBODY}))).expect("a statement that the commit refuses");
    }
    let refusal = transaction.commit().expect_err("a commit of comments under no photo");
    assert!(refusal.to_string().contains("FOREIGN KEY"), "{refusal}");
    let transaction = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate).expect("begin");
    {
        let orm = sqlite::Repositories::new(&transaction).unwrap().acting(Some(ADA.to_owned()));
        merges!(orm, at_once);
    }
    transaction.commit().expect("commit");
    println!("the script ran on SQLite");
}

#[tokio::test]
async fn links_beyond_a_relation_on_postgres() {
    let dsn = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL").expect("the database's URL");
    let schema = format!("orm_links_rust_{}", std::process::id());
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
            writes!(orm, awaited);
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
