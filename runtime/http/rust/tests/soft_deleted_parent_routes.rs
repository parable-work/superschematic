//! A table operation under a parent the path names stops for a soft-deleted
//! parent (#1046): every kind is the 404 of the parent before it reads or
//! writes a row, on a SQLite file, as the TypeScript runtime's table routes
//! and the Go server's handlers answer.

#![cfg(feature = "sqlite")]

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::routes::{TableOperation, TableRequest};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Repositories};
use superschematic_http_runtime::orm::{Definition, Values};

/// A doc, which keeps its deleted rows, a folder, which keeps none, and
/// an item under one of each.
const DOCS_SQLITE: &str = r#"{
  "dialect": "sqlite",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS NOT ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT 1", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS NOT (%s)", "never": "FALSE", "null": "NULL"
  },
  "defaultLimit": 100,
  "tables": [{
    "name": "Doc",
    "table": "doc",
    "key": "id",
    "softDelete": true,
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "doc.id", "key": true, "required": true, "filter": ["eq"]},
      {"name": "title", "column": "title", "field": "title", "qualified": "doc.title", "required": true},
      {"name": "deletedAt", "column": "deleted_at", "field": "deletedAt", "qualified": "doc.deleted_at", "timestamp": true, "audit": "deletedAt"}
    ],
    "statements": {
      "columns": "\"id\", \"title\", \"deleted_at\"",
      "qualifiedColumns": "doc.id, doc.title, doc.deleted_at",
      "getOne": "SELECT \"id\", \"title\", \"deleted_at\" FROM doc WHERE id = ?1",
      "live": " AND deleted_at IS NULL",
      "liveWhere": " WHERE deleted_at IS NULL",
      "liveCondition": "doc.deleted_at IS NULL",
      "findOne": "SELECT %s FROM doc%s%s LIMIT 1",
      "findMany": "SELECT %s FROM doc%s%s%s",
      "count": "SELECT COUNT(*) FROM doc%s",
      "insert": "INSERT INTO doc (%s) VALUES (%s) RETURNING %s",
      "returning": " RETURNING \"id\", \"title\", \"deleted_at\"",
      "softDelete": "UPDATE doc SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL"
    }
  }, {
    "name": "Folder",
    "table": "folder",
    "key": "id",
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "folder.id", "key": true, "required": true, "filter": ["eq"]}
    ],
    "statements": {
      "columns": "\"id\"",
      "qualifiedColumns": "folder.id",
      "getOne": "SELECT \"id\" FROM folder WHERE id = ?1",
      "findOne": "SELECT %s FROM folder%s%s LIMIT 1"
    }
  }, {
    "name": "Item",
    "table": "item",
    "key": "id",
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "item.id", "key": true, "required": true, "filter": ["eq"]},
      {"name": "docId", "column": "doc_id", "field": "doc", "qualified": "item.doc_id", "relation": "Doc", "filter": ["eq"]},
      {"name": "folderId", "column": "folder_id", "field": "folder", "qualified": "item.folder_id", "relation": "Folder", "filter": ["eq"]},
      {"name": "title", "column": "title", "field": "title", "qualified": "item.title", "required": true}
    ],
    "statements": {
      "columns": "\"id\", \"doc_id\", \"folder_id\", \"title\"",
      "qualifiedColumns": "item.id, item.doc_id, item.folder_id, item.title",
      "getOne": "SELECT \"id\", \"doc_id\", \"folder_id\", \"title\" FROM item WHERE id = ?1",
      "findOne": "SELECT %s FROM item%s%s LIMIT 1",
      "insert": "INSERT INTO item (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE item SET %s WHERE id = ?%d",
      "returning": " RETURNING \"id\", \"doc_id\", \"folder_id\", \"title\"",
      "delete": "DELETE FROM item WHERE id = ?1"
    }
  }]
}"#;

fn values(v: Value) -> Values {
    v.as_object().expect("json object").clone()
}

fn operation(kind: &str, parent: &str) -> TableOperation {
    let key = if kind == "create" {
        ""
    } else {
        r#""key":"id","#
    };
    let body = match kind {
        "create" => r#","body":["id","title"]"#,
        "update" => r#","body":["title"]"#,
        _ => "",
    };
    TableOperation::parse(&format!(
        r#"{{"kind":"{kind}","type":"Item",{key}"parents":["{parent}"],"view":["id","title"]{body}}}"#
    ))
    .expect("operation")
}

fn request(path: Value, input: Option<Value>) -> TableRequest {
    TableRequest {
        path: values(path),
        input,
        ..TableRequest::default()
    }
}

#[test]
fn an_operation_under_a_soft_deleted_parent_is_the_parents_not_found() {
    let definition = Definition::parse(DOCS_SQLITE).expect("definition");
    let conn = rusqlite::Connection::open_in_memory().expect("open");
    conn.execute_batch(
        "CREATE TABLE doc (id TEXT PRIMARY KEY, title TEXT NOT NULL, deleted_at TEXT);
         CREATE TABLE folder (id TEXT PRIMARY KEY);
         CREATE TABLE item (id TEXT PRIMARY KEY, doc_id TEXT REFERENCES doc (id), folder_id TEXT REFERENCES folder (id), title TEXT NOT NULL);
         INSERT INTO folder VALUES ('f1');",
    )
    .expect("ddl");
    let orm = Repositories::new(&conn, &definition)
        .expect("repos")
        .acting(Some("00000000-0000-4000-8000-000000000001".to_owned()));
    let docs = orm.table("Doc").expect("doc repo");
    docs.create_one(&values(json!({"id": "d1", "title": "Plan"})))
        .expect("create the doc");

    let serve = |kind: &str, parent: &str, path: Value, input: Option<Value>| {
        orm.table_operation(&operation(kind, parent), None, &request(path, input))
    };
    let count = |sql: &str| -> i64 { conn.query_row(sql, [], |row| row.get(0)).expect("count") };

    // Under a live doc each kind is served.
    let created = serve(
        "create",
        "docId",
        json!({"docId": "d1"}),
        Some(json!({"id": "i1", "title": "First"})),
    )
    .expect("create under a live doc")
    .row()
    .expect("a row");
    assert_eq!(created["title"], json!("First"));
    let read = serve("read", "docId", json!({"docId": "d1", "id": "i1"}), None)
        .expect("read under a live doc")
        .row()
        .expect("a row");
    assert_eq!(read["title"], json!("First"));

    // The doc is soft-deleted: every kind is its 404, and writes nothing.
    docs.delete_one(&json!("d1"), &Default::default())
        .expect("soft delete the doc");
    assert_eq!(
        count("SELECT count(*) FROM doc WHERE deleted_at IS NOT NULL"),
        1
    );
    for (kind, path, input) in [
        ("read", json!({"docId": "d1", "id": "i1"}), None),
        (
            "create",
            json!({"docId": "d1"}),
            Some(json!({"id": "i2", "title": "Second"})),
        ),
        (
            "update",
            json!({"docId": "d1", "id": "i1"}),
            Some(json!({"title": "Renamed"})),
        ),
        ("delete", json!({"docId": "d1", "id": "i1"}), None),
    ] {
        let err = serve(kind, "docId", path, input).expect_err(kind);
        assert_eq!(err.status, StatusCode::NOT_FOUND, "{kind}");
        assert_eq!(err.code, "not_found", "{kind}");
        assert_eq!(err.message, "Doc not found", "{kind}");
    }
    assert_eq!(
        count("SELECT count(*) FROM item WHERE id = 'i1' AND title = 'First'"),
        1
    );
    assert_eq!(count("SELECT count(*) FROM item"), 1);

    // A parent whose table keeps no deleted rows is not read: an item
    // under a folder that does not exist is the item's own 404.
    let err = serve(
        "read",
        "folderId",
        json!({"folderId": "f9", "id": "i1"}),
        None,
    )
    .expect_err("an item under another folder");
    assert_eq!(err.message, "Item not found");
}
