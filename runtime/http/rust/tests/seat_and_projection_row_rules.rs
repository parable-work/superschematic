//! Integration tests for seat row rules and projection row rules on SQLite (#681).

#![cfg(feature = "sqlite")]

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::routes::{TableOperation, TableRequest};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Repositories};
use superschematic_http_runtime::orm::{Definition, Values};
use superschematic_http_runtime::page::PageRequest;
use superschematic_http_runtime::Principal;

const SEATS_AND_PROJECTION_SQLITE: &str = r#"{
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
  "tables": [
    {
      "name": "Problem",
      "table": "problem",
      "key": "id",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "problem.id", "key": true, "required": true, "uuid": true, "filter": ["eq", "in"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "problem.title", "required": true, "filter": ["eq"]},
        {"name": "ownerId", "column": "owner_id", "field": "ownerId", "qualified": "problem.owner_id", "uuid": true, "filter": ["eq"]},
        {"name": "agent", "column": "agent", "field": "agent", "qualified": "problem.agent", "uuid": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\", \"title\", \"owner_id\", \"agent\"",
        "qualifiedColumns": "problem.id, problem.title, problem.owner_id, problem.agent",
        "getOne": "SELECT \"id\", \"title\", \"owner_id\", \"agent\" FROM problem WHERE id = ?1",
        "findOne": "SELECT %s FROM problem%s LIMIT 1",
        "findMany": "SELECT %s FROM problem%s%s%s",
        "page": "SELECT %s FROM problem%s ORDER BY %s LIMIT %d",
        "pageOrder": "%s %s",
        "pageTiebreak": "problem.id ASC",
        "pageAfterKey": "problem.id > ?%d",
        "pageAfter": "(%s, problem.id) > (?%d, ?%d)",
        "pageKeyExists": "SELECT 1 FROM problem WHERE id = ?1 LIMIT 1",
        "count": "SELECT COUNT(*) FROM problem%s",
        "update": "UPDATE problem SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"title\", \"owner_id\", \"agent\"",
        "delete": "DELETE FROM problem WHERE id = ?1"
      },
      "seats": {
        "table": "problem_seats_occupants",
        "rowColumn": "problem_seats_occupants.problem_id",
        "seatColumn": "problem_seats_occupants.seat",
        "subjectColumn": "problem_seats_occupants.subject",
        "seats": {
          "commander": {},
          "responsible": {"fromField": "agent"}
        }
      }
    },
    {
      "name": "ProblemSummary",
      "table": "problem_summary",
      "key": "id",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "problem_summary.id", "key": true, "required": true, "uuid": true, "filter": ["eq", "in"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "problem_summary.title", "required": true, "filter": ["eq"]},
        {"name": "ownerId", "column": "owner_id", "field": "ownerId", "qualified": "problem_summary.owner_id", "uuid": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\", \"title\", \"owner_id\"",
        "qualifiedColumns": "problem_summary.id, problem_summary.title, problem_summary.owner_id",
        "getOne": "SELECT \"id\", \"title\", \"owner_id\" FROM problem_summary WHERE id = ?1",
        "findOne": "SELECT %s FROM problem_summary%s LIMIT 1",
        "findMany": "SELECT %s FROM problem_summary%s%s%s",
        "page": "SELECT %s FROM problem_summary%s ORDER BY %s LIMIT %d",
        "pageOrder": "%s %s",
        "pageTiebreak": "problem_summary.id ASC",
        "pageAfterKey": "problem_summary.id > ?%d",
        "pageAfter": "(%s, problem_summary.id) > (?%d, ?%d)",
        "pageKeyExists": "SELECT 1 FROM problem_summary WHERE id = ?1 LIMIT 1",
        "count": "SELECT COUNT(*) FROM problem_summary%s"
      }
    }
  ]
}"#;

fn base62_uuid(hyphenated: &str) -> String {
    const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let hex: String = hyphenated.chars().filter(|c| *c != '-').collect();
    let mut n = u128::from_str_radix(&hex, 16).expect("valid uuid hex");
    if n == 0 {
        return "0".to_owned();
    }
    let mut out = Vec::new();
    while n > 0 {
        out.push(BASE62[(n % 62) as usize]);
        n /= 62;
    }
    out.reverse();
    String::from_utf8(out).unwrap()
}

fn path_id(id: &str) -> Values {
    json!({"id": id}).as_object().unwrap().clone()
}

fn list_req() -> TableRequest {
    TableRequest {
        page: Some(PageRequest {
            limit: 50,
            sort: None,
            cursor: None,
        }),
        ..TableRequest::default()
    }
}

fn titles_of(items: &[Value]) -> Vec<String> {
    let mut out: Vec<String> = items
        .iter()
        .map(|row| row["title"].as_str().unwrap().to_owned())
        .collect();
    out.sort();
    out
}

#[test]
fn seat_and_projection_row_rules_execute_on_sqlite() {
    let definition = Definition::parse(SEATS_AND_PROJECTION_SQLITE).expect("definition");
    let conn = rusqlite::Connection::open_in_memory().expect("open");
    conn.execute_batch(
        "CREATE TABLE problem (
            id TEXT PRIMARY KEY,
            title TEXT NOT NULL,
            owner_id TEXT,
            agent TEXT
        );
        CREATE TABLE problem_seats_occupants (
            id TEXT PRIMARY KEY,
            problem_id TEXT NOT NULL,
            seat TEXT NOT NULL,
            subject TEXT NOT NULL
        );
        CREATE VIEW problem_summary AS
            SELECT id, title, owner_id FROM problem;",
    )
    .expect("ddl");

    let kim_hyphen = "00000000-0000-4000-8000-0000000000a2";
    let kim_base62 = base62_uuid(kim_hyphen);
    let lee_hyphen = "00000000-0000-4000-8000-0000000000a3";
    let lee_base62 = base62_uuid(lee_hyphen);
    let p1 = "00000000-0000-4000-8000-000000000001";
    let p2 = "00000000-0000-4000-8000-000000000002";
    let p3 = "00000000-0000-4000-8000-000000000003";

    conn.execute(
        "INSERT INTO problem VALUES (?1, 'occ-commander', ?2, NULL)",
        rusqlite::params![p1, lee_hyphen],
    )
    .unwrap();
    conn.execute(
        "INSERT INTO problem VALUES (?1, 'from-agent', ?2, ?3)",
        rusqlite::params![p2, lee_hyphen, kim_hyphen],
    )
    .unwrap();
    conn.execute(
        "INSERT INTO problem VALUES (?1, 'text-seated', ?2, NULL)",
        rusqlite::params![p3, kim_hyphen],
    )
    .unwrap();
    conn.execute(
        "INSERT INTO problem_seats_occupants VALUES ('o1', ?1, 'commander', ?2)",
        rusqlite::params![p1, kim_base62],
    )
    .unwrap();
    conn.execute(
        "INSERT INTO problem_seats_occupants VALUES ('o2', ?1, 'commander', 'svc:oncall')",
        rusqlite::params![p3],
    )
    .unwrap();

    let orm = Repositories::new(&conn, &definition).expect("repos");

    // 1. Seat row rule (occupants sub-table + mixed with ownerId).
    let list_commander = TableOperation::parse(
        r#"{
            "kind": "list",
            "type": "Problem",
            "view": ["id", "title"],
            "by": ["ownerId", "seat:commander"],
            "overridePermission": "problems.admin"
        }"#,
    )
    .unwrap();
    // Kim (hyphenated UUID) matches p1 via seat:commander (canonicalized to base62) and p3 via ownerId.
    let kim_p = Principal::new(kim_hyphen, std::iter::empty::<&str>());
    let page = orm
        .table_operation(&list_commander, Some(&kim_p), &list_req())
        .expect("list for kim")
        .page()
        .unwrap();
    assert_eq!(titles_of(&page.items), vec!["occ-commander", "text-seated"]);

    // Non-UUID service caller skips ownerId and matches p3 via seat:commander.
    let oncall_p = Principal::new("svc:oncall", std::iter::empty::<&str>());
    let page = orm
        .table_operation(&list_commander, Some(&oncall_p), &list_req())
        .expect("list for svc:oncall")
        .page()
        .unwrap();
    assert_eq!(titles_of(&page.items), vec!["text-seated"]);

    // Override permission sees all 3 rows.
    let admin_p = Principal::new("svc:other", ["problems.admin"]);
    let page = orm
        .table_operation(&list_commander, Some(&admin_p), &list_req())
        .expect("list for admin")
        .page()
        .unwrap();
    assert_eq!(
        titles_of(&page.items),
        vec!["from-agent", "occ-commander", "text-seated"]
    );

    // 2. Seat with fromField (agent column) on read: kim reaches p2, lee gets 404.
    let read_responsible = TableOperation::parse(
        r#"{
            "kind": "read",
            "type": "Problem",
            "key": "id",
            "view": ["id", "title"],
            "by": ["seat:responsible"]
        }"#,
    )
    .unwrap();
    let kim_b62_p = Principal::new(&kim_base62, std::iter::empty::<&str>());
    let lee_b62_p = Principal::new(&lee_base62, std::iter::empty::<&str>());
    let row = orm
        .table_operation(
            &read_responsible,
            Some(&kim_b62_p),
            &TableRequest {
                path: path_id(p2),
                ..TableRequest::default()
            },
        )
        .expect("kim reads p2 via fromField")
        .row()
        .unwrap();
    assert_eq!(row["title"], json!("from-agent"));
    let err = orm
        .table_operation(
            &read_responsible,
            Some(&lee_b62_p),
            &TableRequest {
                path: path_id(p2),
                ..TableRequest::default()
            },
        )
        .expect_err("lee cannot read p2");
    assert_eq!(err.status, StatusCode::NOT_FOUND);

    // 3. Stale/unknown seat errors with 500 even for admin override.
    let read_unknown = TableOperation::parse(
        r#"{
            "kind": "read",
            "type": "Problem",
            "key": "id",
            "view": ["id", "title"],
            "by": ["seat:missing"],
            "overridePermission": "problems.admin"
        }"#,
    )
    .unwrap();
    let kim_admin_p = Principal::new(&kim_base62, ["problems.admin"]);
    let err = orm
        .table_operation(
            &read_unknown,
            Some(&kim_admin_p),
            &TableRequest {
                path: path_id(p1),
                ..TableRequest::default()
            },
        )
        .expect_err("unknown seat must fail");
    assert_eq!(err.status, StatusCode::INTERNAL_SERVER_ERROR);

    // 4. Projection (SQLite VIEW problem_summary) read and list with row rule by: ["ownerId"].
    let list_summary = TableOperation::parse(
        r#"{
            "kind": "list",
            "type": "ProblemSummary",
            "view": ["id", "title"],
            "by": ["ownerId"],
            "overridePermission": "problems.admin"
        }"#,
    )
    .unwrap();
    let read_summary = TableOperation::parse(
        r#"{
            "kind": "read",
            "type": "ProblemSummary",
            "key": "id",
            "view": ["id", "title"],
            "by": ["ownerId"]
        }"#,
    )
    .unwrap();
    let page = orm
        .table_operation(&list_summary, Some(&kim_b62_p), &list_req())
        .expect("kim lists projection")
        .page()
        .unwrap();
    assert_eq!(titles_of(&page.items), vec!["text-seated"]);

    let page = orm
        .table_operation(&list_summary, Some(&lee_b62_p), &list_req())
        .expect("lee lists projection")
        .page()
        .unwrap();
    assert_eq!(titles_of(&page.items), vec!["from-agent", "occ-commander"]);

    let row = orm
        .table_operation(
            &read_summary,
            Some(&kim_b62_p),
            &TableRequest {
                path: path_id(p3),
                ..TableRequest::default()
            },
        )
        .expect("kim reads own projection row")
        .row()
        .unwrap();
    assert_eq!(row["title"], json!("text-seated"));

    let err = orm
        .table_operation(
            &read_summary,
            Some(&kim_b62_p),
            &TableRequest {
                path: path_id(p1),
                ..TableRequest::default()
            },
        )
        .expect_err("kim cannot read lee's projection row");
    assert_eq!(err.status, StatusCode::NOT_FOUND);
}
