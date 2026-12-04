//! Integration tests for concurrent-safe UUID-list deltas (`add`, `remove`,
//! `max`) and `add`/`remove` `@tableOperation` routes on SQLite (#814).

#![cfg(feature = "sqlite")]

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::routes::{TableOperation, TableRequest};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Repositories};
use superschematic_http_runtime::orm::{Definition, Error, Values, WriteOptions};
use superschematic_http_runtime::Principal;

const ISSUE_SQLITE: &str = r#"{
  "dialect": "sqlite",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS NOT ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT 1",
    "listContains": "EXISTS (SELECT 1 FROM json_tree(%s) AS _r WHERE CASE WHEN _r.parent IS NULL THEN NOT EXISTS (SELECT 1 FROM json_each(?%d) AS _w WHERE NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _c WHERE _c.value = _w.value)) ELSE 0 END)",
    "listOverlaps": "EXISTS (SELECT 1 FROM json_each(%s) AS _a JOIN json_each(?%d) AS _b ON _a.value = _b.value)",
    "listEq": "EXISTS (SELECT 1 FROM json_tree(%s) AS _r JOIN json_tree(?%d) AS _w ON _r.parent IS NULL AND _w.parent IS NULL WHERE CASE WHEN _r.parent IS NULL AND _w.parent IS NULL THEN json_array_length(_r.value) = json_array_length(_w.value) AND NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _a JOIN json_each(_w.value) AS _b ON _a.key = _b.key WHERE _a.value IS NOT _b.value) ELSE 0 END)",
    "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS NOT (%s)", "never": "FALSE", "null": "NULL",
    "listAddSet": "%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))",
    "listAddChanged": "EXISTS (SELECT 1 FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))",
    "listAddWithinMax": "(json_array_length(COALESCE(%s, '[]')) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d",
    "listRemoveSet": "%s = COALESCE((SELECT json_group_array(_t.value) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value NOT IN (SELECT value FROM json_each(?%d))), '[]')",
    "listRemoveChanged": "EXISTS (SELECT 1 FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d)))",
    "listPatchSet": "%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) WHERE value NOT IN (SELECT value FROM json_each(?%d)) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))",
    "listPatchWithinMax": "(json_array_length(COALESCE(%s, '[]')) - (SELECT count(*) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d))) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d"
  },
  "defaultLimit": 100,
  "tables": [{
    "name": "Issue",
    "table": "issue",
    "key": "id",
    "softDelete": true,
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "issue.id", "key": true, "required": true, "filter": ["eq"]},
      {"name": "title", "column": "title", "field": "title", "qualified": "issue.title", "required": true},
      {"name": "watchers", "column": "watchers", "field": "watchers", "qualified": "issue.watchers", "list": true, "uuid": true},
      {"name": "tags", "column": "tags", "field": "tags", "qualified": "issue.tags", "list": true},
      {"name": "updatedAt", "column": "updated_at", "field": "updatedAt", "qualified": "issue.updated_at", "timestamp": true, "audit": "updatedAt"},
      {"name": "deletedAt", "column": "deleted_at", "field": "deletedAt", "qualified": "issue.deleted_at", "timestamp": true, "audit": "deletedAt"},
      {"name": "_version", "column": "_version", "field": "_version", "qualified": "issue._version", "internal": true, "required": true}
    ],
    "statements": {
      "columns": "\"id\", \"title\", \"watchers\", \"tags\", \"updated_at\", \"deleted_at\", \"_version\"",
      "qualifiedColumns": "issue.id, issue.title, issue.watchers, issue.tags, issue.updated_at, issue.deleted_at, issue._version",
      "getOne": "SELECT \"id\", \"title\", \"watchers\", \"tags\", \"updated_at\", \"deleted_at\", \"_version\" FROM issue WHERE id = ?1",
      "live": " AND deleted_at IS NULL",
      "liveWhere": " WHERE deleted_at IS NULL",
      "liveCondition": "deleted_at IS NULL",
      "findOne": "SELECT %s FROM issue%s LIMIT 1",
      "findMany": "SELECT %s FROM issue%s%s%s",
      "insert": "INSERT INTO issue (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE issue SET %s, _version = _version + 1 WHERE id = ?%d",
      "versionFence": " AND _version = ?%d",
      "version": "SELECT _version FROM issue WHERE id = ?1 AND deleted_at IS NULL",
      "updatedAt": "updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')",
      "returning": " RETURNING \"id\", \"title\", \"watchers\", \"tags\", \"updated_at\", \"deleted_at\", \"_version\""
    }
  }]
}"#;

const U1: &str = "11111111-1111-4111-8111-111111111111";
const U2: &str = "22222222-2222-4222-8222-222222222222";
const U3: &str = "33333333-3333-4333-8333-333333333333";
const U4: &str = "44444444-4444-4444-8444-444444444444";

fn b62(uuid: &str) -> String {
    const ALPHABET: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let hex: String = uuid.chars().filter(|&c| c != '-').collect();
    let mut n = u128::from_str_radix(&hex, 16).expect("valid uuid");
    if n == 0 {
        return "0".to_owned();
    }
    let mut chars = Vec::new();
    while n > 0 {
        chars.push(ALPHABET[(n % 62) as usize]);
        n /= 62;
    }
    chars.reverse();
    String::from_utf8(chars).expect("ascii")
}

fn obj(value: Value) -> Values {
    value.as_object().expect("json object").clone()
}

fn setup() -> (Definition, rusqlite::Connection) {
    let definition = Definition::parse(ISSUE_SQLITE).expect("definition");
    let conn = rusqlite::Connection::open_in_memory().expect("open sqlite");
    conn.execute_batch(
        "CREATE TABLE issue (
            id TEXT PRIMARY KEY,
            title TEXT NOT NULL,
            watchers TEXT,
            tags TEXT,
            updated_at TEXT,
            deleted_at TEXT,
            _version INTEGER NOT NULL DEFAULT 1
        );",
    )
    .expect("ddl");
    (definition, conn)
}

#[test]
fn plain_table_list_ops_preserve_order_and_version() {
    let (definition, conn) = setup();
    let repos = Repositories::new(&conn, &definition).expect("repos");
    let issues = repos.table("Issue").expect("issue repo");

    let created = issues
        .create_one(&obj(json!({"id": "i1", "title": "Bug"})))
        .expect("create");
    assert_eq!(created["_version"], 1);
    assert_eq!(created["watchers"], Value::Null);
    assert_eq!(created["updatedAt"], Value::Null);

    // Add U1 and U2 (with duplicate U1) -> deduplicated preserving order, version 1 -> 2.
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [U1, U2, b62(U1)], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect("add u1, u2");
    assert_eq!(r["watchers"], json!([b62(U1), b62(U2)]));
    assert_eq!(r["_version"], 2);
    let updated_at_v2 = r["updatedAt"].clone();
    assert!(updated_at_v2.is_string());

    // Idempotent add of already-present U1 leaves _version and updatedAt untouched!
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [U1], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect("idempotent add");
    assert_eq!(r["watchers"], json!([b62(U1), b62(U2)]));
    assert_eq!(r["_version"], 2);
    assert_eq!(r["updatedAt"], updated_at_v2);

    // Empty add/remove read-only path returns live row without bumping _version.
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [], "remove": []}})),
            &WriteOptions::default(),
        )
        .expect("empty delta");
    assert_eq!(r["_version"], 2);
    assert_eq!(r["updatedAt"], updated_at_v2);

    // Empty delta still enforces expected_version conflict and NotFound.
    let conflict = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": []}})),
            &WriteOptions {
                expected_version: Some(1),
                ..WriteOptions::default()
            },
        )
        .expect_err("stale version on empty delta");
    assert!(
        matches!(conflict, Error::VersionConflict(_)),
        "{conflict:?}"
    );

    let missing = issues
        .update_one(
            &json!("missing"),
            &obj(json!({"watchers": {"add": []}})),
            &WriteOptions::default(),
        )
        .expect_err("missing row on empty delta");
    assert!(matches!(missing, Error::NotFound(_)), "{missing:?}");
}

#[test]
fn plain_table_list_ops_enforce_max_patch_and_validation() {
    let (definition, conn) = setup();
    let repos = Repositories::new(&conn, &definition).expect("repos");
    let issues = repos.table("Issue").expect("issue repo");

    issues
        .create_one(&obj(json!({"id": "i1", "title": "Bug"})))
        .expect("create");
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [U1, U2, U3], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect("add u1..u3");
    assert_eq!(r["watchers"], json!([b62(U1), b62(U2), b62(U3)]));
    assert_eq!(r["_version"], 2);

    // Adding U4 exceeds max=3 -> Error::ListLimit, _version stays 2.
    let err = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [U4], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect_err("over max");
    assert!(
        matches!(&err, Error::ListLimit(msg) if msg == "watchers holds at most 3 entries"),
        "got {err:?}"
    );
    assert_eq!(issues.get_one(&json!("i1")).unwrap()["_version"], 2);

    // Adding already-present U2 when at max=3 is an idempotent no-op, NOT an error.
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [U2], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect("idempotent add at max");
    assert_eq!(r["_version"], 2);

    // Simultaneous remove U1 + add U4 keeps len=3 <= max=3 -> succeeds, version 2 -> 3.
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"remove": [U1], "add": [U4], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect("patch remove+add at max");
    assert_eq!(r["watchers"], json!([b62(U2), b62(U3), b62(U4)]));
    assert_eq!(r["_version"], 3);

    // Overlapping add & remove (U2 in both): add wins, remove of U2 is subtracted -> no-op!
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"add": [U2], "remove": [U2]}})),
            &WriteOptions::default(),
        )
        .expect("add wins over remove");
    assert_eq!(r["watchers"], json!([b62(U2), b62(U3), b62(U4)]));
    assert_eq!(r["_version"], 3);

    // Idempotent remove of absent U1 leaves _version untouched.
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"watchers": {"remove": [U1]}})),
            &WriteOptions::default(),
        )
        .expect("idempotent remove");
    assert_eq!(r["_version"], 3);

    // Mixed ordinary column + idempotent list op updates the ordinary column.
    let r = issues
        .update_one(
            &json!("i1"),
            &obj(json!({"title": "Fixed", "watchers": {"add": [U2], "max": 3}})),
            &WriteOptions::default(),
        )
        .expect("mixed update");
    assert_eq!(r["title"], "Fixed");
    assert_eq!(r["watchers"], json!([b62(U2), b62(U3), b62(U4)]));
    assert_eq!(r["_version"], 4);

    // Validation refusals: non-ID-list column, unknown key, neither add nor remove, bad UUID.
    for bad in [
        json!({"tags": {"add": [U1]}}),
        json!({"title": {"add": [U1]}}),
        json!({"watchers": {"unknown": [U1]}}),
        json!({"watchers": {"max": 5}}),
        json!({"watchers": {"add": ["not-a-uuid"]}}),
        json!({"watchers": {"add": [U1], "max": -1}}),
    ] {
        let err = issues
            .update_one(&json!("i1"), &obj(bad.clone()), &WriteOptions::default())
            .expect_err(&format!("must refuse {bad}"));
        assert!(matches!(err, Error::Invalid(_)), "bad={bad} err={err:?}");
    }
}

#[test]
fn table_operation_add_and_remove_routes_enforce_auth_row_rules_and_max() {
    let (definition, conn) = setup();
    let repos = Repositories::new(&conn, &definition).expect("repos");
    repos
        .table("Issue")
        .unwrap()
        .create_one(&obj(json!({"id": "i1", "title": "Route test"})))
        .unwrap();

    let watch_op = TableOperation::parse(
        r#"{"kind":"add","type":"Issue","key":"id","view":["id","watchers","_version"],"member":"watchers","of":"caller","max":2}"#,
    )
    .unwrap();
    let unwatch_op = TableOperation::parse(
        r#"{"kind":"remove","type":"Issue","key":"id","view":["id","watchers","_version"],"member":"watchers","of":"caller"}"#,
    )
    .unwrap();
    let add_watcher_op = TableOperation::parse(
        r#"{"kind":"add","type":"Issue","key":"id","view":["id","watchers","_version"],"member":"watchers","max":2,"by":["watchers"],"overridePermission":"issues.write"}"#,
    )
    .unwrap();
    let remove_watcher_op = TableOperation::parse(
        r#"{"kind":"remove","type":"Issue","key":"id","view":["id","watchers","_version"],"member":"watchers","by":["watchers"],"overridePermission":"issues.write"}"#,
    )
    .unwrap();

    let u1 = Principal::new(U1, Vec::<String>::new());
    let u2 = Principal::new(U2, Vec::<String>::new());
    let u3 = Principal::new(U3, Vec::<String>::new());
    let admin = Principal::new(U4, ["issues.write"]);
    let service = Principal::new("service:bot", Vec::<String>::new());

    let mut req = TableRequest::default();
    req.path_arg("id", "i1").unwrap();

    // Unauthenticated watch -> 401; non-UUID subject -> 403.
    let err = repos.table_operation(&watch_op, None, &req).unwrap_err();
    assert_eq!(err.status, StatusCode::UNAUTHORIZED);
    let err = repos
        .table_operation(&watch_op, Some(&service), &req)
        .unwrap_err();
    assert_eq!(err.status, StatusCode::FORBIDDEN);

    // U1 watches -> added, version 1 -> 2.
    let row = repos
        .table_operation(&watch_op, Some(&u1), &req)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(row["watchers"], json!([b62(U1)]));
    assert_eq!(row["_version"], 2);

    // U1 watches again -> idempotent no-op, version stays 2.
    let row = repos
        .table_operation(&watch_op, Some(&u1), &req)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(row["_version"], 2);

    // U2 (not a watcher, no overridePermission) cannot call addIssueWatcher -> 404.
    let mut add_u2 = TableRequest::default();
    add_u2.path_arg("id", "i1").unwrap();
    add_u2.path_arg("member", U2).unwrap();
    let err = repos
        .table_operation(&add_watcher_op, Some(&u2), &add_u2)
        .unwrap_err();
    assert_eq!(err.status, StatusCode::NOT_FOUND);

    // U1 (is a watcher) can add U2 -> succeeds, reaches max=2, version 2 -> 3.
    let row = repos
        .table_operation(&add_watcher_op, Some(&u1), &add_u2)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(row["watchers"], json!([b62(U1), b62(U2)]));
    assert_eq!(row["_version"], 3);

    // Admin (via overridePermission) tries to add U3 -> 422 Unprocessable Entity (max=2).
    let mut add_u3 = TableRequest::default();
    add_u3.path_arg("id", "i1").unwrap();
    add_u3.path_arg("member", U3).unwrap();
    let err = repos
        .table_operation(&add_watcher_op, Some(&admin), &add_u3)
        .unwrap_err();
    assert_eq!(err.status, StatusCode::UNPROCESSABLE_ENTITY);
    assert_eq!(err.message, "watchers holds at most 2 entries");

    // U3 tries to watch -> 422.
    let err = repos
        .table_operation(&watch_op, Some(&u3), &req)
        .unwrap_err();
    assert_eq!(err.status, StatusCode::UNPROCESSABLE_ENTITY);

    // Admin removes U2 -> version 3 -> 4.
    let row = repos
        .table_operation(&remove_watcher_op, Some(&admin), &add_u2)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(row["watchers"], json!([b62(U1)]));
    assert_eq!(row["_version"], 4);

    // U1 unwatches -> empty list, version 4 -> 5.
    let row = repos
        .table_operation(&unwatch_op, Some(&u1), &req)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(row["watchers"], json!([]));
    assert_eq!(row["_version"], 5);

    // U1 unwatches again -> idempotent no-op, version stays 5.
    let row = repos
        .table_operation(&unwatch_op, Some(&u1), &req)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(row["_version"], 5);
}
