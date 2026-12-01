//! ORM post-write wakes for `@searchable` tables and `@accessGrants`
//! environment-search tables (#604, #596). Runs in its own test binary because
//! the process-wide `QUEUE_WAKES` waker is initialized once per process.

#![cfg(all(feature = "postgres", feature = "sqlite"))]

use std::sync::{Arc, Mutex};

use axum::routing::post;
use axum::Router;
use rusqlite::Connection;
use serde_json::{json, Map};
use superschematic_http_runtime::orm::sqlite::Repositories;
use superschematic_http_runtime::orm::{Definition, UpsertOptions, WriteOptions};
use superschematic_http_runtime::wake;

const DEF: &str = r#"{
  "dialect": "sqlite",
  "database": "notes-db",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
  },
  "defaultLimit": 100,
  "tables": [
    {
      "name": "Note",
      "table": "note",
      "key": "id",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "note.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "note.title", "required": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\", \"title\"",
        "getOne": "SELECT \"id\", \"title\" FROM note WHERE id = ?1",
        "findMany": "SELECT %s FROM note%s%s%s",
        "count": "SELECT COUNT(*) FROM note%s",
        "insert": "INSERT INTO note (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE note SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"title\"",
        "updateMany": "UPDATE note SET %s%s",
        "delete": "DELETE FROM note WHERE id = ?1",
        "upsert": "INSERT INTO note (%s) VALUES %s ON CONFLICT (%s) DO UPDATE SET %s%s RETURNING \"id\", \"title\""
      },
      "uniqueKeys": {
        "id": {"conflict": "id", "keep": "title = EXCLUDED.title", "rows": "SELECT \"id\", \"title\" FROM note WHERE (id) IN (%s)", "held": "SELECT \"id\", \"title\" FROM note WHERE id = ?1"}
      },
      "searchable": {
        "index": "search_index",
        "document": "",
        "queue": "NoteSearch",
        "table": "note",
        "key": "id",
        "keyType": "text",
        "title": "title"
      }
    },
    {
      "name": "AccessGrant",
      "table": "access_grant",
      "key": "id",
      "access": "grants",
      "searchQueue": "GrantSearch",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "access_grant.id", "key": true, "required": true},
        {"name": "role", "column": "role", "field": "role", "qualified": "access_grant.role", "required": true}
      ],
      "statements": {
        "columns": "\"id\", \"role\"",
        "getOne": "SELECT \"id\", \"role\" FROM access_grant WHERE id = ?1",
        "findMany": "SELECT %s FROM access_grant%s%s%s",
        "count": "SELECT COUNT(*) FROM access_grant%s",
        "insert": "INSERT INTO access_grant (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE access_grant SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"role\"",
        "updateMany": "UPDATE access_grant SET %s%s",
        "delete": "DELETE FROM access_grant WHERE id = ?1"
      }
    }
  ]
}"#;

#[tokio::test]
async fn orm_writes_wake_searchable_and_grant_queues_when_rows_change() {
    let woken = Arc::new(Mutex::new(Vec::<String>::new()));
    let seen = Arc::clone(&woken);
    let app = Router::new().route(
        "/jobs/{job}",
        post(
            move |axum::extract::Path(job): axum::extract::Path<String>| {
                let seen = Arc::clone(&seen);
                async move {
                    seen.lock().unwrap().push(job);
                    "{}"
                }
            },
        ),
    );
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
    std::env::set_var(
        wake::VARIABLE,
        json!({
            "notes-db/NoteSearch": [{ "url": format!("http://{address}/jobs/note-search:run") }],
            "notes-db/GrantSearch": [{ "url": format!("http://{address}/jobs/grant-search:run") }],
        })
        .to_string(),
    );

    let definition = Definition::parse(DEF).expect("parse definition");
    let connection = Connection::open_in_memory().expect("open sqlite");
    connection
        .execute_batch(
            "CREATE TABLE note (id TEXT PRIMARY KEY, title TEXT NOT NULL);
             CREATE TABLE access_grant (id TEXT PRIMARY KEY, role TEXT NOT NULL);",
        )
        .expect("create tables");
    let repos = Repositories::new(&connection, &definition).expect("repos");
    let notes = repos.table("Note").expect("Note repo");
    let grants = repos.table("AccessGrant").expect("AccessGrant repo");

    // A 0-row update_many wakes nothing.
    let filter_missing: Map<String, serde_json::Value> =
        serde_json::from_value(json!({"title": {"eq": "missing"}})).unwrap();
    let patch: Map<String, serde_json::Value> =
        serde_json::from_value(json!({"title": "updated"})).unwrap();
    assert_eq!(notes.update_many(Some(&filter_missing), &patch).unwrap(), 0);
    wake::settled().await;
    assert!(
        woken.lock().unwrap().is_empty(),
        "0-row update_many must not wake"
    );

    // An unchanged upsert wakes nothing when no row changes; create_one wakes NoteSearch.
    let row: Map<String, serde_json::Value> =
        serde_json::from_value(json!({"id": "n1", "title": "hello"})).unwrap();
    notes.create_one(&row).unwrap();
    wake::settled().await;
    assert_eq!(*woken.lock().unwrap(), ["note-search:run"]);

    // Upsert with only_if_changed and identical values leaves row unchanged (does not wake).
    let up = notes
        .upsert_one(
            &row,
            &["id"],
            &Map::new(),
            UpsertOptions {
                only_if_changed: true,
            },
        )
        .unwrap();
    assert_eq!(
        up.status,
        superschematic_http_runtime::orm::UpsertStatus::Unchanged
    );

    // Writing to @accessGrants with searchQueue wakes GrantSearch.
    let grant: Map<String, serde_json::Value> =
        serde_json::from_value(json!({"id": "g1", "role": "reader"})).unwrap();
    grants.create_one(&grant).unwrap();
    wake::settled().await;
    assert_eq!(
        *woken.lock().unwrap(),
        ["note-search:run", "grant-search:run"]
    );

    // Delete works and does not error even when wake is throttled.
    notes
        .delete_one(&json!("n1"), &WriteOptions::default())
        .unwrap();
    wake::settled().await;
}
