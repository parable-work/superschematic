//! Formulas on the pure core (#1312, #1313), through the core's public API
//! over a host in memory: the declaration's owned and computed fields and
//! its operations; the config held to the file's schemas and to the type,
//! a circle of formulas refused with its path; a new row stale down its
//! chain, read with what each field awaits, and the chain settled in
//! dependency order by one call; a field whose input settles to the value
//! it held left fresh; a value for a field that still awaits another
//! skipped; a basis that moved vetoed; a function that fails, and a value
//! the field's type refuses, settled as errors that fail what reads them; a
//! caller's write of a formula field refused, and one of an overridable
//! field held until recompute (#1319); the permission; the table's
//! stale rows a page at a time, and every row after a revision moved; and
//! the config change.

#[path = "support/soft.rs"]
mod soft;
mod support;
mod tables;

use serde_json::{json, Value};
use soft::Soft;
use superschematic_rules::{Action, Caller, FieldSpec, Outcome, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{core, formulas};
use support::{changed, define, refused, result, rule, shape, undescribed, veto_of};
use tables::Host;

const T0: i64 = 1_772_323_200_000;
const USE: &str = "Formulas";

fn number() -> Value {
    json!({"description": "A number value", "type": ["number", "null"]})
}

// An order line whose subtotal, total and margin functions compute.
fn line(uses: Vec<UseSpec>) -> TypeSpec {
    let mut spec = TypeSpec::new("Line");
    for name in ["quantity", "unitPrice", "taxRate", "cost"] {
        spec = spec.with_field(FieldSpec::new(name, "number"));
    }
    for name in ["subtotal", "total", "margin"] {
        spec = spec.with_field(FieldSpec::new(name, "number").with_schema(number()));
    }
    for entry in uses {
        spec = spec.with(entry);
    }
    spec
}

// margin reads total, which reads subtotal, and the config lists them the
// other way round.
fn config() -> Value {
    json!({
        "permission": "lines.compute",
        "fields": {
            "margin": {"from": ["total", "cost"], "function": "lines.margin"},
            "total": {"from": ["subtotal", "taxRate"], "function": "lines.total", "revision": "1"},
            "subtotal": {"from": ["quantity", "unitPrice"], "function": "lines.subtotal"}
        }
    })
}

fn formulas_on(config: Value) -> TypeSpec {
    line(vec![UseSpec::on_type(USE, config)])
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn computer() -> Caller {
    Caller::new("computer", ["lines.compute"])
}

fn opened(spec: TypeSpec) -> Host {
    let mut host = Host::new(core(), [spec]);
    changed(host.create(
        "Line",
        &alice(),
        T0,
        "l1",
        json!({"quantity": 2, "unitPrice": 5, "taxRate": 0.5, "cost": 4}),
    ));
    host
}

fn read(host: &Host, key: &str) -> Value {
    Value::Object(host.read_fields_at("Line", key, USE, T0))
}

fn invoke(host: &mut Host, who: &Caller, key: &str, name: &str, params: Value) -> Outcome {
    host.invoke("Line", who, T0 + 10, key, USE, name, params)
}

fn pending(host: &mut Host, key: &str) -> Value {
    result(invoke(host, &computer(), key, "pending", json!({})))
}

fn settle(host: &mut Host, key: &str, params: Value) -> Value {
    result(invoke(host, &computer(), key, "settle", params))
}

fn stale_rows(host: &mut Host, params: Value) -> Value {
    result(host.run(
        "Line",
        &computer(),
        T0 + 10,
        Action::TableOperation {
            use_id: USE.into(),
            operation: "staleFormulas".into(),
            params,
        },
    ))
}

fn fields_of(listed: &Value) -> Vec<String> {
    listed["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| item["field"].as_str().expect("a field").to_owned())
        .collect()
}

// What a host does with a row: it reads what is pending, runs each
// function over its inputs and the values it computed before it, and
// settles all of it with the basis it read.
fn compute(host: &mut Host, key: &str) -> Value {
    let listed = pending(host, key);
    let mut values = serde_json::Map::new();
    for item in listed["items"].as_array().expect("items") {
        let read = |name: &str| -> f64 {
            values
                .get(name)
                .or_else(|| item["inputs"].get(name))
                .and_then(Value::as_f64)
                .unwrap_or(0.0)
        };
        let value = match item["function"].as_str().expect("a function") {
            "lines.subtotal" => read("quantity") * read("unitPrice"),
            "lines.total" => read("subtotal") * (1.0 + read("taxRate")),
            _ => read("total") - read("cost"),
        };
        values.insert(
            item["field"].as_str().expect("a field").to_owned(),
            json!(value),
        );
    }
    settle(
        host,
        key,
        json!({"basis": listed["basis"], "values": values}),
    )
}

#[test]
fn the_declaration_owns_its_state_computes_stale_and_errors_and_names_its_operations() {
    let registered = core();
    let declaration = registered.declaration(formulas::NAME).expect("registered");
    assert!(declaration.is_computed(formulas::STALE));
    assert!(declaration.is_computed(formulas::ERRORS));
    assert!(declaration.is_computed(formulas::OVERRIDDEN));
    for owned in [formulas::SETTLED, formulas::HAS_STALE, formulas::HAS_ERROR] {
        assert!(declaration.has_field(owned), "{owned}");
        assert!(!declaration.is_computed(owned), "{owned}");
    }
    assert_eq!(declaration.operation_names(true), ["staleFormulas"]);
    assert_eq!(
        declaration.operation_names(false),
        ["pending", "settle", "recompute"]
    );
    assert!(declaration.find_operation("settle").expect("it").writes);
    assert!(declaration.find_operation("recompute").expect("it").writes);
    assert!(!declaration.find_operation("pending").expect("it").writes);
    assert!(
        !declaration
            .find_table_operation("staleFormulas")
            .expect("it")
            .writes
    );
}

/// The checks Formulas writes by hand are the declaration's configSchema
/// and paramsSchemas, keyword for keyword.
#[test]
fn the_config_and_parameter_checks_are_the_declarations_schemas() {
    let file: Value = serde_json::from_str(formulas::DECLARATION).expect("it parses");
    // What a where's eq, ne and in compare a field with, and what its gt,
    // gte, lt and lte order it against (#1315).
    let held = json!({"oneOf": [{"type": "string"}, {"type": "number"}, {"type": "boolean"}]});
    let ordered = json!({"oneOf": [{"type": "string"}, {"type": "number"}]});
    let conditions = json!({"additionalProperties": {"oneOf": [{"type": "string"}, {"type": "number"}, {"type": "boolean"},
        {"additionalProperties": false, "minProperties": 1, "properties": {
            "eq": held, "gt": ordered, "gte": ordered,
            "in": {"items": held, "maxItems": 64, "type": "array"},
            "isNull": {"type": "boolean"},
            "lt": ordered, "lte": ordered, "ne": held},
            "type": "object"}]},
        "maxProperties": 8, "minProperties": 1, "type": "object"});
    let named = json!({"pattern": "^[A-Za-z_][A-Za-z0-9_]{0,63}$"});
    assert_eq!(
        undescribed(&file["configSchema"]),
        json!({"additionalProperties": false, "properties": {
            "before": {"additionalProperties": {"minLength": 1, "type": "string"},
                "maxProperties": 4, "propertyNames": named, "type": "object"},
            "lookups": {"additionalProperties": {"additionalProperties": false, "properties": {
                "key": {"additionalProperties": {"minLength": 1, "type": "string"}, "maxProperties": 8, "minProperties": 1, "type": "object"},
                "schema": {"pattern": "^[A-Za-z][A-Za-z0-9_-]{0,127}$", "type": "string"}},
                "required": ["schema", "key"], "type": "object"},
                "maxProperties": 16, "propertyNames": named, "type": "object"},
            "fields": {"additionalProperties": {"additionalProperties": false, "properties": {
                "from": {"items": {"minLength": 1, "type": "string"}, "maxItems": 16, "minItems": 1, "type": "array", "uniqueItems": true},
                "function": {"maxLength": 200, "minLength": 1, "type": "string"},
                "overridable": {"type": "boolean"},
                "revision": {"maxLength": 64, "minLength": 1, "type": "string"},
                "source": {"maxLength": 8192, "minLength": 1, "type": "string"}},
                "required": ["from"], "type": "object"},
                "maxProperties": 64, "minProperties": 1, "propertyNames": {"maxLength": 64, "minLength": 1}, "type": "object"},
            "permission": {"minLength": 1, "type": "string"},
            "sets": {"additionalProperties": {"additionalProperties": false, "properties": {
                "field": {"minLength": 1, "type": "string"},
                "fields": {"items": {"minLength": 1, "type": "string"}, "maxItems": 16, "minItems": 1, "type": "array", "uniqueItems": true},
                "fold": {"enum": ["count", "sum", "min", "max"]},
                "link": {"minLength": 1, "type": "string"},
                "schema": {"pattern": "^[A-Za-z][A-Za-z0-9_-]{0,127}$", "type": "string"},
                "or": {"items": conditions, "maxItems": 8, "minItems": 1, "type": "array"},
                "where": conditions},
                "required": ["schema", "link"], "type": "object"},
                "maxProperties": 16, "propertyNames": {"pattern": "^[A-Za-z_][A-Za-z0-9_]{0,63}$"}, "type": "object"}},
            "required": ["fields", "permission"], "type": "object"})
    );
    assert_eq!(
        file["references"],
        json!([{"path": "sets.*", "kind": "listen"}])
    );
    let params = |name: &str| -> Value {
        file["operations"]
            .as_array()
            .expect("operations")
            .iter()
            .find(|operation| operation["name"] == name)
            .map(|operation| undescribed(&operation["paramsSchema"]))
            .expect("the operation")
    };
    assert_eq!(
        params("pending"),
        json!({"additionalProperties": false, "type": "object"})
    );
    assert_eq!(
        params("settle"),
        json!({"additionalProperties": false, "properties": {
            "basis": {"minLength": 1, "type": "string"},
            "errors": {"additionalProperties": {"additionalProperties": false, "properties": {
                "class": {"maxLength": 64, "type": "string"},
                "message": {"maxLength": 2000, "minLength": 1, "type": "string"}},
                "required": ["message"], "type": "object"}, "maxProperties": 64, "type": "object"},
            "values": {"additionalProperties": {}, "maxProperties": 64, "type": "object"}},
            "required": ["basis"], "type": "object"})
    );
    assert_eq!(
        params("staleFormulas"),
        json!({"additionalProperties": false, "properties": {
            "all": {"type": "boolean"},
            "cursor": {"type": "string"},
            "limit": {"maximum": 100, "minimum": 1, "type": "integer"}},
            "type": "object"})
    );

    let core = core();
    assert_eq!(
        shape(&core, &formulas_on(json!({"fields": {}, "keep": 1}))),
        [
            "/config: unknown key \"keep\"",
            "/config: must have required property 'permission'",
            "/config/fields: must NOT have fewer than 1 properties"
        ]
    );
    assert_eq!(
        shape(
            &core,
            &formulas_on(
                json!({"permission": "p", "fields": {"subtotal": {"from": ["quantity", "quantity"], "function": "", "x": 1}}})
            )
        ),
        [
            "/config/fields/subtotal: unknown key \"x\"",
            "/config/fields/subtotal/from: must NOT have duplicate items (items ## 1 and 0 are identical)",
            "/config/fields/subtotal/function: must NOT have fewer than 1 characters"
        ]
    );
    let mut host = opened(formulas_on(config()));
    let invalid = refused(invoke(
        &mut host,
        &computer(),
        "l1",
        "settle",
        json!({"values": {"subtotal": 1, "weight": 2}, "errors": {"subtotal": {"message": "no"}}, "basis": "b"}),
    ));
    assert_eq!(
        invalid["details"]["issues"],
        json!([
            {"path": "/values/subtotal", "message": "holds a value or an error, and not both"},
            {"path": "/values/weight", "message": "is no formula field of Line"}
        ])
    );
}

/// The config is held to the type: own fields, no field that reads itself,
/// none Constants keeps, none another behavior anchors, and no circle.
#[test]
fn the_config_is_held_to_the_types_own_fields_and_a_circle_is_refused_with_its_path() {
    let core = core();
    let entry = |name: &str, from: Value| {
        formulas_on(json!({"permission": "p", "fields": {name: {"from": from, "function": "f"}}}))
    };
    assert_eq!(
        rule(&core, &entry("weight", json!(["quantity"])), USE),
        "fields: Line has no field weight"
    );
    assert_eq!(
        rule(&core, &entry("subtotal", json!(["subtotal"])), USE),
        "fields: subtotal reads itself"
    );
    assert_eq!(
        rule(&core, &entry("subtotal", json!(["weight"])), USE),
        "fields: subtotal reads weight, which Line does not have"
    );
    let kept = line(vec![
        UseSpec::on_type("Constants", json!({"fields": ["subtotal"]})),
        UseSpec::on_type(
            USE,
            json!({"permission": "p", "fields": {"subtotal": {"from": ["quantity"], "function": "f"}}}),
        ),
    ]);
    assert_eq!(
        rule(&core, &kept, USE),
        "fields: subtotal is a field Constants keeps, which no function may write after the create"
    );
    let circle = formulas_on(json!({"permission": "p", "fields": {
        "subtotal": {"from": ["margin", "quantity"], "function": "a"},
        "total": {"from": ["subtotal"], "function": "b"},
        "margin": {"from": ["total"], "function": "c"}}}));
    assert_eq!(
        rule(&core, &circle, USE),
        "fields: subtotal reads margin reads total reads subtotal: formulas that read one another in a circle have no order to compute in"
    );
    assert!(define(&core, &formulas_on(config())).is_ok());
}

/// A new row is stale down its chain. pending lists the fields each after
/// the fields it reads, with what each awaits; one settle takes the whole
/// chain in that order, and the values land as own fields.
#[test]
fn a_new_rows_chain_is_listed_in_dependency_order_and_settled_by_one_call() {
    let mut host = opened(formulas_on(config()));
    assert_eq!(host.owned("Line", "l1", USE, "hasStale"), json!(true));
    assert_eq!(host.owned("Line", "l1", USE, "hasError"), json!(false));
    assert_eq!(
        read(&host, "l1"),
        json!({"stale": ["subtotal", "total", "margin"], "errors": {}, "overridden": {}})
    );
    let listed = pending(&mut host, "l1");
    assert_eq!(
        listed["items"],
        json!([
            {"field": "subtotal", "function": "lines.subtotal", "inputs": {"quantity": 2, "unitPrice": 5},
             "awaits": [], "failed": [], "output": number()},
            {"field": "total", "function": "lines.total", "revision": "1", "inputs": {"taxRate": 0.5},
             "awaits": ["subtotal"], "failed": [], "output": number()},
            {"field": "margin", "function": "lines.margin", "inputs": {"cost": 4},
             "awaits": ["total"], "failed": [], "output": number()}
        ])
    );
    assert_eq!(listed["basis"].as_str().map(str::len), Some(64));

    let settled = compute(&mut host, "l1");
    assert_eq!(
        settled,
        json!({"settled": ["subtotal", "total", "margin"], "failed": [], "skipped": [], "stale": []})
    );
    let row = host.row("Line", "l1");
    assert_eq!(row.own["subtotal"], json!(10.0));
    assert_eq!(row.own["total"], json!(15.0));
    assert_eq!(row.own["margin"], json!(11.0));
    assert_eq!(host.owned("Line", "l1", USE, "hasStale"), json!(false));
    assert_eq!(
        read(&host, "l1"),
        json!({"stale": [], "errors": {}, "overridden": {}})
    );
    assert_eq!(
        host.owned("Line", "l1", USE, "settled")["total"]["at"],
        json!(T0 + 10)
    );
    assert_eq!(
        pending(&mut host, "l1")["items"],
        json!([]),
        "nothing is pending"
    );
    // The same values again, by a second host that read the same basis:
    // every field is fresh and nothing is written.
    let again = settle(
        &mut host,
        "l1",
        json!({"basis": listed["basis"], "values": {"subtotal": 10, "total": 15, "margin": 11}}),
    );
    assert_eq!(again["settled"], json!([]));
    assert_eq!(
        again["skipped"],
        json!([
            {"field": "subtotal", "reason": "fresh"},
            {"field": "total", "reason": "fresh"},
            {"field": "margin", "reason": "fresh"}
        ])
    );
}

/// A moved input makes its field and every field that reads it stale, in
/// the write's own command; an input no formula above reads leaves them.
#[test]
fn a_moved_input_makes_its_field_and_what_reads_it_stale_in_the_same_write() {
    let mut host = opened(formulas_on(config()));
    compute(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"cost": 6})));
    assert_eq!(read(&host, "l1")["stale"], json!(["margin"]));
    assert_eq!(host.owned("Line", "l1", USE, "hasStale"), json!(true));
    changed(host.update("Line", &alice(), T0 + 21, "l1", json!({"quantity": 3})));
    assert_eq!(
        read(&host, "l1")["stale"],
        json!(["subtotal", "total", "margin"])
    );
    assert_eq!(
        compute(&mut host, "l1")["settled"],
        json!(["subtotal", "total", "margin"])
    );
    let row = host.row("Line", "l1");
    assert_eq!(row.own["subtotal"], json!(15.0));
    assert_eq!(row.own["total"], json!(22.5));
    assert_eq!(row.own["margin"], json!(16.5));
}

/// The recalculation stops where a value did not move: 2 x 5 and 5 x 2 are
/// one subtotal, so once it settles, total and margin, which awaited it,
/// are fresh without a value given for them.
#[test]
fn a_field_whose_input_settles_to_the_value_it_held_stays_fresh() {
    let mut host = opened(formulas_on(config()));
    compute(&mut host, "l1");
    changed(host.update(
        "Line",
        &alice(),
        T0 + 20,
        "l1",
        json!({"quantity": 5, "unitPrice": 2}),
    ));
    let listed = pending(&mut host, "l1");
    assert_eq!(fields_of(&listed), ["subtotal", "total", "margin"]);
    let settled = settle(
        &mut host,
        "l1",
        json!({"basis": listed["basis"], "values": {"subtotal": 10}}),
    );
    assert_eq!(
        settled,
        json!({"settled": ["subtotal"], "failed": [], "skipped": [], "stale": []})
    );
    assert_eq!(read(&host, "l1")["stale"], json!([]));
    assert_eq!(host.owned("Line", "l1", USE, "hasStale"), json!(false));
}

/// A value for a field that still awaits another is skipped, and the
/// fields no value came for stay stale; a later call finishes the chain.
#[test]
fn a_value_for_a_field_that_awaits_another_is_skipped() {
    let mut host = opened(formulas_on(config()));
    let listed = pending(&mut host, "l1");
    let early = settle(
        &mut host,
        "l1",
        json!({"basis": listed["basis"], "values": {"total": 15}}),
    );
    assert_eq!(
        early,
        json!({"settled": [], "failed": [], "stale": ["subtotal", "total", "margin"],
               "skipped": [{"field": "total", "reason": "awaits", "awaits": ["subtotal"]}]})
    );
    assert!(!host.row("Line", "l1").own.contains_key("total"));
    let first = settle(
        &mut host,
        "l1",
        json!({"basis": listed["basis"], "values": {"subtotal": 10}}),
    );
    assert_eq!(first["settled"], json!(["subtotal"]));
    assert_eq!(first["stale"], json!(["total", "margin"]));
    // A formula's own value is no part of the basis: the one read before
    // subtotal settled still stands.
    let next = pending(&mut host, "l1");
    assert_eq!(next["basis"], listed["basis"]);
    assert_eq!(
        next["items"][0],
        json!({"field": "total", "function": "lines.total", "revision": "1",
               "inputs": {"subtotal": 10, "taxRate": 0.5}, "awaits": [], "failed": [], "output": number()})
    );
    assert_eq!(
        compute(&mut host, "l1")["settled"],
        json!(["total", "margin"])
    );
}

/// A settle presents the basis it read: once an input moved, the values
/// were computed from what the row no longer holds, and the call is vetoed.
#[test]
fn a_settle_whose_basis_moved_is_vetoed() {
    let mut host = opened(formulas_on(config()));
    let listed = pending(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 5, "l1", json!({"quantity": 3})));
    let outcome = invoke(
        &mut host,
        &computer(),
        "l1",
        "settle",
        json!({"basis": listed["basis"], "values": {"subtotal": 10}}),
    );
    let (code, _) = veto_of(outcome);
    assert_eq!(code, "moved");
    assert!(!host.row("Line", "l1").own.contains_key("subtotal"));
}

/// A function that fails settles its field with no value and its error,
/// and every field that reads it fails with it, whatever was given for it.
/// The same inputs are not asked for again; a moved input is.
#[test]
fn a_failed_function_settles_as_an_error_that_fails_what_reads_it() {
    let mut host = opened(formulas_on(config()));
    compute(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"quantity": 0})));
    let listed = pending(&mut host, "l1");
    let settled = settle(
        &mut host,
        "l1",
        json!({"basis": listed["basis"],
               "errors": {"subtotal": {"class": "TypeError", "message": "quantity must be positive"}},
               "values": {"total": 99}}),
    );
    assert_eq!(
        settled,
        json!({"settled": [], "failed": ["subtotal", "total", "margin"], "skipped": [], "stale": []})
    );
    let row = host.row("Line", "l1");
    for name in ["subtotal", "total", "margin"] {
        assert!(row.own.get(name).is_none_or(Value::is_null), "{name}");
    }
    assert_eq!(host.owned("Line", "l1", USE, "hasError"), json!(true));
    assert_eq!(host.owned("Line", "l1", USE, "hasStale"), json!(false));
    assert_eq!(
        read(&host, "l1"),
        json!({"stale": [], "errors": {
            "subtotal": {"class": "TypeError", "message": "quantity must be positive"},
            "total": {"class": "input", "message": "subtotal, which it reads, failed", "input": "subtotal"},
            "margin": {"class": "input", "message": "total, which it reads, failed", "input": "total"}}, "overridden": {}})
    );

    changed(host.update("Line", &alice(), T0 + 30, "l1", json!({"quantity": 4})));
    let again = pending(&mut host, "l1");
    assert_eq!(fields_of(&again), ["subtotal", "total", "margin"]);
    assert_eq!(
        compute(&mut host, "l1")["settled"],
        json!(["subtotal", "total", "margin"])
    );
    assert_eq!(
        read(&host, "l1"),
        json!({"stale": [], "errors": {}, "overridden": {}})
    );
    assert_eq!(host.owned("Line", "l1", USE, "hasError"), json!(false));
    assert_eq!(host.row("Line", "l1").own["subtotal"], json!(20.0));
}

/// A value the field's type refuses settles as an error of class invalid.
#[test]
fn a_value_the_fields_type_refuses_settles_as_an_error() {
    let mut host = opened(formulas_on(config()));
    let listed = pending(&mut host, "l1");
    let settled = settle(
        &mut host,
        "l1",
        json!({"basis": listed["basis"], "values": {"subtotal": "ten"}}),
    );
    assert_eq!(
        settled["failed"],
        json!(["subtotal", "total", "margin"]),
        "{settled}"
    );
    assert_eq!(
        read(&host, "l1")["errors"]["subtotal"],
        json!({"class": "invalid", "message": "expected a number"})
    );
}

/// A date-time a function gives is held as its host holds one (#1314):
/// whole epoch milliseconds in a generated server, its ISO text in runtime
/// mode, so that what reads the field is settled under what the row reads
/// back as. One no row can hold fails its field, and not the write.
#[test]
fn a_date_time_is_settled_as_its_host_holds_one() {
    let spec = |kind: &str| {
        let field = |name: &str| FieldSpec::date_time(name, "Temporal.DateTime");
        TypeSpec::new("Line")
            .with_field(field("sentAt"))
            .with_field(field("dueAt").with_schema(json!({"type": [kind, "null"]})))
            .with_field(field("remindAt").with_schema(json!({"type": [kind, "null"]})))
            .with(UseSpec::on_type(
                USE,
                json!({"permission": "lines.compute", "fields": {
                    "dueAt": {"from": ["sentAt"], "function": "lines.due"},
                    "remindAt": {"from": ["dueAt"], "function": "lines.remind"}
                }}),
            ))
    };
    let settled = |kind: &str, sent: Value, due: Value, remind: Value| {
        let mut host = Host::new(core(), [spec(kind)]);
        changed(host.create("Line", &alice(), T0, "l1", json!({"sentAt": sent})));
        let listed = pending(&mut host, "l1");
        let answer = settle(
            &mut host,
            "l1",
            json!({"basis": listed["basis"], "values": {"dueAt": due, "remindAt": remind}}),
        );
        let row = Value::Object(host.row("Line", "l1").own.clone());
        assert_eq!(read(&host, "l1")["stale"], json!([]), "{kind}: {row}");
        (answer, row, read(&host, "l1")["errors"].clone())
    };

    let (answer, row, _) = settled(
        "number",
        json!(T0),
        json!(T0 as f64 + 1.75),
        json!(253_402_300_799_999_i64),
    );
    assert_eq!(answer["settled"], json!(["dueAt", "remindAt"]), "{answer}");
    assert_eq!(row["dueAt"], json!(T0 + 1), "{row}");
    assert_eq!(row["remindAt"], json!(253_402_300_799_999_i64), "{row}");

    let (answer, row, _) = settled(
        "string",
        json!("2026-03-01T00:00:00.000Z"),
        json!("2026-03-08"),
        json!("2026-03-08T09:30:00+01:00"),
    );
    assert_eq!(answer["settled"], json!(["dueAt", "remindAt"]), "{answer}");
    assert_eq!(row["dueAt"], json!("2026-03-08T00:00:00.000Z"), "{row}");
    assert_eq!(row["remindAt"], json!("2026-03-08T08:30:00.000Z"), "{row}");

    for (kind, sent, due) in [
        ("number", json!(T0), json!(253_402_300_800_000_i64)),
        ("number", json!(T0), json!(-1e300)),
        ("string", json!("2026-03-01T00:00:00.000Z"), json!("soon")),
        (
            "string",
            json!("2026-03-01T00:00:00.000Z"),
            json!("+010000-01-01"),
        ),
    ] {
        let (answer, row, errors) = settled(kind, sent.clone(), due.clone(), sent);
        assert_eq!(answer["failed"], json!(["dueAt", "remindAt"]), "{answer}");
        assert_eq!(row.get("dueAt"), None, "{row}");
        assert_eq!(
            errors["dueAt"],
            json!({"class": "invalid", "message": "expected a date-time of a year from 1 to 9999"}),
            "{due}"
        );
    }
}

/// A formula field is its function's: a create that gives one a value and
/// an update that would change one are refused at the field.
#[test]
fn a_callers_write_of_a_formula_field_is_refused() {
    let mut host = opened(formulas_on(config()));
    compute(&mut host, "l1");
    let update = refused(host.update(
        "Line",
        &alice(),
        T0 + 20,
        "l1",
        json!({"total": 1, "cost": 5}),
    ));
    assert_eq!(update["code"], json!("invalid_instance"), "{update}");
    assert_eq!(
        update["details"]["issues"],
        json!([{"path": "total", "rule": "formula",
                "message": "total is computed by the function lines.total: only Formulas' settle writes it"}])
    );
    assert_eq!(host.row("Line", "l1").own["cost"], json!(4));
    // A patch that names the value the field holds changes nothing of it.
    changed(host.update(
        "Line",
        &alice(),
        T0 + 21,
        "l1",
        json!({"total": 15.0, "cost": 5}),
    ));
    let create = refused(host.create(
        "Line",
        &alice(),
        T0,
        "l2",
        json!({"quantity": 1, "unitPrice": 1, "subtotal": 1}),
    ));
    assert_eq!(create["details"]["issues"][0]["path"], json!("subtotal"));
}

/// Reading what is pending and settling need the config's permission.
#[test]
fn the_operations_need_the_configs_permission() {
    let mut host = opened(formulas_on(config()));
    let read = refused(invoke(&mut host, &alice(), "l1", "pending", json!({})));
    assert_eq!(read["code"], json!("forbidden"), "{read}");
    let write = refused(invoke(
        &mut host,
        &alice(),
        "l1",
        "settle",
        json!({"basis": "b"}),
    ));
    assert_eq!(write["code"], json!("forbidden"), "{write}");
    let table = refused(host.run(
        "Line",
        &alice(),
        T0,
        Action::TableOperation {
            use_id: USE.into(),
            operation: "staleFormulas".into(),
            params: json!({}),
        },
    ));
    assert_eq!(table["code"], json!("forbidden"), "{table}");
}

/// staleFormulas lists the rows flagged stale, in key order, a page at a
/// time, each as pending answers it.
#[test]
fn the_tables_stale_rows_are_listed_a_page_at_a_time() {
    let mut host = opened(formulas_on(config()));
    for key in ["l2", "l3"] {
        changed(host.create(
            "Line",
            &alice(),
            T0,
            key,
            json!({"quantity": 1, "unitPrice": 3, "taxRate": 0, "cost": 1}),
        ));
    }
    compute(&mut host, "l2");
    let first = stale_rows(&mut host, json!({"limit": 1}));
    assert_eq!(first["items"].as_array().map(Vec::len), Some(1));
    assert_eq!(first["items"][0]["id"], json!("l1"));
    assert_eq!(
        first["items"][0]["basis"],
        pending(&mut host, "l1")["basis"]
    );
    assert_eq!(
        first["items"][0]["items"],
        pending(&mut host, "l1")["items"]
    );
    let next = first["next"].as_str().expect("a cursor").to_owned();
    let second = stale_rows(&mut host, json!({"limit": 1, "cursor": next}));
    assert_eq!(second["items"][0]["id"], json!("l3"));
    assert_eq!(second["next"], Value::Null);
    let cursor = refused(host.run(
        "Line",
        &computer(),
        T0,
        Action::TableOperation {
            use_id: USE.into(),
            operation: "staleFormulas".into(),
            params: json!({"cursor": "bm90IGEgY3Vyc29y"}),
        },
    ));
    assert_eq!(
        cursor["details"]["issues"],
        json!([{"path": "/cursor", "message": "is not a cursor this operation returned"}])
    );
}

/// A revision that moved makes every row's field stale at its next read,
/// though no write flagged the row: staleFormulas with all reads every row.
#[test]
fn a_moved_revision_makes_every_row_stale_and_all_finds_them() {
    let mut host = opened(formulas_on(config()));
    compute(&mut host, "l1");
    assert_eq!(stale_rows(&mut host, json!({}))["items"], json!([]));
    let mut revised = config();
    revised["fields"]["total"]["revision"] = json!("2");
    host.tables
        .specs
        .insert("Line".into(), formulas_on(revised));
    assert_eq!(read(&host, "l1")["stale"], json!(["total", "margin"]));
    assert_eq!(
        stale_rows(&mut host, json!({}))["items"],
        json!([]),
        "no write flagged the row"
    );
    let every = stale_rows(&mut host, json!({"all": true}));
    assert_eq!(every["items"][0]["id"], json!("l1"));
    assert_eq!(fields_of(&every["items"][0]), ["total", "margin"]);
    // The function is the same, so total settles to the value it held and
    // margin is fresh.
    let settled = compute(&mut host, "l1");
    assert_eq!(settled["settled"], json!(["total"]));
    assert_eq!(settled["stale"], json!([]));
    assert_eq!(
        stale_rows(&mut host, json!({"all": true}))["items"],
        json!([])
    );
}

/// Any config may change, and Formulas may join and leave a table with
/// rows: it keeps no sub-table.
#[test]
fn the_config_may_change_and_formulas_may_join_and_leave_a_table_with_rows() {
    let host = opened(formulas_on(config()));
    let mut other = config();
    other["fields"]["total"]["function"] = json!("lines.gross");
    let publish = |from: TypeSpec, to: TypeSpec| {
        let command =
            superschematic_rules::Command::new(alice(), T0, Action::Publish { from: Some(from) });
        let mut tables = tables::Tables::default();
        tables.rows = host.tables.rows.clone();
        host.core.drive(&to, &command, &mut tables).into_result()
    };
    assert!(publish(formulas_on(config()), formulas_on(other)).is_ok());
    assert!(publish(line(Vec::new()), formulas_on(config())).is_ok());
    assert!(publish(formulas_on(config()), line(Vec::new())).is_ok());
}

// The config with total a field a caller may write over its function.
fn overridable() -> Value {
    let mut config = config();
    config["fields"]["total"]["overridable"] = json!(true);
    config
}

fn recompute(host: &mut Host, key: &str, params: Value) -> Value {
    result(invoke(host, &alice(), key, "recompute", params))
}

/// A value written over an overridable formula holds (#1319): the field
/// records who wrote it and when, is stale no more and is no settle's to
/// write, and the field that reads it is computed from the value written.
#[test]
fn a_value_written_over_an_overridable_formula_holds_and_is_read_as_an_input() {
    let mut host = opened(formulas_on(overridable()));
    compute(&mut host, "l1");
    assert_eq!(read(&host, "l1")["overridden"], json!({}));
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"total": 20})));
    let row = read(&host, "l1");
    assert_eq!(
        row["overridden"],
        json!({"total": {"by": "alice", "at": T0 + 20}})
    );
    // margin read total, which moved: it is stale, and awaits nothing.
    assert_eq!(row["stale"], json!(["margin"]));
    let listed = pending(&mut host, "l1");
    assert_eq!(fields_of(&listed), ["margin"]);
    assert_eq!(listed["items"][0]["inputs"]["total"], json!(20));
    assert_eq!(listed["items"][0]["awaits"], json!([]));
    assert_eq!(compute(&mut host, "l1")["settled"], json!(["margin"]));
    assert_eq!(host.row("Line", "l1").own["margin"], json!(16.0));

    // An input of the overridden field moves: the field does not follow
    // it, and neither does what reads the field.
    changed(host.update("Line", &alice(), T0 + 30, "l1", json!({"taxRate": 0.25})));
    assert_eq!(read(&host, "l1")["stale"], json!([]));
    changed(host.update("Line", &alice(), T0 + 31, "l1", json!({"quantity": 3})));
    assert_eq!(fields_of(&pending(&mut host, "l1")), ["subtotal"]);
    compute(&mut host, "l1");
    let own = host.row("Line", "l1").own.clone();
    assert_eq!(
        (&own["subtotal"], &own["total"], &own["margin"]),
        (&json!(15.0), &json!(20), &json!(16.0))
    );

    // A value a host offers for it is skipped, and the row keeps the
    // person's.
    let basis = pending(&mut host, "l1")["basis"].clone();
    let outcome = invoke(
        &mut host,
        &computer(),
        "l1",
        "settle",
        json!({"basis": basis, "values": {"total": 99}}),
    );
    assert_eq!(
        result(outcome)["skipped"],
        json!([{"field": "total", "reason": "overridden"}])
    );
    assert_eq!(host.row("Line", "l1").own["total"], json!(20));

    // A second write of it is the override's new writer and time.
    let bob = Caller::new("bob", Vec::<String>::new());
    changed(host.update("Line", &bob, T0 + 40, "l1", json!({"total": 21})));
    assert_eq!(
        read(&host, "l1")["overridden"]["total"],
        json!({"by": "bob", "at": T0 + 40})
    );
    // A field the config does not mark is its function's still.
    let update = refused(host.update("Line", &alice(), T0 + 41, "l1", json!({"subtotal": 1})));
    assert_eq!(update["details"]["issues"][0]["rule"], json!("formula"));
}

/// The value written, and that it is a person's, are in the basis: a value
/// computed before the write is not settled after it.
#[test]
fn an_override_moves_the_basis() {
    let mut host = opened(formulas_on(overridable()));
    compute(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"cost": 5})));
    let listed = pending(&mut host, "l1");
    assert_eq!(fields_of(&listed), ["margin"]);
    changed(host.update("Line", &alice(), T0 + 21, "l1", json!({"total": 30})));
    let stale = json!({"basis": listed["basis"], "values": {"margin": 10}});
    let (code, _) = veto_of(invoke(&mut host, &computer(), "l1", "settle", stale));
    assert_eq!(code, "moved");
    // And so is a second value written to it.
    let listed = pending(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 22, "l1", json!({"total": 31})));
    let stale = json!({"basis": listed["basis"], "values": {"margin": 25}});
    let (code, _) = veto_of(invoke(&mut host, &computer(), "l1", "settle", stale));
    assert_eq!(code, "moved");
    assert_eq!(compute(&mut host, "l1")["settled"], json!(["margin"]));
    assert_eq!(host.row("Line", "l1").own["margin"], json!(26.0));
}

/// recompute gives the field back to its function: it is stale again, with
/// what reads it, holds the value written until a settle, and is then its
/// function's value.
#[test]
fn recompute_gives_an_overridden_field_back_to_its_function() {
    let mut host = opened(formulas_on(overridable()));
    compute(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"total": 20})));
    compute(&mut host, "l1");
    // A field that is not overridden is left as it is, and a name that is
    // no formula is refused.
    assert_eq!(
        recompute(&mut host, "l1", json!({"fields": ["margin"]})),
        json!({"recomputed": []})
    );
    let outcome = invoke(
        &mut host,
        &alice(),
        "l1",
        "recompute",
        json!({"fields": ["cost"]}),
    );
    let wrong = refused(outcome);
    assert_eq!(wrong["code"], json!("invalid_argument"), "{wrong}");
    assert_eq!(
        recompute(&mut host, "l1", json!({"fields": ["total"]})),
        json!({"recomputed": ["total"]})
    );
    let row = read(&host, "l1");
    assert_eq!(row["overridden"], json!({}));
    assert_eq!(row["stale"], json!(["total", "margin"]));
    assert_eq!(host.row("Line", "l1").own["total"], json!(20));
    assert_eq!(
        compute(&mut host, "l1")["settled"],
        json!(["total", "margin"])
    );
    let own = host.row("Line", "l1").own.clone();
    assert_eq!(
        (&own["total"], &own["margin"]),
        (&json!(15.0), &json!(11.0))
    );
    // With no field named it gives back every one, and with none
    // overridden it changes nothing.
    assert_eq!(
        recompute(&mut host, "l1", json!({})),
        json!({"recomputed": []})
    );
    changed(host.update("Line", &alice(), T0 + 50, "l1", json!({"total": 1})));
    assert_eq!(
        recompute(&mut host, "l1", json!({})),
        json!({"recomputed": ["total"]})
    );
}

/// A create may give an overridable field its value, and a write of no
/// value over one is an override too: the cell is a person's and empty.
#[test]
fn a_create_and_a_cleared_value_override_too() {
    let mut host = opened(formulas_on(overridable()));
    changed(host.create(
        "Line",
        &alice(),
        T0 + 1,
        "l2",
        json!({"quantity": 1, "unitPrice": 2, "cost": 1, "total": 7}),
    ));
    assert_eq!(
        read(&host, "l2")["overridden"],
        json!({"total": {"by": "alice", "at": T0 + 1}})
    );
    assert_eq!(fields_of(&pending(&mut host, "l2")), ["subtotal", "margin"]);
    compute(&mut host, "l2");
    assert_eq!(host.row("Line", "l2").own["margin"], json!(6.0));
    // A row created with no value of it is its function's.
    assert_eq!(read(&host, "l1")["overridden"], json!({}));
    compute(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"total": null})));
    assert_eq!(
        read(&host, "l1")["overridden"]["total"]["by"],
        json!("alice")
    );
    assert!(host
        .row("Line", "l1")
        .own
        .get("total")
        .is_none_or(Value::is_null));
    assert_eq!(fields_of(&pending(&mut host, "l1")), ["margin"]);
}

/// An override outlasts a config that no longer marks its field: the value
/// stays the person's until recompute, and a new write of the field is
/// refused.
#[test]
fn an_override_outlasts_a_config_that_no_longer_marks_its_field() {
    let mut host = opened(formulas_on(overridable()));
    compute(&mut host, "l1");
    changed(host.update("Line", &alice(), T0 + 20, "l1", json!({"total": 20})));
    compute(&mut host, "l1");
    let mut plain = Host::new(core(), [formulas_on(config())]);
    plain.tables.rows = host.tables.rows.clone();
    assert_eq!(
        read(&plain, "l1")["overridden"]["total"]["by"],
        json!("alice")
    );
    assert_eq!(read(&plain, "l1")["stale"], json!([]));
    let update = refused(plain.update("Line", &alice(), T0 + 30, "l1", json!({"total": 21})));
    assert_eq!(update["details"]["issues"][0]["rule"], json!("formula"));
    assert_eq!(
        recompute(&mut plain, "l1", json!({})),
        json!({"recomputed": ["total"]})
    );
    assert_eq!(read(&plain, "l1")["stale"], json!(["total", "margin"]));
}

/// A restore's patch may not write a formula's field, and what it moved of
/// its inputs makes the fields read from them stale (#1360).
#[test]
fn a_restores_patch_is_an_update_to_the_formulas() {
    let mut host = Soft::new(core(), [formulas_on(config())]);
    let own = json!({"quantity": 2, "unitPrice": 5, "taxRate": 0.5, "cost": 4});
    host.create("Line", &alice(), T0, "l1", own).unwrap();
    host.delete("Line", &alice(), T0, "l1").unwrap();
    assert!(host
        .restore("Line", &alice(), T0, "l1", json!({"total": 1}))
        .is_err());
    host.restore("Line", &alice(), T0, "l1", json!({"quantity": 3}))
        .unwrap();
    let pending = host
        .call("Line", &computer(), T0, "l1", "Formulas.pending", json!({}))
        .unwrap();
    assert_eq!(fields_of(&pending), ["subtotal", "total", "margin"]);
    assert_eq!(pending["items"][0]["inputs"]["quantity"], 3);
}
