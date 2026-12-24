//! Formulas' inputs from one row of a table (#1315) over the reference
//! host's change queue: a lookup's row that more rows read than one change
//! command judges, whose write runs in bounded commands, each going on
//! where the one before stopped; a running total of 200 rows settled a
//! row a message, in order, from its first row on; what a config that reads
//! the row before makes of rows settled before it; and the circles a config
//! may and may not hold.

use serde_json::{json, Map, Value};

use superschematic_rules::{
    Action, Caller, Command, FieldSpec, Refusal, TypeSpec, UseSpec, CONCERNED_PAGE,
};
use superschematic_rules_testkit::{Applied, MemoryHost, QueuedChange};

const NOW: i64 = 1_000_000;
const USE: &str = "Formulas";

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn computer() -> Caller {
    Caller::new("computer", ["rows.compute"])
}

fn number(name: &str) -> FieldSpec {
    FieldSpec::new(name, "number").with_schema(json!({"type": ["number", "null"]}))
}

fn host(specs: impl IntoIterator<Item = TypeSpec>) -> MemoryHost {
    let mut host = MemoryHost::new(superschematic_rules_behaviors::core());
    for spec in specs {
        publish(&mut host, spec).expect("published");
    }
    host
}

fn publish(host: &mut MemoryHost, spec: TypeSpec) -> Result<(), Refusal> {
    let name = spec.name.clone();
    host.define(spec, &alice(), NOW)?;
    host.publish(&name, &alice(), NOW)?;
    Ok(())
}

fn run(host: &mut MemoryHost, type_name: &str, action: Action) -> Applied {
    host.execute(type_name, Command::new(computer(), NOW, action))
        .expect("ran")
}

fn create(host: &mut MemoryHost, type_name: &str, key: &str, own: Value) {
    let own = own.as_object().cloned().expect("an object");
    let action = Action::Create {
        id: Some(key.into()),
        own,
        params: Map::new(),
    };
    run(host, type_name, action);
}

fn update(host: &mut MemoryHost, type_name: &str, key: &str, patch: Value) {
    let action = Action::Update {
        key: key.into(),
        patch: patch.as_object().cloned().expect("an object"),
        list_ops: Default::default(),
    };
    run(host, type_name, action);
}

fn invoke(host: &mut MemoryHost, type_name: &str, key: &str, name: &str, params: Value) -> Value {
    let action = Action::Operation {
        key: key.into(),
        use_id: USE.into(),
        operation: name.into(),
        params,
    };
    run(host, type_name, action).changes.result
}

fn stale(host: &mut MemoryHost, type_name: &str, params: Value) -> Vec<String> {
    let action = Action::TableOperation {
        use_id: USE.into(),
        operation: "staleFormulas".into(),
        params,
    };
    run(host, type_name, action).changes.result["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| item["id"].as_str().expect("an id").to_owned())
        .collect()
}

fn flagged(host: &MemoryHost, type_name: &str, key: &str) -> bool {
    let row = host.store().row(type_name, key).expect("the row");
    row.owned.get(USE).and_then(|fields| fields.get("hasStale")) == Some(&json!(true))
}

// Runs the queued changes until none is left, or `most` ran, as a worker
// runs them; `then` runs after each command, on what it wrote.
fn drain(
    host: &mut MemoryHost,
    most: usize,
    mut then: impl FnMut(&mut MemoryHost, &QueuedChange, &Applied),
) -> usize {
    for ran in 0..most {
        let Some(queued) = host.store_mut().take_change() else {
            return ran;
        };
        let command = MemoryHost::change_command(&queued, &computer(), NOW);
        let applied = host
            .execute(&queued.type_name, command)
            .expect("the change is heard");
        host.store_mut().go_on(&queued, &applied.changes.result);
        then(host, &queued, &applied);
    }
    panic!("more than {most} change commands ran");
}

fn line() -> TypeSpec {
    TypeSpec::new("Line")
        .with_field(FieldSpec::new("sku", "string"))
        .with_field(number("amount"))
        .with(UseSpec::on_type(
            USE,
            json!({
                "permission": "rows.compute",
                "lookups": {"price": {"schema": "Price", "key": {"sku": "sku"}}},
                "fields": {"amount": {"from": ["price.unit"], "function": "lines.amount"}}
            }),
        ))
}

fn price() -> TypeSpec {
    TypeSpec::new("Price")
        .with_field(FieldSpec::new("sku", "string"))
        .with_field(FieldSpec::new("unit", "number"))
}

/// A write of a row 250 rows look up runs in three commands, each judging
/// at most a page of them and saying where the next goes on; the rows of
/// another key are judged by none, and a write past the first command does
/// not take the page back to its start.
#[test]
fn a_write_many_rows_look_up_runs_a_page_a_command() {
    let mut host = host([price(), line()]);
    create(&mut host, "Price", "p1", json!({"sku": "A", "unit": 1}));
    for n in 0..250 {
        create(&mut host, "Line", &format!("l{n:03}"), json!({"sku": "A"}));
    }
    create(&mut host, "Line", "other", json!({"sku": "B"}));
    // What the creates and the price's own insert left to run.
    drain(&mut host, 10, |_, _, _| {});

    update(&mut host, "Price", "p1", json!({"unit": 2}));
    let mut written = Vec::new();
    let mut resumed = Vec::new();
    let ran = drain(&mut host, 10, |_, queued, applied| {
        assert_eq!(queued.type_name, "Price");
        written.push(applied.changes.rows.len());
        resumed.push(queued.change.resume.is_some());
    });
    assert_eq!(ran, 3);
    assert_eq!(written, [CONCERNED_PAGE, CONCERNED_PAGE, 50]);
    assert_eq!(resumed, [false, true, true]);
    assert!((0..250).all(|n| flagged(&host, "Line", &format!("l{n:03}"))));

    // A row that takes the key while the write runs on is judged by its own
    // write, and the move of the price's key frees every row of it.
    update(&mut host, "Price", "p1", json!({"sku": "B"}));
    let ran = drain(&mut host, 10, |_, _, _| {});
    assert_eq!(ran, 3, "251 rows of two keys");
    assert_eq!(
        invoke(&mut host, "Line", "other", "pending", json!({}))["items"][0]["inputs"],
        json!({"price.unit": 2})
    );
}

fn entry(fields: Value) -> TypeSpec {
    TypeSpec::new("Entry")
        .with_field(FieldSpec::new("sheet", "string"))
        .with_field(FieldSpec::new("amount", "number"))
        .with_field(number("balance"))
        .with_field(number("half"))
        .with_field(FieldSpec::relation("parentId", "string", "parent", "Entry"))
        .with(UseSpec::on_field(
            "rank",
            "Ordered",
            json!({"within": "sheet"}),
        ))
        .with(UseSpec::on_type(
            USE,
            json!({
                "permission": "rows.compute",
                "before": {"previous": "rank"},
                "fields": fields
            }),
        ))
}

fn running() -> Value {
    json!({"balance": {"from": ["amount", "previous.balance"], "function": "entries.balance"}})
}

// What a host does after a change command: settles the rows it left stale,
// each value computed from what pending gives. Returns how many it settled.
fn settle_written(host: &mut MemoryHost, applied: &Applied) -> usize {
    let mut settled = 0;
    for row in &applied.changes.rows {
        let key = row.key().expect("a key").to_owned();
        if row.type_name() == "Entry" && flagged(host, "Entry", &key) {
            settled += usize::from(settle(host, &key));
        }
    }
    settled
}

// Settles a row's balance when it awaits nothing.
fn settle(host: &mut MemoryHost, key: &str) -> bool {
    let listed = invoke(host, "Entry", key, "pending", json!({}));
    let Some(item) = listed["items"].as_array().and_then(|items| items.first()) else {
        return false;
    };
    if item["awaits"] != json!([]) {
        return false;
    }
    let held = |name: &str| item["inputs"][name].as_i64().unwrap_or(0);
    let value = held("amount") + held("previous.balance");
    let given = json!({"basis": listed["basis"], "values": {"balance": value}});
    invoke(host, "Entry", key, "settle", given);
    true
}

fn balance(host: &MemoryHost, key: &str) -> Value {
    let row = host.store().row("Entry", key).expect("the row");
    row.own.get("balance").cloned().unwrap_or(Value::Null)
}

/// A running total over 200 rows settles from its first row on, a row a
/// change command, in a number of messages linear in the rows; staleFormulas
/// lists the one row that can be settled and not the 199 that wait; and an
/// edit in the middle moves the rows after it alone.
#[test]
fn a_running_total_settles_in_order_in_a_bounded_number_of_messages() {
    const ROWS: usize = 200;
    let mut host = host([entry(running())]);
    let key = |n: usize| format!("r{n:04}");
    for n in 0..ROWS {
        let own = json!({"sheet": "a", "amount": 1});
        create(&mut host, "Entry", &key(n), own);
    }
    // The creates' messages, which nothing settles: no host computed yet.
    drain(&mut host, 2 * ROWS, |_, _, _| {});
    assert_eq!(stale(&mut host, "Entry", json!({})), [key(0)]);

    assert!(settle(&mut host, &key(0)));
    let mut settled = 1;
    let ran = drain(&mut host, 3 * ROWS, |host, _, applied| {
        settled += settle_written(host, applied);
    });
    assert_eq!(settled, ROWS);
    assert!(ran <= 2 * ROWS, "{ran} change commands for {ROWS} rows");
    for n in [0, 1, 99, ROWS - 1] {
        assert_eq!(balance(&host, &key(n)), json!(n + 1), "row {n}");
    }

    update(&mut host, "Entry", &key(150), json!({"amount": 5}));
    assert!(settle(&mut host, &key(150)));
    let mut settled = 1;
    let ran = drain(&mut host, 3 * 50, |host, _, applied| {
        settled += settle_written(host, applied);
    });
    assert_eq!(settled, 50);
    assert!(ran <= 3 * 50, "{ran} change commands for 50 rows");
    assert_eq!(balance(&host, &key(149)), json!(150));
    assert_eq!(balance(&host, &key(ROWS - 1)), json!(ROWS + 4));
    assert!(stale(&mut host, "Entry", json!({})).is_empty());
}

/// A config that comes to read the row before finds rows whose formula was
/// settled with no record of which one: each is stale until it is settled
/// again, from the first row on, so no row reads a value of another
/// formula's.
#[test]
fn a_formula_the_row_after_comes_to_read_is_settled_again() {
    let mut own = entry(json!({"half": {"from": ["amount"], "function": "entries.half"}}));
    let halves = own.uses.last_mut().expect("the use");
    halves
        .config
        .as_mut()
        .and_then(Value::as_object_mut)
        .expect("a config")
        .remove("before");
    let mut host = host([own]);
    for key in ["r1", "r2"] {
        create(&mut host, "Entry", key, json!({"sheet": "a", "amount": 4}));
        let basis = invoke(&mut host, "Entry", key, "pending", json!({}))["basis"].clone();
        let given = json!({"basis": basis, "values": {"half": 2}});
        invoke(&mut host, "Entry", key, "settle", given);
    }
    assert!(stale(&mut host, "Entry", json!({"all": true})).is_empty());

    let fields = json!({
        "half": {"from": ["amount"], "function": "entries.half"},
        "balance": {"from": ["previous.half"], "function": "entries.balance"}
    });
    publish(&mut host, entry(fields)).expect("published");
    assert_eq!(
        stale(&mut host, "Entry", json!({"all": true})),
        ["r1", "r2"]
    );
    let listed = invoke(&mut host, "Entry", "r2", "pending", json!({}));
    assert_eq!(listed["items"][0]["field"], "half");
    assert_eq!(listed["items"][1]["awaits"], json!(["previous.half"]));
    let first = invoke(&mut host, "Entry", "r1", "pending", json!({}));
    let given = json!({"basis": first["basis"], "values": {"half": 2, "balance": null}});
    invoke(&mut host, "Entry", "r1", "settle", given);
    let listed = invoke(&mut host, "Entry", "r2", "pending", json!({}));
    assert_eq!(
        listed["items"][1]["inputs"],
        json!({"previous.half": 2}),
        "{listed}"
    );
}

/// Formulas that read one another along the row before alone end at the
/// group's first row; a circle that a relation or a lookup is part of may
/// lead forward again, and is refused.
#[test]
fn a_circle_through_the_row_before_is_refused_when_another_way_leads_on() {
    let mutual = json!({
        "balance": {"from": ["previous.half"], "function": "f"},
        "half": {"from": ["balance"], "function": "f"}
    });
    let mut host = host([]);
    publish(&mut host, entry(mutual)).expect("the row before alone");
    let through = json!({
        "balance": {"from": ["previous.half"], "function": "f"},
        "half": {"from": ["parent.balance"], "function": "f"}
    });
    let refused = publish(&mut host, entry(through)).expect_err("a circle");
    assert!(
        refused
            .message
            .contains("half reads balance reads half: formulas that read one another in a circle"),
        "{}",
        refused.message
    );
}
