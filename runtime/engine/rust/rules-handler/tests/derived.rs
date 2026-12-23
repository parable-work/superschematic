//! Development-mode integration tests for Derived linked-row inputs (D73,
//! #650): single-hop and multi-hop to-one relation paths across published
//! types, immediate staleness on target-row updates (both in
//! staleDerivations and in Get/List derivedStale views), FK repointing and
//! clearing, and define/publish refusals for invalid or secret paths.

mod common;

use common::Host;
use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::Request;

fn deriver() -> Caller {
    Caller::new("deriver", ["tickets.derive"])
}

fn org_doc() -> Value {
    json!({
        "name": "Org",
        "fields": [
            {"name": "region", "typeRef": {"name": "string"}},
            {"name": "secretKey", "typeRef": {"name": "string"}, "secret": true}
        ]
    })
}

fn customer_doc() -> Value {
    json!({
        "name": "Customer",
        "fields": [
            {"name": "name", "typeRef": {"name": "string"}},
            {"name": "tier", "typeRef": {"name": "string"}},
            {"name": "apiToken", "typeRef": {"name": "string"}, "secret": true},
            {"name": "org", "typeRef": {"name": "Org"}, "relation": {"type": "Org", "onDelete": "SET NULL"}}
        ]
    })
}

fn ticket_doc(fields_config: Value) -> Value {
    json!({
        "name": "Ticket",
        "fields": [
            {"name": "subject", "typeRef": {"name": "string"}},
            {"name": "apiKey", "typeRef": {"name": "string"}, "secret": true},
            {"name": "priority", "typeRef": {"name": "string"}},
            {"name": "tierTag", "typeRef": {"name": "string"}},
            {"name": "customer", "typeRef": {"name": "Customer"}, "relation": {"type": "Customer", "onDelete": "SET NULL"}}
        ],
        "behaviors": [
            {
                "name": "Derived",
                "config": {
                    "permission": "tickets.derive",
                    "fields": fields_config
                }
            }
        ]
    })
}

fn table_op(host: &mut Host, operation: &str, params: Value) -> Value {
    host.as_(
        &deriver(),
        &Request::TableOperation {
            type_name: "Ticket".into(),
            use_id: "Derived".into(),
            operation: operation.into(),
            params,
        },
    )
    .unwrap_or_else(|refusal| panic!("{operation}: {}", refusal.message))
}

fn list_rows(host: &mut Host, type_name: &str) -> Vec<Value> {
    let page = host.ok(&Request::List {
        type_name: type_name.into(),
        filter: Value::Null,
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    });
    page["items"].as_array().cloned().unwrap_or_default()
}

#[test]
fn linked_derived_inputs_pull_settle_and_surface_stale_on_target_update() {
    let mut host = Host::new();
    host.publish(org_doc());
    host.publish(customer_doc());
    host.publish(ticket_doc(json!({
        "priority": {
            "from": ["subject", "customer.tier", "customer.org.region"],
            "instruction": "Assign priority from subject, tier and region.",
            "model": "standard"
        }
    })));

    host.create("Org", json!({"id": "o1", "region": "us"}))
        .expect("org");
    host.create(
        "Customer",
        json!({"id": "c1", "name": "Acme", "tier": "enterprise", "orgId": "o1"}),
    )
    .expect("customer");
    host.create(
        "Ticket",
        json!({"id": "t1", "subject": "Outage", "customerId": "c1"}),
    )
    .expect("ticket");

    let t1 = host.get("Ticket", "t1").expect("get");
    assert_eq!(t1["derivedStale"], json!(["priority"]));

    let pulled = table_op(&mut host, "staleDerivations", json!({}));
    assert_eq!(pulled["items"].as_array().map(Vec::len), Some(1));
    assert_eq!(
        pulled["items"][0]["inputs"],
        json!({
            "subject": "Outage",
            "customer.tier": "enterprise",
            "customer.org.region": "us"
        })
    );
    let h1 = pulled["items"][0]["sourceHash"].clone();

    let settled = table_op(
        &mut host,
        "settleDerivations",
        json!({
            "items": [
                {"id": "t1", "field": "priority", "sourceHash": h1, "value": "p0"}
            ]
        }),
    );
    assert_eq!(settled, json!({"settled": 1, "failed": 0, "skipped": []}));
    let t1 = host.get("Ticket", "t1").expect("get after settle");
    assert_eq!(t1["priority"], json!("p0"));
    assert_eq!(t1["derivedStale"], json!([]));

    // Updating Customer.tier without touching Ticket marks priority stale
    // immediately in Get, List and staleDerivations.
    host.update("Customer", "c1", json!({"tier": "free"}))
        .expect("update customer");
    let t1 = host.get("Ticket", "t1").expect("get after customer update");
    assert_eq!(t1["derivedStale"], json!(["priority"]));
    let listed = list_rows(&mut host, "Ticket");
    assert_eq!(listed[0]["derivedStale"], json!(["priority"]));

    let pulled2 = table_op(&mut host, "staleDerivations", json!({}));
    assert_eq!(pulled2["items"].as_array().map(Vec::len), Some(1));
    assert_eq!(
        pulled2["items"][0]["inputs"],
        json!({
            "subject": "Outage",
            "customer.tier": "free",
            "customer.org.region": "us"
        })
    );
    let h2 = pulled2["items"][0]["sourceHash"].clone();
    assert_ne!(h2, h1);

    // Settling with the stale hash is skipped as moved.
    let stale_settle = table_op(
        &mut host,
        "settleDerivations",
        json!({
            "items": [
                {"id": "t1", "field": "priority", "sourceHash": h1, "value": "p1"}
            ]
        }),
    );
    assert_eq!(
        stale_settle,
        json!({"settled": 0, "failed": 0, "skipped": [{"id": "t1", "field": "priority", "reason": "moved"}]})
    );

    // Settling with the new hash succeeds.
    let fresh_settle = table_op(
        &mut host,
        "settleDerivations",
        json!({
            "items": [
                {"id": "t1", "field": "priority", "sourceHash": h2, "value": "p2"}
            ]
        }),
    );
    assert_eq!(
        fresh_settle,
        json!({"settled": 1, "failed": 0, "skipped": []})
    );
    assert_eq!(
        host.get("Ticket", "t1").expect("get")["derivedStale"],
        json!([])
    );

    // Updating the 2-hop Org.region also turns Ticket stale immediately.
    host.update("Org", "o1", json!({"region": "eu"}))
        .expect("update org");
    assert_eq!(
        host.get("Ticket", "t1").expect("get")["derivedStale"],
        json!(["priority"])
    );
    let pulled3 = table_op(&mut host, "staleDerivations", json!({}));
    assert_eq!(
        pulled3["items"][0]["inputs"],
        json!({
            "subject": "Outage",
            "customer.tier": "free",
            "customer.org.region": "eu"
        })
    );
}

#[test]
fn repointing_and_clearing_nullable_fk_updates_derived_inputs() {
    let mut host = Host::new();
    host.publish(org_doc());
    host.publish(customer_doc());
    host.publish(ticket_doc(json!({
        "priority": {
            "from": ["subject", "customer.tier"],
            "instruction": "Rank priority.",
            "model": "standard"
        },
        "tierTag": {
            "from": ["customer.tier"],
            "instruction": "Tag tier.",
            "model": "fast"
        }
    })));

    host.create("Customer", json!({"id": "c1", "tier": "gold"}))
        .expect("c1");
    host.create("Customer", json!({"id": "c2", "tier": "bronze"}))
        .expect("c2");
    host.create(
        "Ticket",
        json!({"id": "t1", "subject": "Help", "customerId": "c1"}),
    )
    .expect("t1");

    let pulled = table_op(&mut host, "staleDerivations", json!({}));
    let items = pulled["items"].as_array().expect("items");
    assert_eq!(items.len(), 2);
    table_op(
        &mut host,
        "settleDerivations",
        json!({
            "items": [
                {"id": "t1", "field": "priority", "sourceHash": items[0]["sourceHash"], "value": "p1"},
                {"id": "t1", "field": "tierTag", "sourceHash": items[1]["sourceHash"], "value": "vip"}
            ]
        }),
    );
    assert_eq!(
        table_op(&mut host, "staleDerivations", json!({}))["items"],
        json!([])
    );

    // Repointing c1 -> c2 marks both stale with c2's tier.
    host.update("Ticket", "t1", json!({"customerId": "c2"}))
        .expect("repoint");
    let pulled2 = table_op(&mut host, "staleDerivations", json!({}));
    let items2 = pulled2["items"].as_array().expect("items");
    assert_eq!(items2.len(), 2);
    assert_eq!(
        items2[0]["inputs"],
        json!({"subject": "Help", "customer.tier": "bronze"})
    );
    table_op(
        &mut host,
        "settleDerivations",
        json!({
            "items": [
                {"id": "t1", "field": "priority", "sourceHash": items2[0]["sourceHash"], "value": "p3"},
                {"id": "t1", "field": "tierTag", "sourceHash": items2[1]["sourceHash"], "value": "std"}
            ]
        }),
    );

    // Clearing nullable customerId leaves priority stale with only subject and
    // leaves linked-only tierTag non-stale.
    host.update("Ticket", "t1", json!({"customerId": null}))
        .expect("clear fk");
    let pulled3 = table_op(&mut host, "staleDerivations", json!({}));
    assert_eq!(pulled3["items"].as_array().map(Vec::len), Some(1));
    assert_eq!(pulled3["items"][0]["field"], json!("priority"));
    assert_eq!(pulled3["items"][0]["inputs"], json!({"subject": "Help"}));
    assert_eq!(
        host.get("Ticket", "t1").expect("get")["derivedStale"],
        json!(["priority"])
    );
}

#[test]
fn invalid_and_secret_linked_inputs_are_refused_at_define_and_publish() {
    let mut host = Host::new();
    host.publish(org_doc());
    host.publish(customer_doc());

    // Define-time refusals (syntax, own relations, own secret field).
    for (from, expected) in [
        (
            "account.tier",
            "account is not a to-one relation of Ticket (its relations: customer)",
        ),
        (
            "subject.len",
            "subject is not a to-one relation of Ticket (its relations: customer)",
        ),
        ("customer.", "is not a valid relation path"),
        (
            "apiKey",
            "is derived from apiKey, which is secret: a secret never goes to a model",
        ),
    ] {
        let refusal = host.refused(&Request::Define {
            document: ticket_doc(json!({
                "priority": {
                    "from": [from],
                    "instruction": "Rank.",
                    "model": "standard"
                }
            })),
        });
        assert_eq!(refusal.code, Code::InvalidSchema, "{from}");
        assert!(
            refusal.message.contains(expected),
            "{from}: expected {expected:?} in {:?}",
            refusal.message
        );
    }

    // Publish-time refusals (cross-type target fields, intermediate hops, target secrets).
    for (from, expected) in [
        ("customer.bogus", "Customer has no field bogus"),
        (
            "customer.apiToken",
            "is derived from customer.apiToken, which is secret: a secret never goes to a model",
        ),
        (
            "customer.missing.region",
            "missing is not a to-one relation of Customer (its relations: org)",
        ),
        ("customer.org.bogus", "Org has no field bogus"),
        (
            "customer.org.secretKey",
            "is derived from customer.org.secretKey, which is secret: a secret never goes to a model",
        ),
    ] {
        host.ok(&Request::Define {
            document: ticket_doc(json!({
                "priority": {
                    "from": [from],
                    "instruction": "Rank.",
                    "model": "standard"
                }
            })),
        });
        let refusal = host.refused(&Request::Publish {
            type_name: "Ticket".into(),
            discard: false,
            renames: Vec::new(),
        });
        assert_eq!(refusal.code, Code::InvalidSchema, "{from}");
        assert!(
            refusal.message.contains(expected),
            "{from}: expected {expected:?} in {:?}",
            refusal.message
        );
    }
}
