//! Development-mode integration tests for what a formula reads beyond its
//! row (#1315): types defined as JSON documents, with no generated code,
//! an order whose total reads the sum of its lines, the lines of one kind,
//! and its customer's tier. A write of a line is heard by its order, which
//! the runner makes stale; a write of the customer shows at the order's
//! next read; and a publish holds what the formulas read on other types.

mod common;

use common::Host;
use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::Request;

fn computer() -> Caller {
    Caller::new("computer", ["orders.compute"])
}

fn customer_doc() -> Value {
    json!({
        "name": "Customer",
        "fields": [
            {"name": "tier", "typeRef": {"name": "string"}},
            {"name": "apiKey", "typeRef": {"name": "string"}, "secret": true}
        ]
    })
}

fn order_doc(config: Value) -> Value {
    json!({
        "name": "Order",
        "fields": [
            {"name": "customer", "typeRef": {"name": "Customer"}, "relation": {"type": "Customer"}},
            {"name": "shipping", "typeRef": {"name": "number"}},
            {"name": "total", "typeRef": {"name": "number"}},
            {"name": "goods", "typeRef": {"name": "number"}}
        ],
        "behaviors": [{"name": "Formulas", "config": config}]
    })
}

fn line_doc(behaviors: Value) -> Value {
    json!({
        "name": "Line",
        "fields": [
            {"name": "order", "typeRef": {"name": "Order"}, "relation": {"type": "Order"}},
            {"name": "kind", "typeRef": {"name": "string"}},
            {"name": "amount", "typeRef": {"name": "number"}},
            {"name": "billable", "typeRef": {"name": "boolean"}},
            {"name": "extra", "typeRef": {"name": "Generic.JSON"}},
            {"name": "token", "typeRef": {"name": "string"}, "secret": true},
            {"name": "tags", "typeRef": {"name": "string", "isArray": true}}
        ],
        "behaviors": behaviors
    })
}

fn orders() -> Value {
    json!({
        "permission": "orders.compute",
        "sets": {
            "amounts": {"schema": "Line", "link": "order", "fold": "sum", "field": "amount"},
            "wares": {"schema": "Line", "link": "order", "where": {"kind": "goods"}, "fields": ["amount", "kind"]}
        },
        "fields": {
            "total": {"from": ["amounts", "shipping", "customer.tier"], "function": "total"},
            "goods": {"from": ["wares"], "function": "goods"}
        }
    })
}

fn host() -> Host {
    let mut host = Host::new();
    host.publish(customer_doc());
    host.publish(order_doc(orders()));
    host.publish(line_doc(json!([])));
    host.create("Customer", json!({"id": "c1", "tier": "gold"}))
        .expect("a customer");
    host.create(
        "Order",
        json!({"id": "o1", "customerId": "c1", "shipping": 5}),
    )
    .expect("an order");
    host
}

fn operation(host: &mut Host, id: &str, name: &str, params: Value) -> Value {
    host.as_(
        &computer(),
        &Request::Operation {
            type_name: "Order".into(),
            id: id.into(),
            use_id: "Formulas".into(),
            operation: name.into(),
            params,
            preconditions: serde_json::Map::new(),
            expected_version: None,
        },
    )
    .unwrap_or_else(|refusal| panic!("{name}: {}", refusal.message))
}

// What a host does with a row: it reads what is pending, runs each
// function, and settles with the basis it read. Gold pays no shipping.
fn compute(host: &mut Host, id: &str) -> Value {
    let pending = operation(host, id, "pending", json!({}));
    let mut values = serde_json::Map::new();
    for item in pending["items"].as_array().expect("items") {
        let inputs = &item["inputs"];
        let value = match item["function"].as_str().expect("a function") {
            "total" => {
                let shipping = match inputs["customer.tier"].as_str() {
                    Some("gold") => 0.0,
                    _ => inputs["shipping"].as_f64().unwrap_or(0.0),
                };
                inputs["amounts"].as_f64().unwrap_or(0.0) + shipping
            }
            _ => inputs["wares"]
                .as_array()
                .expect("the rows of the set")
                .iter()
                .filter_map(|row| row["amount"].as_f64())
                .sum(),
        };
        values.insert(
            item["field"].as_str().expect("a field").to_owned(),
            json!(value),
        );
    }
    operation(
        host,
        id,
        "settle",
        json!({"basis": pending["basis"], "values": values}),
    );
    pending
}

fn line(host: &mut Host, id: &str, kind: &str, amount: i64) {
    host.create(
        "Line",
        json!({"id": id, "orderId": "o1", "kind": kind, "amount": amount}),
    )
    .expect("a line");
}

#[test]
fn an_order_reads_its_lines_and_its_customer_through_the_handler() {
    let mut host = host();
    line(&mut host, "l1", "goods", 10);
    line(&mut host, "l2", "goods", 20);
    line(&mut host, "l3", "fee", 3);
    host.run_due();
    let pending = compute(&mut host, "o1");
    assert_eq!(
        pending["items"][0]["inputs"],
        json!({"amounts": 33, "shipping": 5, "customer.tier": "gold"})
    );
    assert_eq!(
        pending["items"][1]["inputs"]["wares"],
        json!([{"amount": 10, "kind": "goods"}, {"amount": 20, "kind": "goods"}])
    );
    let order = host.get("Order", "o1").expect("get");
    assert_eq!(
        [&order["total"], &order["goods"], &order["formulasStale"]],
        [&json!(33.0), &json!(30.0), &json!([])]
    );
}

#[test]
fn a_write_of_a_line_is_heard_by_its_order() {
    let mut host = host();
    line(&mut host, "l1", "goods", 10);
    host.run_due();
    compute(&mut host, "o1");
    assert_eq!(
        host.get("Order", "o1").expect("get")["formulasHasStale"],
        json!(false)
    );

    // The line's write flags nothing in its own command: the order hears
    // it when the runner runs the line's change.
    host.update("Line", "l1", json!({"amount": 40}))
        .expect("an update");
    let ran = host.run_due();
    assert_eq!(ran.len(), 1, "the line's change");
    let order = host.get("Order", "o1").expect("get");
    assert_eq!(order["formulasHasStale"], json!(true));
    assert_eq!(order["formulasStale"], json!(["total", "goods"]));
    compute(&mut host, "o1");
    let order = host.get("Order", "o1").expect("get");
    assert_eq!(
        [&order["total"], &order["goods"]],
        [&json!(40.0), &json!(40.0)]
    );

    // A line that leaves the where leaves the set, and a line of no kind
    // the set holds moves only the fold.
    host.update("Line", "l1", json!({"kind": "fee"}))
        .expect("an update");
    host.run_due();
    assert_eq!(
        host.get("Order", "o1").expect("get")["formulasStale"],
        json!(["goods"])
    );
    compute(&mut host, "o1");
    line(&mut host, "l2", "fee", 2);
    host.run_due();
    assert_eq!(
        host.get("Order", "o1").expect("get")["formulasStale"],
        json!(["total"])
    );
}

/// A set's where takes the tests of the ORM's filter (#1315): a line whose
/// write moves it across a test's bound is heard by its order as one that
/// moves an equality is, and one that stays on its side flags nothing.
#[test]
fn a_write_that_moves_a_line_across_a_wheres_test_is_heard_by_its_order() {
    let config = json!({
        "permission": "orders.compute",
        "sets": {
            "wares": {"schema": "Line", "link": "order",
                "where": {"kind": {"in": ["goods", "gift"]}, "amount": {"gte": 10, "lt": 100}},
                "fields": ["amount", "kind"]}
        },
        "fields": {"goods": {"from": ["wares"], "function": "goods"}}
    });
    let mut host = Host::new();
    host.publish(customer_doc());
    host.publish(order_doc(config));
    host.publish(line_doc(json!([])));
    host.create("Order", json!({"id": "o1", "shipping": 5}))
        .expect("an order");
    line(&mut host, "l1", "goods", 10);
    line(&mut host, "l2", "gift", 100);
    line(&mut host, "l3", "fee", 50);
    host.run_due();
    let pending = compute(&mut host, "o1");
    assert_eq!(
        pending["items"][0]["inputs"]["wares"],
        json!([{"amount": 10, "kind": "goods"}])
    );
    let stale = |host: &mut Host| host.get("Order", "o1").expect("get")["formulasHasStale"].clone();
    assert_eq!(stale(&mut host), json!(false));

    // Under the upper bound: the gift joins the set.
    host.update("Line", "l2", json!({"amount": 99}))
        .expect("an update");
    host.run_due();
    assert_eq!(stale(&mut host), json!(true));
    assert_eq!(
        compute(&mut host, "o1")["items"][0]["inputs"]["wares"],
        json!([
            {"amount": 10, "kind": "goods"}, {"amount": 99, "kind": "gift"}
        ])
    );
    // Under the lower bound: the goods leave it.
    host.update("Line", "l1", json!({"amount": 9}))
        .expect("an update");
    host.run_due();
    assert_eq!(stale(&mut host), json!(true));
    compute(&mut host, "o1");
    assert_eq!(host.get("Order", "o1").expect("get")["goods"], json!(99.0));
    // A fee that moves within the bounds stays outside the in.
    host.update("Line", "l3", json!({"amount": 60}))
        .expect("an update");
    host.run_due();
    assert_eq!(stale(&mut host), json!(false));
}

#[test]
fn a_write_of_the_customer_shows_at_the_orders_next_read() {
    let mut host = host();
    compute(&mut host, "o1");
    assert_eq!(
        host.get("Order", "o1").expect("get")["total"],
        json!(0.0),
        "gold pays no shipping"
    );
    host.update("Customer", "c1", json!({"tier": "basic"}))
        .expect("an update");
    assert!(host.run_due().is_empty(), "no order hears its customer");
    // The flag is the last write's: the read judges against the customer
    // as it is, and staleFormulas reads every order.
    let order = host.get("Order", "o1").expect("get");
    assert_eq!(order["formulasHasStale"], json!(false));
    assert_eq!(order["formulasStale"], json!(["total"]));
    let listed = host
        .as_(
            &computer(),
            &Request::TableOperation {
                type_name: "Order".into(),
                use_id: "Formulas".into(),
                operation: "staleFormulas".into(),
                params: json!({}),
            },
        )
        .expect("staleFormulas");
    assert_eq!(listed["items"][0]["id"], json!("o1"));
    compute(&mut host, "o1");
    assert_eq!(host.get("Order", "o1").expect("get")["total"], json!(5.0));
}

#[test]
fn a_publish_holds_what_the_formulas_read_on_other_types() {
    let reads = |from: Value| json!({"permission": "orders.compute", "fields": {"total": {"from": from, "function": "f"}}});
    let set = |set: Value| {
        json!({"permission": "orders.compute", "sets": {"lines": set},
            "fields": {"total": {"from": ["lines"], "function": "f"}}})
    };
    for (config, expected) in [
        (
            reads(json!(["customer.rank"])),
            "fields: total reads customer.rank: Customer has no field rank",
        ),
        (
            reads(json!(["customer.apiKey"])),
            "fields: total reads customer.apiKey, which is secret: a secret is in no operation's result",
        ),
        (
            reads(json!(["customer.owner.tier"])),
            "fields: total reads customer.owner.tier: owner is not a to-one relation of Customer (its relations: none)",
        ),
        (
            set(json!({"schema": "Line", "link": "owner", "fold": "count"})),
            "sets: lines: Line has no to-one relation owner to Order (its relations to Order: order)",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fold": "sum", "field": "kind"})),
            "sets: lines: sum takes a number or integer field, and Line's kind holds a string",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fields": ["weight"]})),
            "sets: lines: Line has no field weight a set reads",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fields": ["tags"]})),
            "sets: lines: Line has no field tags a set reads",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fields": ["token"]})),
            "sets: lines reads Line's token, which is secret: a secret is in no operation's result",
        ),
        // A where's field holds a string, a number, a boolean, a date or a
        // date-time, and a test that orders is of no boolean and of an
        // operand of its field's kind (#1315).
        (
            set(json!({"schema": "Line", "link": "order", "fold": "count", "where": {"extra": {"eq": "2026-01-01"}}})),
            "sets: lines: where holds a string, a number, a boolean, a date or a date-time, and Line's extra holds any JSON value",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fold": "count", "where": {"billable": {"gt": 1}}})),
            "sets: lines: where's gt orders a number, a string, a date or a date-time field, and Line's billable holds a boolean",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fold": "count", "where": {"amount": {"gte": 1, "lt": "ten"}}})),
            "sets: lines: where's lt orders Line's amount, which holds a number, against \"ten\"",
        ),
        (
            set(json!({"schema": "Line", "link": "order", "fold": "count", "where": {"kind": {"lte": 3}}})),
            "sets: lines: where's lte orders Line's kind, which holds a string, against 3",
        ),
    ] {
        // The order is published first with no input beyond its row, so
        // that the line, which points at it, has a version to be read.
        let mut host = Host::new();
        host.publish(customer_doc());
        host.publish(order_doc(reads(json!(["shipping"]))));
        host.publish(line_doc(json!([])));
        host.ok(&Request::Define {
            document: order_doc(config),
        });
        let refusal = host.refused(&Request::Publish {
            type_name: "Order".into(),
            discard: false,
            renames: Vec::new(),
        });
        assert_eq!(refusal.code, Code::InvalidSchema, "{expected}");
        assert!(
            refusal.message.contains(expected),
            "expected {expected:?} in {:?}",
            refusal.message
        );
    }
}

#[test]
fn a_publish_of_a_type_holds_what_other_types_formulas_read_of_it() {
    // The order's set is published before the line it reads, and reads no
    // rows until the line has a version.
    let mut host = Host::new();
    host.publish(customer_doc());
    host.publish(order_doc(orders()));
    // A line whose amount reads its order's total closes a circle.
    let circle = json!([{"name": "Formulas", "config": {"permission": "orders.compute",
        "fields": {"amount": {"from": ["order.total"], "function": "f"}}}}]);
    host.ok(&Request::Define {
        document: line_doc(circle),
    });
    let refusal = host.refused(&Request::Publish {
        type_name: "Line".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert_eq!(refusal.code, Code::InvalidSchema);
    assert!(
        refusal.message.contains(
            "fields: Line.amount reads Order.total reads Line.amount: formulas that read one another in a circle have no order to compute in"
        ),
        "{:?}",
        refusal.message
    );
    // A customer whose tier turns secret is one the order no longer reads.
    host.ok(&Request::Define {
        document: json!({"name": "Customer", "fields": [
            {"name": "tier", "typeRef": {"name": "string"}, "secret": true}
        ]}),
    });
    let refusal = host.refused(&Request::Publish {
        type_name: "Customer".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert!(
        refusal.message.contains(
            "type Order: behavior Formulas config: fields: total reads customer.tier, which is secret: a secret is in no operation's result"
        ),
        "{:?}",
        refusal.message
    );
}
