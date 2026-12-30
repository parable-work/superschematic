//! A plan that tries a draft's formulas on rows (#1320): with `sample`, each
//! `stale` entry whose formulas give a source holds what the draft computes
//! of the type's first rows in key order, beside what they hold now. The
//! rows are the ones the plan's caller may read, a value computed from what
//! it may not read is left out with its error, a type whose table the plan
//! changes gives why it has none, and nothing is written.

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::http::{HttpRequest, JSON};
use superschematic_rules_handler::Policy;
use superschematic_rules_runtime::{Binaries, Planned, Runtime, Served};

use super::formulas::{evaluator, field, formulas, id_of, publish, required};
use super::{create, document, host, key, ok, planned, Clock, Open};

/// A Line: a subtotal and a total sources give, the total from the subtotal;
/// a code a function of the host gives, and a label a source gives of it.
fn lines(subtotal: &str, total: &str) -> Value {
    json!({"Line": {"name": "Line", "role": "DBTable",
        "behaviors": [formulas(json!({"fields": {
            "label": {"from": ["code"], "source": "({ code }) => `#${code}`"},
            "code": {"from": ["quantity"], "function": "lines.code"},
            "total": {"from": ["subtotal"], "source": total},
            "subtotal": {"from": ["quantity", "price"], "source": subtotal}}}))],
        "fields": [key(), required("quantity", "number"), required("price", "number"),
            field("subtotal", "number"), field("total", "number"), field("code", "string"), field("label", "string"),
            field("deletedAt", "Temporal.DateTime")]
    }})
}

const TIMES: &str = "({ quantity, price }) => quantity * price";
const DOUBLED: &str = "({ quantity, price }) => quantity * price * 2";
const SHIPPED: &str = "({ subtotal }) => subtotal + 5";

/// The plan of a draft with a sample, as `caller` asks for it.
fn sampled(runtime: &mut Runtime, caller: &Caller, types: Value, rows: usize) -> Value {
    let plan = json!({"kind": "plan", "documents": [document(types)], "sample": rows});
    runtime
        .answer(caller, &plan)
        .unwrap_or_else(|refusal| panic!("the plan was refused: {refusal:?}"))
}

/// The fields a sample gives of a row, by the row's key.
fn of<'v>(entry: &'v Value, id: &str) -> Option<&'v Value> {
    entry["samples"]
        .as_array()
        .unwrap_or_else(|| panic!("no samples: {entry}"))
        .iter()
        .find(|sample| sample["key"] == id)
        .map(|sample| &sample["fields"])
}

/// Every row of every table of the database as it is stored, with what tells
/// that one was written again: on SQLite the changes the connection made, on
/// Postgres each row's transaction and each sequence.
fn stored(runtime: &mut Runtime) -> Vec<String> {
    if let Some(conn) = runtime.sqlite() {
        let texts = |sql: &str| -> Vec<String> {
            let mut statement = conn.prepare(sql).expect("the statement");
            let columns = statement.column_count();
            let rows = statement
                .query_map([], |row| {
                    (0..columns)
                        .map(|at| row.get_ref(at).map(|value| format!("{value:?}")))
                        .collect::<Result<Vec<String>, _>>()
                })
                .expect("the rows");
            rows.map(|row| row.expect("a row").join("|")).collect()
        };
        let mut stored = texts("SELECT total_changes()");
        let tables: Vec<String> = conn
            .prepare("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
            .expect("the tables")
            .query_map([], |row| row.get(0))
            .expect("the tables")
            .collect::<Result<_, _>>()
            .expect("a table");
        for table in tables {
            let rows = texts(&format!("SELECT * FROM \"{table}\" ORDER BY rowid"));
            stored.extend(rows.into_iter().map(|row| format!("{table}: {row}")));
        }
        return stored;
    }
    #[cfg(feature = "postgres")]
    if let Some(client) = runtime.postgres_client() {
        let mut stored = Vec::new();
        let of_kind = |client: &mut postgres::Client, kind: &str| -> Vec<String> {
            client
                .query(
                    "SELECT c.oid::regclass::text FROM pg_class c WHERE c.relkind::text = $1 AND c.relnamespace = current_schema()::regnamespace ORDER BY 1",
                    &[&kind],
                )
                .expect("the relations")
                .iter()
                .map(|row| row.get(0))
                .collect()
        };
        for (kind, read) in [
            ("r", "SELECT t.xmin::text || t.xmax::text || t.ctid::text || to_jsonb(t)::text FROM {} t ORDER BY t.ctid"),
            ("S", "SELECT last_value::text || is_called::text FROM {}"),
        ] {
            for name in of_kind(client, kind) {
                for row in client
                    .query(&read.replace("{}", &name), &[])
                    .expect("the rows")
                {
                    stored.push(format!("{name}: {}", row.get::<_, String>(0)));
                }
            }
        }
        return stored;
    }
    panic!("a database of neither dialect");
}

/// A plan with a sample gives each row's draft values beside the ones it
/// holds, down a chain of formulas and in key order; a source that throws
/// gives its error, and the formula that reads it its own; what a function
/// of the host computes is left out, with what reads it. The answer is
/// otherwise the plan's own, and nothing is written.
pub fn a_plan_tries_a_draft(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let alice = super::caller();
    publish(&mut runtime, lines(TIMES, SHIPPED));
    for quantity in 1..=24 {
        let line = create(
            &mut runtime,
            "Line",
            json!({"quantity": quantity, "price": 10}),
        );
        assert_eq!(line["total"], json!(quantity * 10 + 5), "{line}");
    }
    let listed = ok(
        &mut runtime,
        json!({"kind": "list", "type": "Line", "sort": [{"field": "id"}], "limit": 24}),
    );
    let mut held: Vec<(String, i64)> = listed["items"]
        .as_array()
        .expect("the lines")
        .iter()
        .map(|line| (id_of(line), line["quantity"].as_i64().expect("a number")))
        .collect();
    // The first of them is deleted, and no list answers it.
    let (gone, _) = held.remove(0);
    ok(
        &mut runtime,
        json!({"kind": "delete", "type": "Line", "id": gone}),
    );
    while !runtime.run_due().expect("the queues run").is_empty() {}

    let before = stored(&mut runtime);
    let draft = lines(DOUBLED, SHIPPED);
    let plain = json!({"kind": "plan", "documents": [document(draft.clone())]});
    let plain = runtime.answer(&alice, &plain).expect("the plan");
    assert_eq!(
        plain["stale"],
        json!([{"type": "Line", "use": "Formulas", "fields": ["subtotal"], "rows": 24}]),
        "{plain}"
    );
    for rows in [1, 3, 20] {
        let plan = sampled(&mut runtime, &alice, draft.clone(), rows);
        let samples: Vec<Value> = held[..rows]
            .iter()
            .map(|(id, quantity)| {
                let (is, was) = (quantity * 20, quantity * 10);
                json!({"key": id, "fields": {
                    "total": {"value": is + 5, "was": was + 5},
                    "subtotal": {"value": is, "was": was}}})
            })
            .collect();
        assert_eq!(plan["stale"][0]["samples"], json!(samples), "{plan}");
        // The rest is the plan's answer without one, byte for byte.
        let mut rest = plan;
        rest["stale"][0]
            .as_object_mut()
            .expect("the entry")
            .shift_remove("samples");
        assert_eq!(rest.to_string(), plain.to_string());
    }

    let throws = "({ quantity, price }) => { if (quantity % 2) throw new Error(`odd: ${quantity}`); return quantity * price; }";
    let plan = sampled(&mut runtime, &alice, lines(throws, SHIPPED), 20);
    for (id, quantity) in &held[..20] {
        let fields = of(&plan["stale"][0], id).expect("the row");
        if quantity % 2 == 0 {
            // It computes what it holds, by another source.
            let was = quantity * 10;
            assert_eq!(
                fields,
                &json!({"total": {"value": was + 5, "was": was + 5}, "subtotal": {"value": was, "was": was}}),
                "{plan}"
            );
            continue;
        }
        let error = &fields["subtotal"]["error"];
        assert_eq!(error["class"], "threw", "{fields}");
        let said = error["message"].as_str().expect("a message");
        assert!(said.contains(&format!("odd: {quantity}")), "{fields}");
        assert_eq!(fields["subtotal"].as_object().map(|one| one.len()), Some(1));
        assert_eq!(
            fields["total"],
            json!({"error": {"class": "input", "message": "subtotal, which it reads, failed", "input": "subtotal"}}),
            "{fields}"
        );
    }
    assert_eq!(stored(&mut runtime), before, "the plans wrote");

    // What a settle records is what the sample said, and a value there was
    // none of has no `was`.
    publish(&mut runtime, lines(throws, SHIPPED));
    while runtime.is_recalculating("") {
        runtime.run_due().expect("a pass");
    }
    let before = stored(&mut runtime);
    for (id, quantity) in &held[..20] {
        let read = json!({"kind": "get", "type": "Line", "id": id});
        let line = ok(&mut runtime, read);
        let fields = of(&plan["stale"][0], id).expect("the row");
        let error = fields["subtotal"].get("error");
        assert_eq!(line["formulasErrors"].get("subtotal"), error, "{line}");
        assert_eq!(error.is_some(), quantity % 2 == 1, "{line}");
    }
    let plan = sampled(&mut runtime, &alice, lines(TIMES, SHIPPED), 20);
    for (id, quantity) in &held[..20] {
        let fields = of(&plan["stale"][0], id).expect("the row");
        if quantity % 2 == 1 {
            let (subtotal, total) = (quantity * 10, quantity * 10 + 5);
            assert_eq!(
                fields,
                &json!({"total": {"value": total}, "subtotal": {"value": subtotal}}),
                "{plan}"
            );
        }
    }
    assert_eq!(stored(&mut runtime), before, "the plan wrote");
}

/// `sample` is a whole number from 1 to 20 that a plan takes and a publish
/// does not; a plan of an empty database, and one that makes nothing stale,
/// take it and have nothing to add.
pub fn a_sample_is_a_plans_and_bounded(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let alice = super::caller();
    let documents = json!([document(lines(TIMES, SHIPPED))]);
    let first = sampled(&mut runtime, &alice, lines(TIMES, SHIPPED), 3);
    assert_eq!(first["stale"], json!([]), "{first}");
    for bad in [
        json!(0),
        json!(21),
        json!(-1),
        json!(1.5),
        json!("3"),
        json!(true),
        json!([1]),
    ] {
        let refused = runtime
            .answer(
                &alice,
                &json!({"kind": "plan", "documents": documents, "sample": bad}),
            )
            .expect_err("no number of rows");
        assert_eq!(refused.code, Code::InvalidArgument, "{refused:?}");
        assert_eq!(
            refused.message,
            format!("not a plan: sample is {bad}; want a whole number of rows, 1 to 20")
        );
    }
    let refused = runtime
        .answer(
            &alice,
            &json!({"kind": "publish", "documents": documents, "sample": 3}),
        )
        .expect_err("a publish computes no sample");
    assert_eq!(refused.code, Code::InvalidArgument, "{refused:?}");
    assert!(
        refused.message.starts_with("not a publish: sample"),
        "{refused:?}"
    );
    publish(&mut runtime, lines(TIMES, SHIPPED));
    create(&mut runtime, "Line", json!({"quantity": 2, "price": 3}));
    let same = sampled(&mut runtime, &alice, lines(TIMES, SHIPPED), 3);
    assert_eq!(same["stale"], json!([]), "{same}");

    // A host with no evaluator refuses the source, as its publish does.
    let mut plain = host(open, binaries, &clock);
    let refused = plain
        .answer(
            &alice,
            &json!({"kind": "plan", "documents": [document(lines(DOUBLED, SHIPPED))], "sample": 3}),
        )
        .expect_err("no evaluator");
    assert!(
        refused.message.contains("this host has no evaluator"),
        "{refused:?}"
    );
}

/// A Stay of a Room, whose cost a source computes from the room's rate, and
/// a Tip that reads neither.
fn stays(cost: &str, tip: &str, room: Value, more: Option<Value>) -> Value {
    let mut fields = json!([key(),
        {"name": "room", "typeRef": {"name": "Room"}, "relation": {"type": "Room", "onDelete": "CASCADE"}},
        required("nights", "number"), field("cost", "number")]);
    fields.as_array_mut().expect("the fields").extend(more);
    json!({
        "Room": {"name": "Room", "role": "DBTable", "fields": [key(), room]},
        "Stay": {"name": "Stay", "role": "DBTable",
            "behaviors": [formulas(json!({"fields": {"cost": {"from": ["room.rate", "nights"], "source": cost}}}))],
            "fields": fields},
        "Tip": {"name": "Tip", "role": "DBTable",
            "behaviors": [formulas(json!({"fields": {"rounded": {"from": ["amount"], "source": tip}}}))],
            "fields": [key(), required("amount", "number"), field("rounded", "number")]}
    })
}

/// A plan with a step on a type's table, or on one its formulas read, says
/// so in place of a sample, and samples the other types.
pub fn a_plan_that_changes_a_table_skips_its_type(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let alice = super::caller();
    let cost = "row => (row['room.rate'] ?? 0) * row.nights";
    let dearer = "row => (row['room.rate'] ?? 0) * row.nights + 1";
    let (tip, rounded) = (
        "({ amount }) => amount",
        "({ amount }) => Math.round(amount)",
    );
    let rate = || field("rate", "number");
    publish(&mut runtime, stays(cost, tip, rate(), None));
    let room = id_of(&create(&mut runtime, "Room", json!({"rate": 30})));
    let stay = create(&mut runtime, "Stay", json!({"roomId": room, "nights": 2}));
    let gratuity = create(&mut runtime, "Tip", json!({"amount": 2.4}));
    let tipped =
        json!([{"key": id_of(&gratuity), "fields": {"rounded": {"value": 2, "was": 2.4}}}]);

    // Neither table changes.
    let plan = sampled(
        &mut runtime,
        &alice,
        stays(dearer, rounded, rate(), None),
        5,
    );
    assert_eq!(plan["steps"], json!([]), "{plan}");
    assert_eq!(
        plan["stale"][0]["samples"],
        json!([{"key": id_of(&stay), "fields": {"cost": {"value": 61, "was": 60}}}]),
        "{plan}"
    );
    assert_eq!(plan["stale"][1]["samples"], tipped, "{plan}");

    // The type's own does.
    let noted = stays(dearer, rounded, rate(), Some(field("note", "string")));
    let plan = sampled(&mut runtime, &alice, noted, 5);
    assert_eq!(
        plan["stale"][0],
        json!({"type": "Stay", "use": "Formulas", "fields": ["cost"], "rows": 1,
            "samplesSkipped": "the plan changes the table stay"}),
        "{plan}"
    );
    assert_eq!(plan["stale"][1]["samples"], tipped, "{plan}");

    // One its formula reads does.
    let renamed = stays(
        "row => (row['room.price'] ?? 0) * row.nights",
        tip,
        field("price", "number"),
        None,
    );
    let mut renamed = document(renamed);
    renamed["types"]["Stay"]["behaviors"][0]["config"]["fields"]["cost"]["from"] =
        json!(["room.price", "nights"]);
    let plan = runtime
        .answer(
            &alice,
            &json!({"kind": "plan", "documents": [renamed], "renames": ["room.rate=room.price"], "sample": 5}),
        )
        .expect("the plan");
    assert_eq!(
        plan["stale"][0]["samplesSkipped"],
        "the plan changes the table room, which a formula reads",
        "{plan}"
    );
    assert_eq!(plan["stale"][0].get("samples"), None, "{plan}");
}

/// A row that reads the row before it reads what the sample computed of it,
/// however the keys order the two.
pub fn a_sample_runs_a_total_down_its_rows(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let alice = super::caller();
    let rows = |net: &str| {
        json!({"Row": {"name": "Row", "role": "DBTable",
            "behaviors": [
                {"name": "Ordered", "field": "rank", "config": {"within": "sheet"}},
                formulas(json!({
                    "before": {"previous": "rank"},
                    "fields": {
                        "net": {"from": ["amount"], "source": net},
                        "running": {"from": ["net", "previous.running"], "source": "row => row.net + (row['previous.running'] ?? 0)"}}}))],
            "fields": [key(), field("sheet", "string"), required("amount", "number"), field("net", "number"), field("running", "number")]
        }})
    };
    publish(&mut runtime, rows("({ amount }) => amount"));
    let ids: Vec<String> = (0..8)
        .map(|_| {
            let row = json!({"sheet": "one", "amount": 1});
            id_of(&create(&mut runtime, "Row", row))
        })
        .collect();
    while !runtime.run_due().expect("the queues run").is_empty() {}
    let before = stored(&mut runtime);
    let plan = sampled(
        &mut runtime,
        &alice,
        rows("({ amount }) => amount * 10"),
        20,
    );
    for (at, id) in ids.iter().enumerate() {
        assert_eq!(
            of(&plan["stale"][0], id),
            Some(&json!({
                "net": {"value": 10, "was": 1},
                "running": {"value": (at + 1) * 10, "was": at + 1}})),
            "row {at}: {plan}"
        );
    }
    assert_eq!(stored(&mut runtime), before, "the plan wrote");
}

fn person(n: u128) -> (String, Caller) {
    let id = format!("00000000-0000-4000-8000-{n:012}");
    (id.clone(), Caller::new(id, Vec::<String>::new()))
}

/// A Folder of Papers, each its owner's alone: a folder's weight is what its
/// papers weigh, its share a formula of the weight, its size a formula of its
/// own row, and its pin a secret.
fn folders(weight: &str, size: &str) -> Value {
    let audience = json!({"owner": "owner", "default": "private"});
    let mut pin = field("pin", "string");
    pin["secret"] = json!(true);
    json!({
        "Folder": {"name": "Folder", "role": "DBTable", "audience": audience,
            "behaviors": [formulas(json!({
                "sets": {"papers": {"schema": "Paper", "link": "folder", "fields": ["weight"]}},
                "fields": {
                    "weight": {"from": ["papers"], "source": weight},
                    "share": {"from": ["weight"], "source": "({ weight }) => weight / 100"},
                    "size": {"from": ["width"], "source": size}}}))],
            "fields": [key(), required("owner", "Identity.UUID"), field("width", "number"), pin,
                field("weight", "number"), field("share", "number"), field("size", "number")]},
        "Paper": {"name": "Paper", "role": "DBTable", "audience": audience,
            "behaviors": [{"name": "Constants", "implements": true, "config": {"fields": ["kind"]}}],
            "fields": [key(), required("owner", "Identity.UUID"), field("weight", "number"), field("kind", "string"),
                {"name": "folder", "typeRef": {"name": "Folder"}, "relation": {"type": "Folder", "onDelete": "CASCADE"}}]}
    })
}

/// A sample shows the rows its caller may read, by their audience, and
/// leaves out what a formula computes from a row or a field it may not: the
/// value, the error that would tell of it, and what reads it.
pub fn a_sample_keeps_to_the_callers_audience(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let sum = "({ papers }) => papers.reduce((all, paper) => all + (paper.weight ?? 0), 0)";
    let same = "({ width }) => width";
    publish(&mut runtime, folders(sum, same));
    let ((alice, as_alice), (bob, as_bob)) = (person(1), person(2));
    let make = |runtime: &mut Runtime, by: &Caller, type_name: &str, data: Value| {
        let made = json!({"kind": "create", "type": type_name, "data": data});
        id_of(&runtime.answer(by, &made).expect("the row"))
    };
    let mut folder = |by: &Caller, owner: &str, width: i64| {
        let data = json!({"owner": owner, "width": width, "pin": "4711"});
        make(&mut runtime, by, "Folder", data)
    };
    let (own, shared, theirs) = (
        folder(&as_alice, &alice, 1),
        folder(&as_alice, &alice, 2),
        folder(&as_bob, &bob, 3),
    );
    make(
        &mut runtime,
        &as_alice,
        "Paper",
        json!({"owner": alice, "weight": 40, "folderId": own}),
    );
    // A paper of bob's in a folder of alice's, as the host files one.
    let system = superschematic_rules_handler::access::system_caller();
    for (owner, weight) in [(&alice, 10), (&bob, 1234)] {
        let paper = json!({"owner": owner, "weight": weight, "folderId": shared});
        make(&mut runtime, &system, "Paper", paper);
    }
    while !runtime.run_due().expect("the queues run").is_empty() {}

    let before = stored(&mut runtime);
    let twice = format!("(row) => 2 * ({sum})(row)");
    let plan = sampled(
        &mut runtime,
        &as_alice,
        folders(&twice, "({ width = 0 }) => width + 1"),
        20,
    );
    let entry = &plan["stale"][0];
    assert_eq!(entry["rows"], 3, "{plan}");
    assert_eq!(entry["samples"].as_array().map(Vec::len), Some(2), "{plan}");
    assert_eq!(
        of(entry, &own),
        Some(&json!({
            "weight": {"value": 80, "was": 40},
            "share": {"value": 0.8, "was": 0.4},
            "size": {"value": 2, "was": 1}})),
        "{plan}"
    );
    assert_eq!(
        of(entry, &shared),
        Some(&json!({"size": {"value": 3, "was": 2}})),
        "bob's paper weighs in it: {plan}"
    );
    assert_eq!(of(entry, &theirs), None, "{plan}");
    let all = sampled(&mut runtime, &system, folders(&twice, same), 20);
    assert_eq!(
        of(&all["stale"][0], &shared).map(|fields| &fields["weight"]),
        Some(&json!({"value": 2488, "was": 1244})),
        "{all}"
    );

    // A source that says what it read is left out with its error.
    let tells = "({ papers }) => { throw new Error(papers.map(paper => paper.weight).join()); }";
    let plan = sampled(&mut runtime, &as_alice, folders(tells, same), 20);
    let entry = &plan["stale"][0];
    let weight = &of(entry, &own).expect("alice's")["weight"]["error"];
    assert!(
        weight["message"]
            .as_str()
            .is_some_and(|said| said.contains("40")),
        "{plan}"
    );
    assert_eq!(of(entry, &shared), Some(&json!({})), "{plan}");
    assert!(!plan.to_string().contains("1234"), "{plan}");

    // A secret the draft no longer calls one is one until it is published.
    let mut open_pin = folders(sum, "({ width = 0, pin }) => width + Number(pin)");
    open_pin["Folder"]["fields"][3]
        .as_object_mut()
        .expect("the pin")
        .shift_remove("secret");
    open_pin["Folder"]["behaviors"][0]["config"]["fields"]["size"]["from"] =
        json!(["width", "pin"]);
    for by in [&as_alice, &system] {
        let plan = sampled(&mut runtime, by, open_pin.clone(), 20);
        assert_eq!(plan["steps"], json!([]), "{plan}");
        let entry = &plan["stale"][0];
        assert_eq!(entry["fields"], json!(["size"]), "{plan}");
        assert_eq!(of(entry, &own), Some(&json!({})), "{plan}");
        assert!(!plan.to_string().contains("471"), "{plan}");
    }

    // The audience of a paper is judged by the columns that hold it: a
    // layout that reads one of the paper's fields from another says whose it
    // is of none.
    let (draft, made) = replanned(&mut runtime, binaries, folders(&twice, same));
    for (layout, weight) in [
        (made.layout.clone(), Some(&json!({"value": 80, "was": 40}))),
        (moved(&made.layout, "Paper", "kind", "owner"), None),
    ] {
        let planned = json!({"plan": made.plan, "layout": layout});
        let plan = json!({"kind": "plan", "documents": [draft], "planned": planned, "sample": 20});
        let plan = runtime.answer(&as_alice, &plan).expect("the plan");
        let fields = of(&plan["stale"][0], &own).expect("alice's");
        assert_eq!(fields.get("weight"), weight, "{plan}");
    }
    assert_eq!(stored(&mut runtime), before, "the plans wrote");
}

/// The policy holds a sample as it holds a list: a caller who may not list
/// a type is planned for with no sample of it, and a formula that reads a
/// type its caller may not read is left out, with what reads it.
pub fn a_sample_keeps_to_the_policy(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let policy = Policy::from_json(&json!({"rules": [
        {"subject": "system", "allow": true},
        {"subject": "alice", "allow": true},
        {"action": "publish", "allow": true},
        {"subject": "clerk", "action": "read", "schema": "Row", "allow": true},
        {"subject": "teller", "action": "read", "schema": "Rate", "allow": true}
    ]}))
    .expect("the policy");
    let mut runtime = host(open, binaries, &clock)
        .with_formulas(evaluator())
        .with_policy(policy);
    let rows = |net: Value, tax: &str| {
        json!({
            "Rate": {"name": "Rate", "role": "DBTable",
                "behaviors": [{"name": "Constants", "implements": true, "config": {"fields": ["kind"]}}],
                "fields": [key(), field("kind", "string"), field("unit", "number")]},
            "Row": {"name": "Row", "role": "DBTable",
                "behaviors": [formulas(json!({"fields": {
                    "gross": {"from": ["net"], "source": "({ net }) => net * 2"},
                    "net": net,
                    "tax": {"from": ["amount"], "source": tax}}}))],
                "fields": [key(), required("amount", "number"),
                    {"name": "rate", "typeRef": {"name": "Rate"}, "relation": {"type": "Rate", "onDelete": "CASCADE"}},
                    field("net", "number"), field("gross", "number"), field("tax", "number")]}
        })
    };
    publish(
        &mut runtime,
        rows(
            json!({"from": ["amount"], "source": "({ amount }) => amount"}),
            "({ amount }) => amount",
        ),
    );
    let rate = id_of(&create(&mut runtime, "Rate", json!({"unit": 7})));
    let row = create(&mut runtime, "Row", json!({"rateId": rate, "amount": 3}));
    assert_eq!(row["gross"], json!(6), "{row}");
    let draft = rows(
        json!({"from": ["amount", "rate.unit"], "source": "row => row.amount + (row['rate.unit'] ?? 0)"}),
        "({ amount }) => amount * 3",
    );
    let mut plan = |subject: &str| {
        let caller = Caller::new(subject, Vec::<String>::new());
        let plan = sampled(&mut runtime, &caller, draft.clone(), 5);
        assert_eq!(plan["steps"], json!([]), "{plan}");
        plan["stale"].clone()
    };
    let tax = json!({"value": 9, "was": 3});
    let alice = plan("alice");
    assert_eq!(
        of(&alice[0], &id_of(&row)),
        Some(&json!({
            "gross": {"value": 20, "was": 6},
            "net": {"value": 10, "was": 3},
            "tax": tax})),
        "{alice}"
    );
    let clerk = plan("clerk");
    assert_eq!(
        of(&clerk[0], &id_of(&row)),
        Some(&json!({ "tax": tax })),
        "{clerk}"
    );
    let teller = plan("teller");
    assert_eq!(
        teller,
        json!([{"type": "Row", "use": "Formulas", "fields": ["net", "tax"], "rows": 1}]),
        "{teller}"
    );
}

/// A draft's document, with the plan and the layout of it made elsewhere,
/// from the model the database recorded.
fn replanned(runtime: &mut Runtime, binaries: &Binaries, types: Value) -> (Value, Planned) {
    let read = "SELECT model FROM superschematic_schema_state";
    let from: String = match runtime.sqlite() {
        Some(conn) => conn
            .query_row(read, [], |row| row.get(0))
            .expect("the model"),
        #[cfg(feature = "postgres")]
        None => runtime
            .postgres_client()
            .expect("a client")
            .query_one(&read.replace("model ", "model::text "), &[])
            .expect("the model")
            .get(0),
        #[cfg(not(feature = "postgres"))]
        None => unreachable!("a SQLite file"),
    };
    let from: Value = serde_json::from_str(&from).expect("the model");
    let draft = document(types);
    let dialect = runtime.dialect().as_str();
    let made = planned(binaries, dialect, std::slice::from_ref(&draft), from);
    (draft, made)
}

/// A layout with the column of one field of a type another.
fn moved(layout: &Value, type_name: &str, field: &str, to: &str) -> Value {
    let mut moved = layout.clone();
    let own = moved["types"][type_name]["own"].as_array_mut();
    for column in own.expect("the columns") {
        if column["field"] == field {
            column["column"] = json!(to);
        }
    }
    moved
}

/// A plan made elsewhere brings a layout of its own: a field it reads from
/// another column than the recorded one is left out.
pub fn a_planned_layout_reads_no_other_column(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let types = |rounded: &str| {
        let mut pin = field("pin", "number");
        pin["secret"] = json!(true);
        json!({"Tip": {"name": "Tip", "role": "DBTable",
            "behaviors": [formulas(json!({"fields": {
                "rounded": {"from": ["amount"], "source": rounded},
                "noted": {"from": ["note"], "source": "({ note }) => note"}}}))],
            "fields": [key(), required("amount", "number"), field("note", "number"), pin,
                field("rounded", "number"), field("noted", "number")]}})
    };
    publish(&mut runtime, types("({ amount }) => amount"));
    let tip = id_of(&create(
        &mut runtime,
        "Tip",
        json!({"amount": 2, "note": 3, "pin": 4711}),
    ));
    let (draft, mut made) = replanned(&mut runtime, binaries, types("({ amount }) => amount + 1"));
    let mut plan = |layout: &Value| {
        let planned = json!({"plan": made.plan, "layout": layout});
        let plan = json!({"kind": "plan", "documents": [draft], "planned": planned, "sample": 5});
        runtime.answer(&super::caller(), &plan).expect("the plan")
    };
    let layout = made.layout.take();
    let plain = plan(&layout);
    assert_eq!(
        of(&plain["stale"][0], &tip),
        Some(&json!({"rounded": {"value": 3, "was": 2}})),
        "{plain}"
    );
    let read = plan(&moved(&layout, "Tip", "amount", "pin"));
    assert_eq!(of(&read["stale"][0], &tip), Some(&json!({})), "{read}");
    assert!(!read.to_string().contains("471"), "{read}");
}

/// The plan's route and tool take a sample alike. A number out of bounds, and
/// a publish given one, answer 400 `invalid_argument`, as any member that does
/// not read does; and an agent run needs leave to name whose rows a sample reads,
/// and none to plan without one.
pub fn a_sample_over_http_and_as_a_tool(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let sum = "({ papers }) => papers.length";
    publish(&mut runtime, folders(sum, "({ width }) => width"));
    let ((alice, as_alice), (_, as_bob)) = (person(1), person(2));
    let made = json!({"kind": "create", "type": "Folder", "data": {"owner": alice, "width": 4}});
    let own = id_of(&runtime.answer(&as_alice, &made).expect("alice's folder"));
    let documents = json!([document(folders(sum, "({ width = 0 }) => width * 2"))]);
    let mut post = |caller: &Caller, route: &str, more: Value, acting: Option<&str>| {
        let mut body = more;
        body["documents"] = documents.clone();
        let mut headers = vec![("Content-Type".to_owned(), JSON.to_owned())];
        headers.extend(acting.map(|subject| ("Acting-For".to_owned(), subject.to_owned())));
        let request = HttpRequest {
            method: "POST".into(),
            path: format!("/namespaces/default/{route}"),
            query: String::new(),
            headers,
            body: Some(serde_json::to_vec(&body).expect("JSON")),
        };
        match runtime.http(Some(caller), &request, "r1") {
            Served::Response(response) => (response.status, response.json()),
            other => panic!("{other:?}"),
        }
    };
    let samples = json!([{"key": own, "fields": {"size": {"value": 8, "was": 4}}}]);
    let two = || json!({"sample": 2});
    let (status, plan) = post(&as_alice, "plan", two(), None);
    assert_eq!(status, 200, "{plan}");
    assert_eq!(plan["data"]["stale"][0]["samples"], samples, "{plan}");
    let (_, plan) = post(&as_bob, "plan", two(), None);
    assert_eq!(plan["data"]["stale"][0]["samples"], json!([]), "{plan}");
    for (route, bad) in [
        ("plan", json!({"renames": 3})),
        ("plan", json!({"sample": 21})),
        ("plan", json!({"sample": "2"})),
        ("publish", two()),
    ] {
        let (status, refused) = post(&as_alice, route, bad.clone(), None);
        assert_eq!(status, 400, "{route} {bad}: {refused}");
        assert_eq!(
            refused["code"], "invalid_argument",
            "{route} {bad}: {refused}"
        );
    }

    let run = Caller::new("run-1", Vec::<String>::new()).of_kind("agent");
    let (status, plan) = post(&run, "plan", json!({}), Some(&alice));
    assert_eq!(status, 200, "{plan}");
    let (status, refused) = post(&run, "plan", two(), Some(&alice));
    assert_eq!(status, 403, "{refused}");
    let allowed = Caller::new("run-1", ["actFor"]).of_kind("agent");
    let (status, plan) = post(&allowed, "plan", two(), Some(&alice));
    assert_eq!(status, 200, "{plan}");
    assert_eq!(plan["data"]["stale"][0]["samples"], samples, "{plan}");

    let arguments = |sample: i64| {
        let arguments = json!({"documents": documents, "sample": sample});
        arguments.as_object().cloned().expect("an object")
    };
    let mut call = |name: &str, sample: i64| {
        runtime
            .call_tool(&as_alice, name, &arguments(sample))
            .expect("the tools")
            .expect("the tool")
    };
    let plan = call("plan", 2).expect("the plan");
    assert_eq!(plan["stale"][0]["samples"], samples, "{plan}");
    for (name, sample) in [("plan", 0), ("publish", 2)] {
        let refused = call(name, sample).expect_err("no such sample");
        assert_eq!(refused.code, Code::InvalidArgument, "{refused:?}");
    }
}
