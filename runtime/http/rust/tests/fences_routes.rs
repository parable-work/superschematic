//! Integration tests for `@fenced` compare-and-set (`WriteOptions::with_fence`)
//! and HTTP 409 mapping of fence trigger refusals on Postgres and SQLite (D119).

#![cfg(feature = "sqlite")]

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::routes::{refusal_of, TableOperation};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Repositories};
use superschematic_http_runtime::orm::{
    Constraint, ConstraintKind, Definition, Error, Values, WriteOptions,
};

const DELIVERY_SQLITE: &str = r#"{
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
    "name": "Delivery",
    "table": "delivery",
    "key": "id",
    "softDelete": true,
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "delivery.id", "key": true, "required": true, "filter": ["eq"]},
      {"name": "address", "column": "address", "field": "address", "qualified": "delivery.address", "required": true},
      {"name": "note", "column": "note", "field": "note", "qualified": "delivery.note"},
      {"name": "planVersion", "column": "plan_version", "field": "planVersion", "qualified": "delivery.plan_version", "required": true, "default": 0},
      {"name": "deletedAt", "column": "deleted_at", "field": "deletedAt", "qualified": "delivery.deleted_at", "timestamp": true, "audit": "deletedAt"}
    ],
    "statements": {
      "columns": "\"id\", \"address\", \"note\", \"plan_version\", \"deleted_at\"",
      "qualifiedColumns": "delivery.id, delivery.address, delivery.note, delivery.plan_version, delivery.deleted_at",
      "getOne": "SELECT \"id\", \"address\", \"note\", \"plan_version\", \"deleted_at\" FROM delivery WHERE id = ?1",
      "live": " AND deleted_at IS NULL",
      "liveWhere": " WHERE deleted_at IS NULL",
      "liveCondition": "delivery.deleted_at IS NULL",
      "insert": "INSERT INTO delivery (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE delivery SET %s WHERE id = ?%d",
      "returning": " RETURNING \"id\", \"address\", \"note\", \"plan_version\", \"deleted_at\"",
      "softDelete": "UPDATE delivery SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL"
    },
    "fences": [{
      "field": "planVersion",
      "column": "plan_version",
      "covers": ["address"],
      "bump": "plan_version = delivery.plan_version + 1",
      "constraint": "delivery_plan_version_fence"
    }]
  }]
}"#;

fn values(v: Value) -> Values {
    v.as_object().expect("json object").clone()
}

#[test]
fn fence_cas_and_trigger_refusal_on_sqlite_and_routes() {
    let definition = Definition::parse(DELIVERY_SQLITE).expect("definition");
    let table = definition.table("Delivery").expect("table");
    let operation = TableOperation::parse(
        r#"{"kind":"update","type":"Delivery","view":["id","address","planVersion"],"body":["address","planVersion"]}"#,
    )
    .expect("operation");

    let conn = rusqlite::Connection::open_in_memory().expect("open");
    conn.execute_batch(
        "CREATE TABLE delivery (
            id TEXT PRIMARY KEY,
            address TEXT NOT NULL,
            note TEXT,
            plan_version INTEGER NOT NULL DEFAULT 0,
            deleted_at TEXT
        );
        CREATE TRIGGER trg_delivery_plan_version_fence AFTER UPDATE ON delivery
        WHEN ((NEW.address IS NOT OLD.address) AND (NEW.plan_version IS NULL OR NEW.plan_version != OLD.plan_version + 1))
          OR (NEW.plan_version IS NULL OR (NEW.plan_version != OLD.plan_version AND NEW.plan_version != OLD.plan_version + 1))
        BEGIN
            SELECT RAISE(ABORT, 'delivery.plan_version is fenced: expected stored value + 1');
        END;",
    )
    .expect("ddl");

    let orm = Repositories::new(&conn, &definition)
        .expect("repos")
        .acting(Some("00000000-0000-4000-8000-000000000001".to_owned()));
    let deliveries = orm.table("Delivery").expect("delivery repo");

    let created = deliveries
        .create_one(&values(json!({"id": "d1", "address": "1 Main St"})))
        .expect("create");
    assert_eq!(created["planVersion"], json!(0));

    // Matching CAS succeeds and bumps once.
    let updated = deliveries
        .update_one(
            &json!("d1"),
            &values(json!({"address": "2 Main St"})),
            &WriteOptions::default().with_fence("planVersion", 0),
        )
        .expect("cas ok");
    assert_eq!(updated["address"], json!("2 Main St"));
    assert_eq!(updated["planVersion"], json!(1));

    // Stale CAS returns VersionConflict without changing the row.
    let conflict = deliveries.update_one(
        &json!("d1"),
        &values(json!({"address": "3 Main St"})),
        &WriteOptions::default().with_fence("planVersion", 0),
    );
    assert!(
        matches!(conflict, Err(Error::VersionConflict(_))),
        "{conflict:?}"
    );
    assert_eq!(
        deliveries.get_one(&json!("d1")).unwrap()["address"],
        json!("2 Main St")
    );

    // Uncovered field with CAS still bumps planVersion once.
    let noted = deliveries
        .update_one(
            &json!("d1"),
            &values(json!({"note": "front porch"})),
            &WriteOptions::default().with_fence("planVersion", 1),
        )
        .expect("uncovered cas ok");
    assert_eq!(noted["planVersion"], json!(2));

    // Setting the checked fence in update alongside with_fence is refused.
    let invalid = deliveries.update_one(
        &json!("d1"),
        &values(json!({"address": "4 Main St", "planVersion": 3})),
        &WriteOptions::default().with_fence("planVersion", 2),
    );
    assert!(matches!(invalid, Err(Error::Invalid(_))), "{invalid:?}");

    // Unknown fence name is refused.
    let unknown = deliveries.update_one(
        &json!("d1"),
        &values(json!({"address": "4 Main St"})),
        &WriteOptions::default().with_fence("noSuchFence", 0),
    );
    assert!(matches!(unknown, Err(Error::Invalid(_))), "{unknown:?}");

    // expected_fences on delete_one is refused.
    let del_fenced = deliveries.delete_one(
        &json!("d1"),
        &WriteOptions::default().with_fence("planVersion", 2),
    );
    assert!(
        matches!(del_fenced, Err(Error::Invalid(_))),
        "{del_fenced:?}"
    );

    // Direct write skipping fence value trips the SQLite trigger -> ConstraintKind::Check
    // with constraint = delivery_plan_version_fence -> HTTP 409 conflict in refusal_of.
    let trigger_err = deliveries
        .update_one(
            &json!("d1"),
            &values(json!({"address": "5 Main St", "planVersion": 9})),
            &WriteOptions::default(),
        )
        .expect_err("trigger must refuse skipped fence");
    assert!(
        matches!(
            &trigger_err,
            Error::Constraint(Constraint {
                kind: ConstraintKind::Check,
                constraint: Some(name),
                ..
            }) if name == "delivery_plan_version_fence"
        ),
        "trigger_err = {trigger_err:?}"
    );
    let problem = refusal_of(&operation, table, trigger_err);
    assert_eq!(problem.status, StatusCode::CONFLICT);
    assert_eq!(problem.code, "conflict");
    assert_eq!(
        problem.message,
        "Delivery planVersion conflicts with a concurrent write"
    );

    // Non-fence CHECK constraint stays HTTP 422 Unprocessable Entity.
    let non_fence = Error::Constraint(Constraint {
        kind: ConstraintKind::Check,
        columns: Vec::new(),
        constraint: Some("delivery_weight_positive".to_owned()),
        message: "CHECK constraint failed: weight > 0".to_owned(),
    });
    let non_fence_problem = refusal_of(&operation, table, non_fence);
    assert_eq!(non_fence_problem.status, StatusCode::UNPROCESSABLE_ENTITY);

    // Missing and soft-deleted keys return NotFound (not VersionConflict).
    let missing = deliveries.update_one(
        &json!("missing"),
        &values(json!({"address": "x"})),
        &WriteOptions::default().with_fence("planVersion", 0),
    );
    assert!(matches!(missing, Err(Error::NotFound(_))), "{missing:?}");

    deliveries
        .delete_one(&json!("d1"), &WriteOptions::default())
        .expect("soft delete");
    let deleted = deliveries.update_one(
        &json!("d1"),
        &values(json!({"address": "after delete"})),
        &WriteOptions::default().with_fence("planVersion", 2),
    );
    assert!(matches!(deleted, Err(Error::NotFound(_))), "{deleted:?}");
}
