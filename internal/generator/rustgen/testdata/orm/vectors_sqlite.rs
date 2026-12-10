//! The repositories of fixture-vectors-db on a SQLite file (#662): a vector
//! is TEXT that holds its JSON array, which the repository writes and reads
//! back as its numbers, held to its dimensions by the column's CHECK, and a
//! list of vectors a JSON array of them, as the Go ORM and the TypeScript
//! repositories hold them.

use db::orm::sqlite::{rusqlite, Repositories};
use db::orm::*;
use serde_json::{json, Value};

fn open() -> rusqlite::Connection {
    let connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create the tables");
    connection
}

fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

/// What the column of the one row of the table holds, as the file stores
/// it.
fn stored(
    connection: &rusqlite::Connection,
    table: &str,
    column: &str,
    title: &str,
) -> Option<String> {
    connection
        .query_row(
            &format!(
                "SELECT {column} FROM {table} WHERE {} = ?1",
                if table == "passage" { "title" } else { "text" }
            ),
            [title],
            |row| row.get(0),
        )
        .expect("read the column")
}

#[test]
fn a_vector_is_its_json_text() {
    let connection = open();
    let orm = Repositories::new(&connection).unwrap();
    let passages = orm.passage().unwrap();
    let passages = passages.untyped();

    let created = passages
        .create_one(&values(json!({
            "title": "north-east",
            "topic": "maps",
            "embedding": [0.7, 0.7, 0],
        })))
        .expect("create the passage");
    assert_eq!(created["embedding"], json!([0.7, 0.7, 0]));
    assert_eq!(created["titleEmbedding"], Value::Null);
    assert_eq!(
        stored(&connection, "passage", "embedding", "north-east").as_deref(),
        Some("[0.7,0.7,0]")
    );
    let id = created["id"].clone();

    // An update writes a vector that may be null, and every read reads it
    // back as its numbers.
    let updated = passages
        .update_one(
            &id,
            &values(json!({"titleEmbedding": [0.25, -0.5, 1e-7]})),
            &WriteOptions::default(),
        )
        .expect("update the passage");
    assert_eq!(updated["titleEmbedding"], json!([0.25, -0.5, 1e-7]));
    let read = passages.get_one(&id).expect("read the passage");
    assert_eq!(read["embedding"], json!([0.7, 0.7, 0]));
    assert_eq!(read["titleEmbedding"], json!([0.25, -0.5, 1e-7]));

    // The column's CHECK holds a vector to its dimensions.
    assert!(passages
        .create_one(&values(json!({"title": "flat", "embedding": [1, 2]})))
        .is_err());

    // 1024 dimensions.
    let wide: Vec<f64> = (0..1024).map(|i| if i == 7 { 1.0 } else { 0.0 }).collect();
    let embeddings = orm.text_embedding().unwrap();
    let embeddings = embeddings.untyped();
    let seven = embeddings
        .create_one(&values(json!({"text": "seven", "embedding": wide})))
        .expect("create the text embedding");
    let read = embeddings
        .get_one(&seven["id"])
        .expect("read the text embedding");
    assert_eq!(read["embedding"], json!(wide));
}

#[test]
fn a_halfvec_and_a_list_of_vectors_are_json_text_at_full_precision() {
    let connection = open();
    let orm = Repositories::new(&connection).unwrap();
    let summaries = orm.summary().unwrap();
    let summaries = summaries.untyped();

    let east = summaries
        .create_one(&values(json!({
            "text": "east",
            "embedding": [0.1, 1, 0],
            "chunks": [[0.5, -1, 2], [0.25, 0, -0.125]],
        })))
        .expect("create the summary");
    assert_eq!(east["embedding"], json!([0.1, 1, 0]));
    assert_eq!(east["chunks"], json!([[0.5, -1, 2], [0.25, 0, -0.125]]));
    assert_eq!(
        stored(&connection, "summary", "chunks", "east").as_deref(),
        Some("[[0.5,-1,2],[0.25,0,-0.125]]")
    );
    let read = summaries.get_one(&east["id"]).expect("read the summary");
    assert_eq!(read["embedding"], json!([0.1, 1, 0]));
    assert_eq!(read["chunks"], json!([[0.5, -1, 2], [0.25, 0, -0.125]]));

    let updated = summaries
        .update_one(
            &east["id"],
            &values(json!({"chunks": [[1, 2, 3]]})),
            &WriteOptions::default(),
        )
        .expect("update the summary");
    assert_eq!(updated["chunks"], json!([[1, 2, 3]]));
    let cleared = summaries
        .update_one(
            &east["id"],
            &values(json!({"chunks": null})),
            &WriteOptions::default(),
        )
        .expect("clear the chunks");
    assert_eq!(cleared["chunks"], Value::Null);
    assert_eq!(stored(&connection, "summary", "chunks", "east"), None);
}
