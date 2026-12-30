//! Formulas' inputs beyond the row (#1315), through the core's public API
//! over a host in memory: a field of a row a path of to-one relations
//! reaches, and a set, the rows of another table that point at the row,
//! folded to one number or handed as the fields it names of each. A row's
//! pending gives each by the name `from` reads it by; a write of a linked
//! row or of a row of a set makes the fields that read it stale at the next
//! read; a write of a set's row, heard, flags the row it points at; a
//! settle with a basis read before such a write is vetoed; staleFormulas
//! reads every row for a config with a path; and a set past its bound
//! settles the fields that read it with an error.

mod support;
mod tables;

use serde_json::{json, Value};
use superschematic_rules::{
    Action, Caller, FieldSpec, Listen, Outcome, RowChange, TypeSpec, UseSpec, WriteKind,
};
use superschematic_rules_behaviors::{core, formulas};
use support::{changed, define, result, rule, shape, veto_of};
use tables::Host;

const T0: i64 = 1_772_323_200_000;
const USE: &str = "Formulas";

fn nullable(kind: &str) -> Value {
    json!({"type": [kind, "null"]})
}

fn account() -> TypeSpec {
    TypeSpec::new("Account").with_field(FieldSpec::new("rate", "number"))
}

fn customer() -> TypeSpec {
    TypeSpec::new("Customer")
        .with_field(FieldSpec::new("tier", "string"))
        .with_field(FieldSpec::relation(
            "accountId",
            "string",
            "account",
            "Account",
        ))
}

fn line() -> TypeSpec {
    TypeSpec::new("Line")
        .with_field(FieldSpec::relation("orderId", "string", "order", "Order"))
        .with_field(FieldSpec::new("kind", "string"))
        .with_field(FieldSpec::new("amount", "number"))
        .with_field(FieldSpec::new("quantity", "number"))
        .with_field(FieldSpec::new("note", "string"))
        .with_field(FieldSpec::new("billable", "boolean"))
        .with_field(FieldSpec::new("label", "string"))
}

// An order whose total reads the sum of its lines' amounts, its own
// shipping and its customer's tier; whose units reads its goods lines as
// rows; whose rate reads its customer's account's rate; and whose span
// reads the least and the greatest amount.
fn config() -> Value {
    json!({
        "permission": "orders.compute",
        "sets": {
            "amounts": {"schema": "Line", "link": "order", "fold": "sum", "field": "amount"},
            "goods": {
                "schema": "Line", "link": "order",
                "where": {"kind": "goods"}, "fields": ["amount", "quantity"]
            },
            "lines": {"schema": "Line", "link": "order", "fold": "count"},
            "least": {"schema": "Line", "link": "order", "fold": "min", "field": "amount"},
            "most": {"schema": "Line", "link": "order", "fold": "max", "field": "amount"}
        },
        "fields": {
            "total": {"from": ["amounts", "shipping", "customer.tier"], "function": "orders.total"},
            "units": {"from": ["goods", "lines"], "function": "orders.units"},
            "rate": {"from": ["customer.account.rate"], "function": "orders.rate"},
            "span": {"from": ["least", "most"], "function": "orders.span"}
        }
    })
}

fn order(config: Value) -> TypeSpec {
    let mut spec = TypeSpec::new("Order")
        .with_field(FieldSpec::relation(
            "customerId",
            "string",
            "customer",
            "Customer",
        ))
        .with_field(FieldSpec::new("shipping", "number"));
    for name in ["total", "units", "rate", "span"] {
        spec = spec.with_field(FieldSpec::new(name, "number").with_schema(nullable("number")));
    }
    spec.with(UseSpec::on_type(USE, config))
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn computer() -> Caller {
    Caller::new("computer", ["orders.compute"])
}

// An order of a gold customer with three lines: two of goods, one a fee.
fn opened() -> Host {
    let mut host = Host::new(core(), [account(), customer(), line(), order(config())]);
    changed(host.create("Account", &alice(), T0, "a1", json!({"rate": 0.2})));
    changed(host.create(
        "Customer",
        &alice(),
        T0,
        "c1",
        json!({"tier": "gold", "accountId": "a1"}),
    ));
    changed(host.create(
        "Order",
        &alice(),
        T0,
        "o1",
        json!({"customerId": "c1", "shipping": 5}),
    ));
    for (key, kind, amount, quantity) in [
        ("l1", "goods", 10, 1),
        ("l2", "goods", 20, 3),
        ("l3", "fee", 2, 1),
    ] {
        add_line(&mut host, key, "o1", kind, amount, quantity);
    }
    host
}

fn add_line(host: &mut Host, key: &str, order: &str, kind: &str, amount: i64, quantity: i64) {
    changed(host.create(
        "Line",
        &alice(),
        T0,
        key,
        json!({"orderId": order, "kind": kind, "amount": amount, "quantity": quantity}),
    ));
}

fn invoke(host: &mut Host, key: &str, name: &str, params: Value) -> Outcome {
    host.invoke("Order", &computer(), T0 + 10, key, USE, name, params)
}

fn pending(host: &mut Host, key: &str) -> Value {
    result(invoke(host, key, "pending", json!({})))
}

fn item<'a>(listed: &'a Value, field: &str) -> &'a Value {
    listed["items"]
        .as_array()
        .expect("items")
        .iter()
        .find(|item| item["field"] == field)
        .unwrap_or_else(|| panic!("{field} is not pending"))
}

fn fields_of(listed: &Value) -> Vec<String> {
    listed["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| item["field"].as_str().expect("a field").to_owned())
        .collect()
}

// Settles every pending field of an order with a number.
fn settle_all(host: &mut Host, key: &str) -> Value {
    let listed = pending(host, key);
    let values: serde_json::Map<String, Value> = fields_of(&listed)
        .into_iter()
        .map(|field| (field, json!(1)))
        .collect();
    result(invoke(
        host,
        key,
        "settle",
        json!({"basis": listed["basis"], "values": values}),
    ))
}

// What a read of the order shows as stale, which reads beyond the row.
fn stale_at_read(host: &mut Host, key: &str) -> Value {
    let read = changed(host.run("Order", &alice(), T0 + 20, Action::Read { key: key.into() }));
    read.result[USE][formulas::STALE].clone()
}

fn has_stale(host: &Host, key: &str) -> Value {
    host.owned("Order", key, USE, formulas::HAS_STALE)
}

// The change queue's message of a line's write, which the order hears.
fn heard(
    host: &mut Host,
    key: &str,
    write: WriteKind,
    before: Option<Value>,
    after: Option<Value>,
) {
    let image = |own: Value| serde_json::from_value(json!({"own": own})).expect("an image");
    let outcome = host.run(
        "Line",
        &alice(),
        T0 + 30,
        Action::Change {
            key: key.into(),
            change: RowChange {
                write,
                at: T0 + 30,
                before: before.map(image),
                after: after.map(image),
                resume: None,
            },
        },
    );
    changed(outcome);
}

fn line_image(order: &str, kind: &str, amount: i64, quantity: i64) -> Value {
    json!({"orderId": order, "kind": kind, "amount": amount, "quantity": quantity})
}

/// A row's pending gives each input by the name from reads it by: an own
/// field, a path's field, a folded set's number and a set's rows in key
/// order with the fields it names, those that hold what its where gives.
#[test]
fn pending_gives_what_lies_beyond_the_row() {
    let mut host = opened();
    let listed = pending(&mut host, "o1");
    assert_eq!(fields_of(&listed), ["total", "units", "rate", "span"]);
    assert_eq!(
        item(&listed, "total")["inputs"],
        json!({"amounts": 32, "shipping": 5, "customer.tier": "gold"})
    );
    assert_eq!(
        item(&listed, "units")["inputs"],
        json!({
            "goods": [{"amount": 10, "quantity": 1}, {"amount": 20, "quantity": 3}],
            "lines": 3
        })
    );
    assert_eq!(
        item(&listed, "rate")["inputs"],
        json!({"customer.account.rate": 0.2})
    );
    assert_eq!(
        item(&listed, "span")["inputs"],
        json!({"least": 2, "most": 20})
    );
    // An order with no line and no customer: a count and a sum of none are
    // 0, a least and a greatest of none hold no value, and neither does a
    // path whose key is not held.
    changed(host.create("Order", &alice(), T0, "o2", json!({"shipping": 1})));
    let empty = pending(&mut host, "o2");
    assert_eq!(
        item(&empty, "total")["inputs"],
        json!({"amounts": 0, "shipping": 1})
    );
    assert_eq!(
        item(&empty, "units")["inputs"],
        json!({"goods": [], "lines": 0})
    );
    assert_eq!(item(&empty, "rate")["inputs"], json!({}));
    assert_eq!(item(&empty, "span")["inputs"], json!({}));
}

/// An object or a list reaches a function as one from every row an input is
/// read of, whether the store's adapter gives it or, where the store has no
/// type for it, its JSON text (#1314): what is listed and the hash it is
/// settled under are the value's in both. A text is decoded only where the
/// type says no value is one, and only where it is an object's or a list's.
#[test]
fn an_object_or_a_list_a_store_holds_as_text_is_read_as_one() {
    let order = |field: fn(&str) -> FieldSpec| {
        let mut spec = TypeSpec::new("Order")
            .with_field(FieldSpec::relation("hotelId", "string", "hotel", "Hotel"))
            .with_field(field("guest"))
            .with_field(field("beds"))
            .with_field(FieldSpec::new("note", "string"));
        for name in ["distance", "spent", "score"] {
            spec = spec.with_field(FieldSpec::new(name, "number").with_schema(nullable("number")));
        }
        spec.with(UseSpec::on_type(
            USE,
            json!({
                "permission": "orders.compute",
                "sets": {"costs": {"schema": "Cost", "link": "order", "fields": ["item", "note"]}},
                "lookups": {"offer": {"schema": "Hotel", "key": {"name": "note"}}},
                "fields": {
                    "distance": {"from": ["guest", "beds", "note", "hotel.address", "hotel.name"], "function": "orders.distance"},
                    "spent": {"from": ["costs"], "function": "orders.spent"},
                    "score": {"from": ["distance", "guest", "offer.address"], "function": "orders.score"}
                }
            }),
        ))
    };
    let hotel = |field: fn(&str) -> FieldSpec| {
        TypeSpec::new("Hotel")
            .with_field(FieldSpec::new("name", "string"))
            .with_field(field("address"))
    };
    let cost = |field: fn(&str) -> FieldSpec| {
        TypeSpec::new("Cost")
            .with_field(FieldSpec::relation("orderId", "string", "order", "Order"))
            .with_field(field("item"))
            .with_field(FieldSpec::new("note", "string"))
    };
    let pending_with = |field: fn(&str) -> FieldSpec, held: &dyn Fn(Value) -> Value| {
        let mut host = Host::new(core(), [order(field), hotel(field), cost(field)]);
        let mut make = |type_name: &str, key: &str, own: Value| {
            changed(host.create(type_name, &alice(), T0, key, own));
        };
        make(
            "Hotel",
            "h1",
            json!({"name": "[1]", "address": held(json!({"city": "Oslo", "at": [59.9, 10.7]}))}),
        );
        make(
            "Order",
            "o1",
            json!({"hotelId": "h1", "guest": held(json!({"name": "Ada"})),
            "beds": held(json!([[1, 2], [3]])), "note": "[1]"}),
        );
        make(
            "Cost",
            "c1",
            json!({"orderId": "o1", "item": held(json!({"price": 5})), "note": "{}"}),
        );
        let listed = pending(&mut host, "o1");
        settle_all(&mut host, "o1");
        assert_eq!(stale_at_read(&mut host, "o1"), json!([]));
        let settled = host.owned("Order", "o1", USE, "settled");
        (listed, settled)
    };
    let text = |value: Value| Value::from(value.to_string());

    let (given, settled) = pending_with(
        |name| FieldSpec::new(name, "Guest").structured(),
        &|value| value,
    );
    assert_eq!(
        item(&given, "distance")["inputs"],
        json!({
            "guest": {"name": "Ada"},
            "beds": [[1, 2], [3]],
            "note": "[1]",
            "hotel.address": {"city": "Oslo", "at": [59.9, 10.7]},
            "hotel.name": "[1]"
        })
    );
    assert_eq!(
        item(&given, "spent")["inputs"],
        json!({"costs": [{"item": {"price": 5}, "note": "{}"}]})
    );
    assert_eq!(
        item(&given, "score")["inputs"],
        json!({"guest": {"name": "Ada"}, "offer.address": {"city": "Oslo", "at": [59.9, 10.7]}})
    );
    assert_eq!(
        pending_with(|name| FieldSpec::new(name, "Guest").structured(), &text),
        (given.clone(), settled)
    );
    // A field whose type does not say so is a text where it holds one.
    let (unread, _) = pending_with(|name| FieldSpec::new(name, "string"), &text);
    assert_eq!(
        item(&unread, "distance")["inputs"]["guest"],
        json!(r#"{"name":"Ada"}"#)
    );
    let (odd, _) = pending_with(|name| FieldSpec::new(name, "Guest").structured(), &|_| {
        json!("7")
    });
    assert_eq!(item(&odd, "distance")["inputs"]["guest"], json!("7"));
}

/// The use listens to each table and link its sets read, once.
#[test]
fn a_set_listens_to_its_table_through_its_link() {
    let core = core();
    assert_eq!(
        core.listeners(&order(config())).expect("its listeners"),
        [Listen::new("Line", "order")]
    );
    let own_alone = json!({
        "permission": "orders.compute",
        "fields": {"total": {"from": ["shipping"], "function": "orders.total"}}
    });
    assert!(core
        .listeners(&order(own_alone))
        .expect("its listeners")
        .is_empty());
}

/// A write of a row of a set makes the fields that read it stale at the
/// order's next read, and flags the order when the order hears it; a settle
/// with a basis read before the write is vetoed.
#[test]
fn a_write_of_a_sets_row_makes_what_reads_it_stale() {
    let mut host = opened();
    let before = pending(&mut host, "o1")["basis"].clone();
    settle_all(&mut host, "o1");
    assert_eq!(has_stale(&host, "o1"), json!(false));
    assert_eq!(stale_at_read(&mut host, "o1"), json!([]));

    // A fourth line, of goods: every set moved but the least and the most.
    add_line(&mut host, "l4", "o1", "goods", 5, 2);
    assert_eq!(stale_at_read(&mut host, "o1"), json!(["total", "units"]));
    assert_eq!(has_stale(&host, "o1"), json!(false));
    heard(
        &mut host,
        "l4",
        WriteKind::Insert,
        None,
        Some(line_image("o1", "goods", 5, 2)),
    );
    assert_eq!(has_stale(&host, "o1"), json!(true));
    let moved = invoke(
        &mut host,
        "o1",
        "settle",
        json!({"basis": before, "values": {"total": 1}}),
    );
    assert_eq!(veto_of(moved).0, "moved");

    let listed = pending(&mut host, "o1");
    assert_eq!(fields_of(&listed), ["total", "units"]);
    assert_eq!(item(&listed, "total")["inputs"]["amounts"], json!(37));
    settle_all(&mut host, "o1");
    assert_eq!(has_stale(&host, "o1"), json!(false));

    // A line that moves to another order is heard by both.
    changed(host.create("Order", &alice(), T0, "o2", json!({"shipping": 1})));
    settle_all(&mut host, "o2");
    changed(host.update("Line", &alice(), T0, "l4", json!({"orderId": "o2"})));
    heard(
        &mut host,
        "l4",
        WriteKind::Update,
        Some(line_image("o1", "goods", 5, 2)),
        Some(line_image("o2", "goods", 5, 2)),
    );
    assert_eq!(has_stale(&host, "o1"), json!(true));
    assert_eq!(has_stale(&host, "o2"), json!(true));

    // A write of a line that moves nothing a set reads is heard and flags
    // nothing: the hash is over what the sets hold.
    settle_all(&mut host, "o1");
    settle_all(&mut host, "o2");
    changed(host.update("Line", &alice(), T0, "l3", json!({"quantity": 9})));
    heard(
        &mut host,
        "l3",
        WriteKind::Update,
        Some(line_image("o1", "fee", 2, 1)),
        Some(line_image("o1", "fee", 2, 9)),
    );
    assert_eq!(has_stale(&host, "o1"), json!(false));
}

/// A write of a row a path reaches makes the field that reads it stale at
/// the order's next read. Nothing flags the order, so staleFormulas reads
/// every row of a table whose config has a path.
#[test]
fn a_write_of_a_linked_row_makes_what_reads_it_stale() {
    let mut host = opened();
    settle_all(&mut host, "o1");
    changed(host.update("Customer", &alice(), T0, "c1", json!({"tier": "silver"})));
    assert_eq!(stale_at_read(&mut host, "o1"), json!(["total"]));
    assert_eq!(has_stale(&host, "o1"), json!(false));
    changed(host.update("Account", &alice(), T0, "a1", json!({"rate": 0.3})));
    assert_eq!(stale_at_read(&mut host, "o1"), json!(["total", "rate"]));

    let listed = result(host.run(
        "Order",
        &computer(),
        T0 + 10,
        Action::TableOperation {
            use_id: USE.into(),
            operation: "staleFormulas".into(),
            params: json!({}),
        },
    ));
    let rows = listed["items"].as_array().expect("items");
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0]["id"], "o1");
    assert_eq!(fields_of(&rows[0]), ["total", "rate"]);
    assert_eq!(
        item(&rows[0], "total")["inputs"]["customer.tier"],
        json!("silver")
    );
    assert_eq!(rows[0]["basis"], pending(&mut host, "o1")["basis"]);

    // The order's own write judges it again against the linked rows.
    changed(host.update("Order", &alice(), T0, "o1", json!({"shipping": 5})));
    assert_eq!(has_stale(&host, "o1"), json!(true));
}

/// A set handed as rows past its bound holds no value: the field that
/// reads it lists it as failed, and a settle gives the field the error,
/// whatever the host gave for it.
#[test]
fn a_set_past_its_bound_settles_what_reads_it_with_an_error() {
    let mut host = opened();
    for n in 0..formulas::MAX_SET_ROWS {
        add_line(&mut host, &format!("m{n:04}"), "o1", "goods", 1, 1);
    }
    let listed = pending(&mut host, "o1");
    let units = item(&listed, "units");
    assert_eq!(units["failed"], json!(["goods"]));
    assert_eq!(units["inputs"], json!({"lines": 1003}));
    let settled = result(invoke(
        &mut host,
        "o1",
        "settle",
        json!({"basis": listed["basis"], "values": {"total": 1, "units": 7, "rate": 1, "span": 1}}),
    ));
    assert_eq!(settled["settled"], json!(["total", "rate", "span"]));
    assert_eq!(settled["failed"], json!(["units"]));
    assert_eq!(host.row("Order", "o1").own.get("units"), None);
    let read = changed(host.run(
        "Order",
        &alice(),
        T0 + 20,
        Action::Read { key: "o1".into() },
    ));
    assert_eq!(
        read.result[USE][formulas::ERRORS],
        json!({"units": {
            "class": "input",
            "message": "goods, which it reads, has more rows than a formula reads",
            "input": "goods"
        }})
    );
    assert_eq!(read.result[USE][formulas::STALE], json!([]));
}

/// The config is held to the type: a path's first relation is the type's,
/// a set is folded or handed as fields, its name is no own field's, and a
/// formula reads it.
#[test]
fn the_inputs_are_held_to_the_type() {
    let with = |sets: Value, from: Value| {
        let mut config = json!({
            "permission": "orders.compute",
            "fields": {"total": {"from": from, "function": "orders.total"}}
        });
        if !sets.is_null() {
            config["sets"] = sets;
        }
        config
    };
    let why = |config: Value| -> String { rule(&core(), &order(config), USE) };
    let line_set = |more: Value| {
        let mut set = json!({"schema": "Line", "link": "order"});
        for (key, value) in more.as_object().expect("an object") {
            set[key] = value.clone();
        }
        json!({"lines": set})
    };
    assert_eq!(
        why(with(Value::Null, json!(["owner.tier"]))),
        "fields: total reads owner.tier: owner is not a to-one relation of Order (its relations: customer)"
    );
    assert_eq!(
        why(with(Value::Null, json!(["customer..tier"]))),
        "fields: total reads customer..tier, which is no path of to-one relations to a field"
    );
    assert_eq!(
        why(with(line_set(json!({})), json!(["lines"]))),
        "sets: lines gives no fold and no fields: a set is folded to one number or handed as the fields it names of each row"
    );
    assert_eq!(
        why(with(line_set(json!({"field": "amount"})), json!(["lines"]))),
        "sets: lines names the field amount and no fold to take of it"
    );
    assert_eq!(
        why(with(
            line_set(json!({"fold": "sum", "field": "amount", "fields": ["amount"]})),
            json!(["lines"])
        )),
        "sets: lines gives a fold and fields: a set is folded to one number or handed as the fields it names of each row"
    );
    assert_eq!(
        why(with(
            line_set(json!({"fold": "count", "field": "amount"})),
            json!(["lines"])
        )),
        "sets: lines counts its rows, and names the field amount, which a count does not read"
    );
    assert_eq!(
        why(with(line_set(json!({"fold": "max"})), json!(["lines"]))),
        "sets: lines takes the max of no field"
    );
    assert_eq!(
        why(with(
            line_set(json!({"fold": "count"})),
            json!(["shipping"])
        )),
        "sets: lines is read by no formula"
    );
    assert_eq!(
        why(with(
            json!({"shipping": {"schema": "Line", "link": "order", "fold": "count"}}),
            json!(["shipping"])
        )),
        "sets: shipping is a field of Order too, and an input's name is one or the other"
    );
}

/// A where of bare equalities hashes as it did before a where took a test
/// (#1315), so a row settled then is settled still: the basis and the hash
/// of the field that reads the set are the ones the core gave at
/// 913639085, where a where was a list of equalities.
#[test]
fn a_where_of_bare_equalities_hashes_as_it_did() {
    let mut host = opened();
    let listed = pending(&mut host, "o1");
    assert_eq!(
        listed["basis"],
        "7573c407c9c0ea7a219efed810ad5ec5c2ff1867373481667cabe9f01928030e"
    );
    settle_all(&mut host, "o1");
    let settled = host.owned("Order", "o1", USE, formulas::SETTLED);
    assert_eq!(
        settled["units"]["hash"],
        "f6eec50a52ddc23c3f92c89aef37a73503a69baaec045ab4f5b141026c89de61"
    );
    assert_eq!(
        settled["total"]["hash"],
        "75d87d8026598f859997ec8ee277ff0235c16a91fd690a569cb9c7d2a40469d6"
    );
}

// An order whose picked counts the lines that meet a where.
fn picking(held: Value) -> Value {
    json!({
        "permission": "orders.compute",
        "sets": {"picked": {"schema": "Line", "link": "order", "fold": "count", "where": held}},
        "fields": {"units": {"from": ["picked"], "function": "orders.units"}}
    })
}

// Each test a where takes (#1315), with a line that meets it and one that
// does not: the fields that differ from a goods line of 10, once.
fn where_cases() -> Vec<(Value, Value, Value)> {
    vec![
        (json!({"kind": "goods"}), json!({}), json!({"kind": "fee"})),
        (
            json!({"kind": {"eq": "goods"}}),
            json!({}),
            json!({"kind": "fee"}),
        ),
        (
            json!({"kind": {"ne": "fee"}}),
            json!({}),
            json!({"kind": "fee"}),
        ),
        // A field with no value is not equal to the operand.
        (
            json!({"kind": {"ne": "fee"}}),
            json!({"kind": null}),
            json!({"kind": "fee"}),
        ),
        (
            json!({"amount": {"gt": 10}}),
            json!({"amount": 10.5}),
            json!({}),
        ),
        (
            json!({"amount": {"gte": 10}}),
            json!({}),
            json!({"amount": 9}),
        ),
        (
            json!({"amount": {"lt": 10}}),
            json!({"amount": 9}),
            json!({}),
        ),
        (
            json!({"amount": {"lte": 10}}),
            json!({}),
            json!({"amount": 11}),
        ),
        // Two tests of one field are a range, and a field with no value
        // holds no order.
        (
            json!({"amount": {"gte": 10, "lt": 20}}),
            json!({}),
            json!({"amount": 20}),
        ),
        (
            json!({"amount": {"lte": 10}}),
            json!({}),
            json!({"amount": null}),
        ),
        // Strings order by code point.
        (
            json!({"kind": {"gte": "g"}}),
            json!({}),
            json!({"kind": "fee"}),
        ),
        (
            json!({"kind": {"in": ["goods", "gift"]}}),
            json!({"kind": "gift"}),
            json!({"kind": "fee"}),
        ),
        (
            json!({"quantity": {"in": [1, 2]}}),
            json!({"quantity": 2.0}),
            json!({"quantity": 3}),
        ),
        (
            json!({"note": {"isNull": true}}),
            json!({}),
            json!({"note": "late"}),
        ),
        (
            json!({"note": {"isNull": false}}),
            json!({"note": "late"}),
            json!({}),
        ),
        (
            json!({"billable": true}),
            json!({"billable": true}),
            json!({"billable": false}),
        ),
        (
            json!({"billable": {"ne": true}}),
            json!({}),
            json!({"billable": true}),
        ),
        // Every member is met: a line of goods of 10 or more.
        (
            json!({"kind": "goods", "amount": {"gte": 10}}),
            json!({}),
            json!({"amount": 9}),
        ),
    ]
}

// A goods line of 10 of the order o1, with what a case gives over it.
fn line_with(over: &Value) -> Value {
    let mut own = json!({"orderId": "o1", "kind": "goods", "amount": 10, "quantity": 1});
    for (field, value) in over.as_object().expect("an object") {
        own[field] = value.clone();
    }
    own
}

// The patch that makes a line the one a case gives, whatever it was: every
// field a case moves, as the line holds it.
fn patch_to(own: &Value) -> Value {
    let mut patch = json!({"note": null, "billable": null});
    for (field, value) in own.as_object().expect("an object") {
        patch[field] = value.clone();
    }
    patch
}

/// A set's where takes each test a Condition does, a bare value an eq: the
/// set counts the lines that meet it, and a write of a line that moves it
/// into or out of the where, heard, makes the order that reads the set
/// stale, as a write that moves an equality does. One that leaves the line
/// where it was flags nothing.
#[test]
fn a_write_that_moves_a_row_across_a_wheres_test_is_heard_for_each_test() {
    for (held, within, outside) in where_cases() {
        let (within, outside) = (line_with(&within), line_with(&outside));
        let mut host = Host::new(
            core(),
            [account(), customer(), line(), order(picking(held.clone()))],
        );
        changed(host.create("Order", &alice(), T0, "o1", json!({})));
        changed(host.create("Line", &alice(), T0, "l1", within.clone()));
        changed(host.create("Line", &alice(), T0, "l2", outside.clone()));
        let picked = |host: &mut Host| pending(host, "o1")["items"][0]["inputs"]["picked"].clone();
        assert_eq!(picked(&mut host), json!(1), "{held}: one line meets it");
        settle_all(&mut host, "o1");
        assert_eq!(has_stale(&host, "o1"), json!(false), "{held}");

        // Out of the where: the order hears the write and is stale.
        changed(host.update("Line", &alice(), T0, "l1", patch_to(&outside)));
        assert_eq!(has_stale(&host, "o1"), json!(false), "{held}");
        heard(
            &mut host,
            "l1",
            WriteKind::Update,
            Some(within.clone()),
            Some(outside.clone()),
        );
        assert_eq!(has_stale(&host, "o1"), json!(true), "{held}: a line left");
        assert_eq!(stale_at_read(&mut host, "o1"), json!(["units"]), "{held}");
        assert_eq!(picked(&mut host), json!(0), "{held}: no line meets it");
        settle_all(&mut host, "o1");
        assert_eq!(has_stale(&host, "o1"), json!(false), "{held}");

        // A write that leaves the line outside the where flags nothing.
        changed(host.update("Line", &alice(), T0, "l1", json!({"label": "moved"})));
        let mut labelled = outside.clone();
        labelled["label"] = json!("moved");
        heard(
            &mut host,
            "l1",
            WriteKind::Update,
            Some(outside.clone()),
            Some(labelled.clone()),
        );
        assert_eq!(
            has_stale(&host, "o1"),
            json!(false),
            "{held}: nothing moved"
        );

        // Into the where again.
        changed(host.update("Line", &alice(), T0, "l1", patch_to(&within)));
        let mut back = within.clone();
        back["label"] = json!("moved");
        heard(
            &mut host,
            "l1",
            WriteKind::Update,
            Some(labelled),
            Some(back),
        );
        assert_eq!(has_stale(&host, "o1"), json!(true), "{held}: a line came");
        assert_eq!(picked(&mut host), json!(1), "{held}: one line meets it");
    }
}

/// An empty in filters nothing, as the ORM's filter writes none for it, and
/// a set whose where no line meets counts none and sums 0.
#[test]
fn an_empty_in_filters_nothing_and_a_where_no_row_meets_gives_an_empty_set() {
    let mut host = Host::new(
        core(),
        [
            account(),
            customer(),
            line(),
            order(picking(json!({"kind": {"in": []}}))),
        ],
    );
    changed(host.create("Order", &alice(), T0, "o1", json!({})));
    add_line(&mut host, "l1", "o1", "goods", 10, 1);
    add_line(&mut host, "l2", "o1", "fee", 2, 1);
    assert_eq!(
        pending(&mut host, "o1")["items"][0]["inputs"],
        json!({"picked": 2})
    );
    let config = json!({
        "permission": "orders.compute",
        "sets": {
            "dear": {"schema": "Line", "link": "order", "fold": "sum", "field": "amount", "where": {"amount": {"gt": 100}}},
            "rows": {"schema": "Line", "link": "order", "fields": ["amount"], "where": {"amount": {"gte": 2, "lte": 9}}}
        },
        "fields": {"units": {"from": ["dear", "rows"], "function": "orders.units"}}
    });
    let mut host = Host::new(core(), [account(), customer(), line(), order(config)]);
    changed(host.create("Order", &alice(), T0, "o1", json!({})));
    add_line(&mut host, "l1", "o1", "goods", 10, 1);
    add_line(&mut host, "l2", "o1", "fee", 2, 1);
    assert_eq!(
        pending(&mut host, "o1")["items"][0]["inputs"],
        json!({"dear": 0, "rows": [{"amount": 2}]})
    );
}

/// A where's tests are held to their shape at define, each named by its
/// place: a test a Condition does not take, an order of a boolean, an
/// isNull that is no boolean and an in that is no list. A member that is
/// no value and no tests fails each branch of its oneOf.
#[test]
fn a_wheres_tests_are_refused_at_define_by_their_shape() {
    let core = core();
    let at = "/config/sets/picked/where/amount";
    // What the member fails beside its tests: the oneOf and its values.
    let refused = |held: Value, before: &[String], after: &[String]| {
        let mut expected = before.to_vec();
        expected.push(format!("{at}: must match exactly one schema in oneOf"));
        for kind in ["boolean", "number", "string"] {
            expected.push(format!("{at}: must be {kind}"));
        }
        expected.extend_from_slice(after);
        assert_eq!(shape(&core, &order(picking(held))), expected);
    };
    refused(
        json!({"amount": {"between": [1, 2]}}),
        &[format!("{at}: unknown key \"between\"")],
        &[],
    );
    refused(
        json!({"amount": {"gt": true}}),
        &[],
        &[
            format!("{at}/gt: must match exactly one schema in oneOf"),
            format!("{at}/gt: must be number"),
            format!("{at}/gt: must be string"),
        ],
    );
    refused(
        json!({"amount": {"isNull": 1}}),
        &[],
        &[format!("{at}/isNull: must be boolean")],
    );
    refused(
        json!({"amount": {"in": 3}}),
        &[],
        &[format!("{at}/in: must be array")],
    );
    assert!(define(
        &core,
        &order(picking(json!({"amount": {"gt": 1, "lte": 5}})))
    )
    .is_ok());
}
