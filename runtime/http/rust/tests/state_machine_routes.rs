//! Integration tests for `@stateMachine` guard 409 mapping and pre-write
//! transition checks on SQLite and table routes (D118).

#![cfg(feature = "sqlite")]

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::routes::{refusal_of, TableOperation, TableRequest};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Repositories};
use superschematic_http_runtime::orm::{
    Constraint, ConstraintKind, Definition, Error, Values, WriteOptions,
};

const TICKET_SQLITE: &str = r#"{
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
    "name": "Ticket",
    "table": "ticket",
    "key": "id",
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "ticket.id", "key": true, "required": true, "filter": ["eq"]},
      {"name": "state", "column": "state", "field": "state", "qualified": "ticket.state", "required": true, "default": "open"},
      {"name": "review", "column": "review", "field": "review", "qualified": "ticket.review"}
    ],
    "statements": {
      "columns": "\"id\", \"state\", \"review\"",
      "qualifiedColumns": "ticket.id, ticket.state, ticket.review",
      "getOne": "SELECT \"id\", \"state\", \"review\" FROM ticket WHERE id = ?1",
      "findOne": "SELECT %s FROM ticket%s LIMIT 1",
      "findMany": "SELECT %s FROM ticket%s%s%s",
      "insert": "INSERT INTO ticket (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE ticket SET %s WHERE id = ?%d",
      "returning": " RETURNING \"id\", \"state\", \"review\""
    }
  }]
}"#;

fn values(v: Value) -> Values {
    v.as_object().expect("json object").clone()
}

#[test]
fn state_guard_trigger_refusal_and_pre_write_check_on_sqlite() {
    let definition = Definition::parse(TICKET_SQLITE).expect("definition");
    let table = definition.table("Ticket").expect("table");
    let operation = TableOperation::parse(
        r#"{
            "kind": "update",
            "type": "Ticket",
            "key": "id",
            "view": ["id", "state", "review"],
            "body": ["state", "review"],
            "transitions": {
                "state": {
                    "terminal": ["closed"],
                    "moves": {
                        "open": {"to": ["in_progress", "closed"]},
                        "in_progress": {"to": ["closed"]}
                    }
                },
                "review": {
                    "terminal": ["approved"],
                    "fromNull": ["retry"],
                    "moves": {
                        "retry": {"to": ["approved"], "toNull": true}
                    }
                }
            }
        }"#,
    )
    .expect("operation");

    let conn = rusqlite::Connection::open_in_memory().expect("open");
    conn.execute_batch(
        "CREATE TABLE ticket (
            id TEXT PRIMARY KEY,
            state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'in_progress', 'closed')),
            review TEXT
        );
        CREATE TRIGGER trg_ticket_state_transition_guard BEFORE UPDATE OF state ON ticket FOR EACH ROW
        WHEN NEW.state IS NOT OLD.state AND (
            OLD.state IN ('closed')
            OR NOT COALESCE(
                (OLD.state IS 'open' AND NEW.state IN ('in_progress', 'closed'))
                OR (OLD.state IS 'in_progress' AND NEW.state IN ('closed')), 0))
        BEGIN
            SELECT RAISE(ABORT, 'ticket.state cannot make this move: its state machine does not list it');
        END;",
    )
    .expect("ddl");

    let orm = Repositories::new(&conn, &definition).expect("repos");
    let tickets = orm.table("Ticket").expect("ticket repo");

    tickets
        .create_one(&values(json!({"id": "t1", "state": "open"})))
        .expect("create");

    // 1. Direct write bypassing table routes trips the SQLite trigger ->
    // ConstraintKind::Check with constraint = ticket_state_transition_guard -> HTTP 409.
    tickets
        .update_one(
            &json!("t1"),
            &values(json!({"state": "closed"})),
            &WriteOptions::default(),
        )
        .expect("move to closed");
    let trigger_err = tickets
        .update_one(
            &json!("t1"),
            &values(json!({"state": "open"})),
            &WriteOptions::default(),
        )
        .expect_err("trigger must refuse leaving terminal state");
    assert!(
        matches!(
            &trigger_err,
            Error::Constraint(Constraint {
                kind: ConstraintKind::Check,
                constraint: Some(name),
                message,
                ..
            }) if name == "ticket_state_transition_guard"
                && message == "ticket.state cannot make this move: its state machine does not list it"
        ),
        "trigger_err = {trigger_err:?}"
    );
    let problem = refusal_of(&operation, table, trigger_err);
    assert_eq!(problem.status, StatusCode::CONFLICT);
    assert_eq!(problem.code, "conflict");
    assert_eq!(
        problem.message,
        "ticket.state cannot make this move: its state machine does not list it"
    );

    // 2. Postgres-shaped 23514 state-guard error also maps to 409 preserving its message.
    let pg_problem = refusal_of(
        &operation,
        table,
        Error::Constraint(Constraint {
            kind: ConstraintKind::Check,
            columns: Vec::new(),
            constraint: Some("ticket_state_transition_guard".to_owned()),
            message: "ticket.state is terminal at closed: it cannot move to open".to_owned(),
        }),
    );
    assert_eq!(pg_problem.status, StatusCode::CONFLICT);
    assert_eq!(
        pg_problem.message,
        "ticket.state is terminal at closed: it cannot move to open"
    );

    // 3. Column CHECK constraint stays 422 Unprocessable Entity.
    let ck_problem = refusal_of(
        &operation,
        table,
        Error::Constraint(Constraint {
            kind: ConstraintKind::Check,
            columns: Vec::new(),
            constraint: Some("ck_ticket_state_values".to_owned()),
            message: "CHECK constraint failed: state IN ('open', 'in_progress', 'closed')"
                .to_owned(),
        }),
    );
    assert_eq!(ck_problem.status, StatusCode::UNPROCESSABLE_ENTITY);

    // 4. Pre-write transition check in table route update names both states in 409.
    tickets
        .create_one(&values(json!({"id": "t2", "state": "open"})))
        .expect("create t2");

    let mut req = TableRequest {
        input: Some(json!({"state": "open"})),
        ..TableRequest::default()
    };
    req.path_arg("id", "t1").unwrap();
    let refused = orm
        .table_operation(&operation, None, &req)
        .expect_err("pre-write check must refuse closed -> open");
    assert_eq!(refused.status, StatusCode::CONFLICT);
    assert_eq!(refused.code, "conflict");
    assert_eq!(
        refused.message,
        "Ticket.state cannot move from closed to open"
    );

    // Nullable pre-write check: null -> approved is refused naming null.
    let mut null_req = TableRequest {
        input: Some(json!({"review": "approved"})),
        ..TableRequest::default()
    };
    null_req.path_arg("id", "t2").unwrap();
    let null_refused = orm
        .table_operation(&operation, None, &null_req)
        .expect_err("pre-write check must refuse null -> approved");
    assert_eq!(null_refused.status, StatusCode::CONFLICT);
    assert_eq!(
        null_refused.message,
        "Ticket.review cannot move from null to approved"
    );

    // Allowed transition succeeds through table route update.
    let mut ok_req = TableRequest {
        input: Some(json!({"state": "in_progress", "review": "retry"})),
        ..TableRequest::default()
    };
    ok_req.path_arg("id", "t2").unwrap();
    let moved = orm
        .table_operation(&operation, None, &ok_req)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(
        moved,
        json!({"id": "t2", "state": "in_progress", "review": "retry"})
    );

    // Nullable toNull allowed transition succeeds; invalid reverse move refused naming states.
    let mut clear_req = TableRequest {
        input: Some(json!({"review": null})),
        ..TableRequest::default()
    };
    clear_req.path_arg("id", "t2").unwrap();
    let cleared = orm
        .table_operation(&operation, None, &clear_req)
        .unwrap()
        .row()
        .unwrap();
    assert_eq!(
        cleared,
        json!({"id": "t2", "state": "in_progress", "review": null})
    );

    let mut back_req = TableRequest {
        input: Some(json!({"state": "open"})),
        ..TableRequest::default()
    };
    back_req.path_arg("id", "t2").unwrap();
    let back_refused = orm
        .table_operation(&operation, None, &back_req)
        .expect_err("pre-write check must refuse in_progress -> open");
    assert_eq!(back_refused.status, StatusCode::CONFLICT);
    assert_eq!(
        back_refused.message,
        "Ticket.state cannot move from in_progress to open"
    );
}
