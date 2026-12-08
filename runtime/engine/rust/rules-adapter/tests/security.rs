//! Integration tests for tenant isolation (`Host::with_tenant`) and
//! caller-scoped rollup reads (`Host::with_read_filter`) on SQLite.

#![cfg(feature = "sqlite")]

use serde_json::{json, Value};
use superschematic_rules_adapter::{sqlite, Caller, Error, Host, Layout};

fn board_card_layout(with_tenancy: bool) -> Layout {
    let mut doc = json!({
        "types": {
            "Board": {
                "type": "Board",
                "table": "board",
                "key": { "field": "id", "column": "id", "type": "string" },
                "version": "_version",
                "uses": [
                    {
                        "id": "status",
                        "behavior": "Workflow",
                        "fields": [
                            { "name": "status", "field": "status", "column": "status", "type": "string", "value": true },
                            { "name": "enteredAt", "field": "statusEnteredAt", "column": "status_entered_at", "type": "Temporal.DateTime" }
                        ]
                    },
                    {
                        "id": "Rollups",
                        "behavior": "Rollups",
                        "fields": []
                    }
                ],
                "spec": {
                    "name": "Board",
                    "uses": [
                        {
                            "id": "status",
                            "behavior": "Workflow",
                            "anchor": { "field": "status" },
                            "config": {
                                "states": ["active", "archived"],
                                "initial": "active",
                                "transitions": [{ "from": "active", "to": "archived" }]
                            }
                        },
                        {
                            "id": "Rollups",
                            "behavior": "Rollups",
                            "config": {
                                "rollups": {
                                    "cards": { "schema": "Card", "link": "board", "function": "count" },
                                    "byStatus": { "schema": "Card", "link": "board", "function": "countBy", "field": "status" },
                                    "allDone": { "schema": "Card", "link": "board", "function": "all", "outcomes": ["success"], "gatedStates": ["archived"] }
                                }
                            }
                        }
                    ]
                }
            },
            "Card": {
                "type": "Card",
                "table": "card",
                "key": { "field": "id", "column": "id", "type": "string" },
                "version": "_version",
                "own": [{ "field": "board", "column": "board_id", "type": "string" }],
                "uses": [
                    {
                        "id": "status",
                        "behavior": "Workflow",
                        "fields": [{ "name": "status", "field": "status", "column": "status", "type": "string", "value": true }]
                    }
                ],
                "spec": {
                    "name": "Card",
                    "fields": [
                        { "name": "board", "type": "Board", "relation": { "name": "board", "type": "Board" } }
                    ],
                    "uses": [
                        {
                            "id": "status",
                            "behavior": "Workflow",
                            "anchor": { "field": "status" },
                            "config": {
                                "states": ["backlog", "in_review", "done"],
                                "initial": "backlog",
                                "transitions": [
                                    { "from": "backlog", "to": "in_review" },
                                    { "from": "in_review", "to": "done" },
                                    { "from": "backlog", "to": "done" }
                                ],
                                "outcomes": { "done": "success" }
                            }
                        }
                    ]
                }
            }
        }
    });
    if with_tenancy {
        doc["tenantTables"] = json!(["board", "card"]);
    }
    Layout::from_json(&doc.to_string()).expect("valid layout JSON")
}

#[test]
fn tenant_store_blocks_cross_tenant_operations_and_fails_closed() {
    let conn = rusqlite::Connection::open_in_memory().expect("open sqlite");
    conn.execute_batch(
        r#"
        CREATE TABLE "board" (
            "tenant_id" TEXT NOT NULL,
            "id" TEXT NOT NULL,
            "status" TEXT NOT NULL,
            "status_entered_at" TEXT,
            "_version" INTEGER NOT NULL DEFAULT 1,
            PRIMARY KEY ("tenant_id", "id")
        );
        CREATE TABLE "card" (
            "tenant_id" TEXT NOT NULL,
            "id" TEXT NOT NULL,
            "board_id" TEXT NOT NULL,
            "status" TEXT NOT NULL,
            "status_entered_at" TEXT,
            "_version" INTEGER NOT NULL DEFAULT 1,
            PRIMARY KEY ("tenant_id", "id")
        );
        INSERT INTO "board" ("tenant_id", "id", "status", "_version") VALUES ('tenant-a', 'b1', 'active', 1);
        INSERT INTO "card" ("tenant_id", "id", "board_id", "status", "_version") VALUES ('tenant-a', 'c1', 'b1', 'done', 1);
        "#,
    )
    .expect("seed tables");

    let core = superschematic_rules_behaviors::core();
    let layout = board_card_layout(true);
    let caller = Caller::new("alice", Vec::<String>::new());

    // Without a tenant, Host fails closed.
    let no_tenant_host = Host::new(&core, &layout);
    let err = sqlite::run_read(&no_tenant_host, &conn, "Board", "b1", caller.clone())
        .expect_err("missing tenant must fail closed");
    assert!(
        err.to_string().contains("tenant context is required"),
        "expected missing tenant error, got {err:?}"
    );

    // Tenant B cannot read or transition Tenant A's board.
    let host_b = Host::new(&core, &layout).with_tenant("tenant-b");
    let read_b = sqlite::run_read(&host_b, &conn, "Board", "b1", caller.clone())
        .expect_err("tenant-b must not read tenant-a board");
    assert!(
        matches!(read_b, Error::Refused(ref r) if r.status == 404),
        "expected 404 for cross-tenant read, got {read_b:?}"
    );
    let trans_b = sqlite::run_operation(
        &host_b,
        &conn,
        "Board",
        "b1",
        "status",
        "transition",
        json!({"to": "archived"}),
        caller.clone(),
    )
    .expect_err("tenant-b must not transition tenant-a board");
    assert!(
        matches!(trans_b, Error::Refused(ref r) if r.status == 404),
        "expected 404 for cross-tenant transition, got {trans_b:?}"
    );

    // Tenant A's row is still active, and Tenant A can read its rollups and transition it.
    let host_a = Host::new(&core, &layout).with_tenant("tenant-a");
    let view_a = sqlite::run_read(&host_a, &conn, "Board", "b1", caller.clone())
        .expect("tenant-a reads its own board");
    assert_eq!(
        view_a["Rollups"]["values"],
        json!({"cards": 1, "byStatus": {"done": 1}, "allDone": true})
    );
    let moved = sqlite::run_operation(
        &host_a,
        &conn,
        "Board",
        "b1",
        "status",
        "transition",
        json!({"to": "archived"}),
        caller,
    )
    .expect("tenant-a transitions its own board");
    assert_eq!(moved["to"], json!("archived"));
}

#[test]
fn rollups_read_view_respects_read_filter_while_guard_counts_all_rows() {
    let conn = rusqlite::Connection::open_in_memory().expect("open sqlite");
    conn.execute_batch(
        r#"
        CREATE TABLE "board" (
            "id" TEXT PRIMARY KEY,
            "status" TEXT NOT NULL,
            "status_entered_at" TEXT,
            "_version" INTEGER NOT NULL DEFAULT 1
        );
        CREATE TABLE "card" (
            "id" TEXT PRIMARY KEY,
            "board_id" TEXT NOT NULL,
            "audience" TEXT NOT NULL,
            "status" TEXT NOT NULL,
            "status_entered_at" TEXT,
            "_version" INTEGER NOT NULL DEFAULT 1
        );
        INSERT INTO "board" ("id", "status", "_version") VALUES ('b1', 'active', 1);
        INSERT INTO "card" ("id", "board_id", "audience", "status", "_version") VALUES
            ('c-public', 'b1', 'everyone', 'done', 1),
            ('c-secret', 'b1', 'private', 'in_review', 1);
        "#,
    )
    .expect("seed tables");

    let core = superschematic_rules_behaviors::core();
    let layout = board_card_layout(false);
    let outsider = Caller::new("outsider", Vec::<String>::new());
    let member = Caller::new("member", Vec::<String>::new());

    // Outsider's read filter restricts Card to audience = 'everyone'.
    let outsider_host = Host::new(&core, &layout).with_read_filter(|type_name, offset| {
        if type_name == "Card" {
            Ok((
                vec![format!(r#""card"."audience" = ?{}"#, offset + 1)],
                vec![Value::String("everyone".into())],
            ))
        } else {
            Ok((Vec::new(), Vec::new()))
        }
    });
    let member_host = Host::new(&core, &layout);

    // Outsider's view only counts the public card.
    let outsider_view = sqlite::run_read(&outsider_host, &conn, "Board", "b1", outsider.clone())
        .expect("outsider reads board view");
    let member_view = sqlite::run_read(&member_host, &conn, "Board", "b1", member)
        .expect("member reads board view");
    assert_eq!(
        outsider_view["Rollups"]["values"],
        json!({"cards": 1, "byStatus": {"done": 1}, "allDone": true}),
        "member_view={member_view:?}"
    );
    assert_eq!(
        member_view["Rollups"]["values"],
        json!({"cards": 2, "byStatus": {"done": 1, "in_review": 1}, "allDone": false})
    );

    // Workflow transition guard (allDone) still counts the hidden card and vetoes the outsider's transition!
    let veto = sqlite::run_operation(
        &outsider_host,
        &conn,
        "Board",
        "b1",
        "status",
        "transition",
        json!({"to": "archived"}),
        outsider,
    )
    .expect_err("guard must still see hidden in_review card");
    assert!(
        matches!(veto, Error::Refused(ref r) if r.status == 409),
        "expected 409 veto from Rollups guard, got {veto:?}"
    );
}
