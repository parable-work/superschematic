//! Development-mode integration tests for Formulas (#1312, #1313): a type
//! defined as a JSON document, with no generated code, whose formula
//! fields a host settles through the handler; a row's stale fields and
//! errors in its Get and List views; a list filtered and sorted on a
//! formula's value and on the stale flag; a caller's write of a formula
//! field refused, and one of an overridable field held until `recompute`
//! (#1319); and the define refusals of a circle, a required formula field
//! and a secret input.

mod common;

use common::Host;
use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::Request;

fn computer() -> Caller {
    Caller::new("computer", ["lines.compute"])
}

fn line_doc(fields: Value) -> Value {
    json!({
        "name": "Line",
        "fields": [
            {"name": "quantity", "typeRef": {"name": "number"}},
            {"name": "unitPrice", "typeRef": {"name": "number"}},
            {"name": "label", "typeRef": {"name": "string"}, "required": true},
            {"name": "apiKey", "typeRef": {"name": "string"}, "secret": true},
            {"name": "subtotal", "typeRef": {"name": "number"}},
            {"name": "total", "typeRef": {"name": "number"}}
        ],
        "behaviors": [
            {"name": "Formulas", "config": {"permission": "lines.compute", "fields": fields}}
        ]
    })
}

fn chain() -> Value {
    json!({
        "total": {"from": ["subtotal"], "function": "withTax"},
        "subtotal": {"from": ["quantity", "unitPrice"], "function": "multiply"}
    })
}

fn operation(host: &mut Host, id: &str, name: &str, params: Value) -> Value {
    host.as_(
        &computer(),
        &Request::Operation {
            type_name: "Line".into(),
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

fn stale_rows(host: &mut Host, params: Value) -> Value {
    host.as_(
        &computer(),
        &Request::TableOperation {
            type_name: "Line".into(),
            use_id: "Formulas".into(),
            operation: "staleFormulas".into(),
            params,
        },
    )
    .unwrap_or_else(|refusal| panic!("staleFormulas: {}", refusal.message))
}

// The ids of the rows a filter keeps, in the list's order.
fn kept(host: &mut Host, filter: Value) -> Vec<String> {
    let page = host.ok(&Request::List {
        type_name: "Line".into(),
        filter,
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    });
    page["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| item["id"].as_str().unwrap_or_default().to_owned())
        .collect()
}

// What a host does with the table: it pulls the stale rows, runs each
// function, and settles each row with the basis it read.
fn compute(host: &mut Host) -> usize {
    let pulled = stale_rows(host, json!({}));
    let rows = pulled["items"].as_array().cloned().unwrap_or_default();
    for row in &rows {
        let mut values = serde_json::Map::new();
        for item in row["items"].as_array().expect("items") {
            let read = |name: &str| -> f64 {
                values
                    .get(name)
                    .or_else(|| item["inputs"].get(name))
                    .and_then(Value::as_f64)
                    .unwrap_or(0.0)
            };
            let value = match item["function"].as_str().expect("a function") {
                "multiply" => read("quantity") * read("unitPrice"),
                _ => read("subtotal") * 1.5,
            };
            values.insert(
                item["field"].as_str().expect("a field").to_owned(),
                json!(value),
            );
        }
        let id = row["id"].as_str().expect("an id").to_owned();
        operation(
            host,
            &id,
            "settle",
            json!({"basis": row["basis"], "values": values}),
        );
    }
    rows.len()
}

#[test]
fn a_documents_formulas_are_settled_through_the_handler_and_listed_by_value() {
    let mut host = Host::new();
    host.publish(line_doc(chain()));
    for (id, quantity) in [("l1", 2), ("l2", 7), ("l3", 4)] {
        host.create(
            "Line",
            json!({"id": id, "label": id, "quantity": quantity, "unitPrice": 10}),
        )
        .expect("a line");
    }
    let fresh = host.get("Line", "l1").expect("get");
    assert_eq!(fresh["formulasStale"], json!(["subtotal", "total"]));
    assert_eq!(fresh["formulasErrors"], json!({}));
    assert_eq!(
        kept(&mut host, json!({"formulasHasStale": {"eq": true}})),
        ["l1", "l2", "l3"]
    );

    assert_eq!(compute(&mut host), 3);
    let settled = host.get("Line", "l2").expect("get");
    assert_eq!(settled["subtotal"], json!(70.0));
    assert_eq!(settled["total"], json!(105.0));
    assert_eq!(settled["formulasStale"], json!([]));
    assert_eq!(compute(&mut host), 0, "nothing is stale");

    // A formula's value is a column: a list filters and sorts on it.
    assert_eq!(kept(&mut host, json!({"total": {"gt": 50}})), ["l2", "l3"]);
    let sorted = host.ok(&Request::List {
        type_name: "Line".into(),
        filter: Value::Null,
        sort: serde_json::from_value(json!([{"field": "total", "desc": true}])).expect("a sort"),
        limit: None,
        cursor: None,
        deleted: false,
    });
    let ids: Vec<&str> = sorted["items"]
        .as_array()
        .expect("items")
        .iter()
        .filter_map(|row| row["id"].as_str())
        .collect();
    assert_eq!(ids, ["l2", "l3", "l1"]);

    // A moved input flags its row in the write's own command.
    host.update("Line", "l3", json!({"quantity": 1}))
        .expect("an update");
    assert_eq!(
        kept(&mut host, json!({"formulasHasStale": {"eq": true}})),
        ["l3"]
    );
    assert_eq!(
        host.get("Line", "l3").expect("get")["formulasStale"],
        json!(["subtotal", "total"])
    );
    assert_eq!(compute(&mut host), 1);
    assert_eq!(host.get("Line", "l3").expect("get")["total"], json!(15.0));
}

#[test]
fn a_callers_write_of_a_formula_field_is_refused_through_the_handler() {
    let mut host = Host::new();
    host.publish(line_doc(chain()));
    host.create(
        "Line",
        json!({"id": "l1", "label": "a", "quantity": 2, "unitPrice": 10}),
    )
    .expect("a line");
    let refusal = host
        .update("Line", "l1", json!({"total": 1}))
        .expect_err("refused");
    assert_eq!(refusal.code, Code::InvalidInstance, "{}", refusal.message);
    assert!(
        refusal
            .message
            .contains("total is computed by the function withTax"),
        "{}",
        refusal.message
    );
    let created = host
        .create(
            "Line",
            json!({"id": "l2", "label": "b", "quantity": 1, "unitPrice": 1, "subtotal": 1}),
        )
        .expect_err("refused");
    assert_eq!(created.code, Code::InvalidInstance, "{}", created.message);
}

/// A value typed over an overridable formula holds (#1319): the row reads
/// who wrote it, a list filters on the value written, the host's settle
/// leaves it and computes what reads it from it, and `recompute`, which
/// needs no permission of the host's, gives it back.
#[test]
fn a_value_typed_over_an_overridable_formula_holds_until_recompute() {
    let mut host = Host::new();
    let mut fields = chain();
    fields["subtotal"]["overridable"] = json!(true);
    host.publish(line_doc(fields));
    host.create(
        "Line",
        json!({"id": "l1", "label": "a", "quantity": 2, "unitPrice": 10}),
    )
    .expect("a line");
    compute(&mut host);
    let row = host.get("Line", "l1").expect("the row");
    assert_eq!(
        (&row["subtotal"], &row["total"], &row["formulasOverridden"]),
        (&json!(20.0), &json!(30.0), &json!({}))
    );

    let written = host
        .update("Line", "l1", json!({"subtotal": 100}))
        .expect("an overridable field takes a caller's write");
    assert_eq!(written["subtotal"], json!(100));
    let row = host.get("Line", "l1").expect("the row");
    assert_eq!(row["formulasOverridden"]["subtotal"]["by"], "admin");
    assert_eq!(row["formulasStale"], json!(["total"]));
    assert_eq!(compute(&mut host), 1);
    let row = host.get("Line", "l1").expect("the row");
    assert_eq!(
        (&row["subtotal"], &row["total"], &row["formulasStale"]),
        (&json!(100), &json!(150.0), &json!([]))
    );
    assert_eq!(kept(&mut host, json!({"subtotal": {"eq": 100}})), ["l1"]);
    // Its inputs move and it does not.
    host.update("Line", "l1", json!({"quantity": 7}))
        .expect("an input");
    assert_eq!(compute(&mut host), 0);
    assert_eq!(host.get("Line", "l1").expect("the row")["subtotal"], 100);
    // total is not marked, and is its function's.
    let refusal = host
        .update("Line", "l1", json!({"total": 1}))
        .expect_err("refused");
    assert_eq!(refusal.code, Code::InvalidInstance, "{}", refusal.message);

    // recompute is the caller's who wrote it: it needs no lines.compute.
    let given_back = host.ok(&Request::Operation {
        type_name: "Line".into(),
        id: "l1".into(),
        use_id: "Formulas".into(),
        operation: "recompute".into(),
        params: json!({"fields": ["subtotal"]}),
        preconditions: serde_json::Map::new(),
        expected_version: None,
    });
    assert_eq!(given_back, json!({"recomputed": ["subtotal"]}));
    let row = host.get("Line", "l1").expect("the row");
    assert_eq!(row["formulasOverridden"], json!({}));
    assert_eq!(row["formulasStale"], json!(["subtotal", "total"]));
    assert_eq!(compute(&mut host), 1);
    let row = host.get("Line", "l1").expect("the row");
    assert_eq!(
        (&row["subtotal"], &row["total"]),
        (&json!(70.0), &json!(105.0))
    );
}

#[test]
fn a_circle_a_required_field_and_a_secret_input_are_refused_at_define() {
    let mut host = Host::new();
    for (fields, expected) in [
        (
            json!({
                "subtotal": {"from": ["total"], "function": "a"},
                "total": {"from": ["subtotal"], "function": "b"}
            }),
            "fields: subtotal reads total reads subtotal: formulas that read one another in a circle have no order to compute in",
        ),
        (
            json!({"label": {"from": ["quantity"], "function": "a"}}),
            "fields: label is required, and a formula's field holds no value until its function is settled",
        ),
        (
            json!({"subtotal": {"from": ["apiKey"], "function": "a"}}),
            "fields: subtotal reads apiKey, which is secret: a secret is in no operation's result",
        ),
    ] {
        let refusal = host.refused(&Request::Define {
            document: line_doc(fields),
        });
        assert_eq!(refusal.code, Code::InvalidSchema, "{expected}");
        assert!(
            refusal.message.contains(expected),
            "expected {expected:?} in {:?}",
            refusal.message
        );
    }
}

/// A field that gives its source (#1314) is defined only on a host that
/// says it runs sources: a host with no evaluator refuses it, and a host
/// with one refuses the sources its evaluator did.
#[test]
fn a_source_is_defined_only_on_a_host_with_an_evaluator() {
    use std::collections::BTreeMap;
    use superschematic_rules_handler::{serve, Context, Handler};

    let mut host = Host::new();
    let mut requests = 0u128;
    let mut next = |now: i64| {
        requests += 1;
        Context::new(
            common::admin(),
            now,
            format!("s{requests}"),
            (0x51 + requests) << 64 | 0x4000_8000_0000_0000,
        )
    };
    let source = "({ quantity, unitPrice }) => quantity * unitPrice";
    let define = Request::Define {
        document: line_doc(json!({
            "subtotal": {"from": ["quantity", "unitPrice"], "source": source}
        })),
    };
    let refusal = host.refused(&define);
    assert_eq!(refusal.code, Code::InvalidSchema);
    assert!(
        refusal.message.contains(
            "type Line: behavior Formulas config: fields: subtotal gives its source, and this host has no evaluator to run one"
        ),
        "{:?}",
        refusal.message
    );

    let context = next(host.now);
    let refused = BTreeMap::from([(
        source.to_owned(),
        "SyntaxError: unexpected token".to_owned(),
    )]);
    let handler = Handler::new(&host.core, &host.declarations).with_formula_sources(&refused);
    let refusal = serve(&handler, &mut host.store, &define, &context).expect_err("refused");
    assert_eq!(refusal.code, Code::InvalidSchema);
    assert!(
        refusal
            .message
            .contains("fields: subtotal's source is refused: SyntaxError: unexpected token"),
        "{:?}",
        refusal.message
    );

    let none = BTreeMap::new();
    let handler = Handler::new(&host.core, &host.declarations).with_formula_sources(&none);
    let context = next(host.now);
    serve(&handler, &mut host.store, &define, &context).expect("defined");
    // The row's pending gives the source to whoever computes it.
    let publish = Request::Publish {
        type_name: "Line".into(),
        discard: false,
        renames: Vec::new(),
    };
    let context = next(host.now);
    serve(&handler, &mut host.store, &publish, &context).expect("published");
    let created = host.ok(&Request::Create {
        type_name: "Line".into(),
        data: common::object(json!({"quantity": 2, "unitPrice": 5, "label": "desk"})),
        params: serde_json::Map::new(),
    });
    let id = created["id"].as_str().expect("an id").to_owned();
    let pending = operation(&mut host, &id, "pending", json!({}));
    assert_eq!(pending["items"][0]["source"], json!(source));
    assert_eq!(pending["items"][0].get("function"), None);
}
