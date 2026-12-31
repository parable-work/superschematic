//! A row a `@check` of its table does not allow, refused by SQLite and by
//! Postgres, as a table operation's route answers it: the check's sentence
//! at the members the body's own validator puts it at.

#![cfg(feature = "sqlite")]

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::routes::{refusal_of, TableOperation};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Repositories};
use superschematic_http_runtime::orm::{
    Constraint, ConstraintKind, Definition, Error, Values, WriteOptions,
};
use superschematic_http_runtime::ApiError;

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
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "delivery.id", "key": true, "required": true, "filter": ["eq"]},
      {"name": "packedOn", "column": "packed_on", "field": "packedOn", "qualified": "delivery.packed_on"},
      {"name": "shippedOn", "column": "shipped_on", "field": "shippedOn", "qualified": "delivery.shipped_on"},
      {"name": "carrier", "column": "carrier", "field": "carrier", "qualified": "delivery.carrier"}
    ],
    "statements": {
      "columns": "\"id\", \"packed_on\", \"shipped_on\", \"carrier\"",
      "qualifiedColumns": "delivery.id, delivery.packed_on, delivery.shipped_on, delivery.carrier",
      "getOne": "SELECT \"id\", \"packed_on\", \"shipped_on\", \"carrier\" FROM delivery WHERE id = ?1",
      "insert": "INSERT INTO delivery (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE delivery SET %s WHERE id = ?%d",
      "returning": " RETURNING \"id\", \"packed_on\", \"shipped_on\", \"carrier\""
    },
    "checks": [{
      "constraint": "ck_delivery_shipped_after_packed",
      "name": "shippedAfterPacked",
      "message": "A delivery ships after it is packed",
      "under": ["shippedOn"]
    }, {
      "constraint": "ck_delivery_shipped_by",
      "name": "shippedBy",
      "message": "A shipped delivery names its carrier",
      "under": ["carrier", "shippedOn"]
    }]
  }]
}"#;

fn values(v: Value) -> Values {
    v.as_object().expect("json object").clone()
}

fn operation(kind: &str, body: &str) -> TableOperation {
    TableOperation::parse(&format!(r#"{{"kind":"{kind}","type":"Delivery"{body}}}"#))
        .expect("operation")
}

#[test]
fn a_refused_check_answers_its_sentence_at_its_members() {
    let definition = Definition::parse(DELIVERY_SQLITE).expect("definition");
    let table = definition.table("Delivery").expect("table");
    let update = operation(
        "update",
        r#","view":["id"],"body":["packedOn","shippedOn","carrier"]"#,
    );

    let conn = rusqlite::Connection::open_in_memory().expect("open");
    conn.execute_batch(
        "CREATE TABLE delivery (
            id TEXT PRIMARY KEY,
            packed_on TEXT,
            shipped_on TEXT,
            carrier TEXT,
            CONSTRAINT ck_delivery_shipped_after_packed
              CHECK (shipped_on IS NULL OR (shipped_on >= packed_on) IS TRUE),
            CONSTRAINT ck_delivery_shipped_by
              CHECK (shipped_on IS NULL OR carrier IS NOT NULL)
        );",
    )
    .expect("ddl");
    let orm = Repositories::new(&conn, &definition).expect("repos");
    let deliveries = orm.table("Delivery").expect("delivery repo");
    deliveries
        .create_one(&values(json!({"id": "d1", "packedOn": "2026-12-26"})))
        .expect("create");

    let refused = |set: Value| {
        deliveries
            .update_one(&json!("d1"), &values(set), &WriteOptions::default())
            .expect_err("the check must refuse the row")
    };
    let early = || refused(json!({"shippedOn": "2026-12-25", "carrier": "post"}));
    // One error under the one member the check requires something of.
    let shipped_early = json!({"shippedOn": [{
        "validator": "shippedAfterPacked",
        "message": "A delivery ships after it is packed"
    }]});
    let problem = refusal_of(&update, table, early());
    assert_eq!(problem.status, StatusCode::BAD_REQUEST);
    assert_eq!(problem.errors.as_deref(), Some(&shipped_early));
    // One under each when it asks for several.
    let failure = json!([{
        "validator": "shippedBy",
        "message": "A shipped delivery names its carrier"
    }]);
    let nobody = refused(json!({"shippedOn": "2026-12-27"}));
    assert_eq!(
        refusal_of(&update, table, nobody).errors.as_deref(),
        Some(&json!({"carrier": failure.clone(), "shippedOn": failure}))
    );

    // Postgres names the constraint beside its message.
    let named = Error::Constraint(Constraint {
        kind: ConstraintKind::Check,
        columns: Vec::new(),
        constraint: Some("ck_delivery_shipped_after_packed".to_owned()),
        message: "new row for relation \"delivery\" violates check constraint".to_owned(),
    });
    assert_eq!(
        refusal_of(&update, table, named.on(table))
            .errors
            .as_deref(),
        Some(&shipped_early)
    );

    // An operation the implementation writes passes the repository's error
    // on, and answers the same.
    let by_hand = ApiError::from(early());
    assert_eq!(by_hand.status, StatusCode::BAD_REQUEST);
    assert_eq!(by_hand.errors.as_deref(), Some(&shipped_early));

    // An operation without a body has no member to put the error at.
    let delete = refusal_of(&operation("delete", r#","view":["id"]"#), table, early());
    assert_eq!(delete.status, StatusCode::CONFLICT);
    assert_eq!(delete.message, "A delivery ships after it is packed");

    // Any other constraint stays the 422 it was.
    let other = Error::Constraint(Constraint {
        kind: ConstraintKind::Check,
        columns: Vec::new(),
        constraint: Some("ck_delivery_weight".to_owned()),
        message: "CHECK constraint failed: ck_delivery_weight".to_owned(),
    });
    assert_eq!(
        refusal_of(&update, table, other).status,
        StatusCode::UNPROCESSABLE_ENTITY
    );
}
