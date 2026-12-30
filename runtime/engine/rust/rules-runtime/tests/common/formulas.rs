//! Formulas in runtime mode (#1314, #1315): a host with an evaluator settles
//! the sources of a table's formulas in the transaction of each write, and
//! computes the rows again after a publish that moved a source; a server
//! that follows the publish settles by the new source; a source that would
//! not end is stopped and is the field's error; a running total settles down
//! its rows, a message a row; and a lookup reads no table that keeps an
//! audience.

use std::sync::Arc;
use std::time::Instant;

use serde_json::{json, Value};
use superschematic_formulas::{Evaluator, Options};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::Request;
use superschematic_rules_runtime::{Binaries, Drain, Publish, Runtime};

use super::{ask, create, document, host, ok, Clock, Open};

/// The evaluator every host of the scenarios shares, with a budget a debug
/// build works off at once.
pub(super) fn evaluator() -> Arc<Evaluator> {
    Arc::new(
        Evaluator::with(Options {
            steps: 2_000_000,
            ..Options::default()
        })
        .expect("the evaluator starts"),
    )
}

pub(super) fn publish(runtime: &mut Runtime, types: Value) -> Value {
    runtime
        .publish(&Publish::of(vec![document(types)]))
        .unwrap_or_else(|refusal| panic!("the publish was refused: {refusal:?}"))
}

pub(super) fn field(name: &str, type_name: &str) -> Value {
    json!({"name": name, "typeRef": {"name": type_name}})
}

pub(super) fn required(name: &str, type_name: &str) -> Value {
    json!({"name": name, "typeRef": {"name": type_name}, "required": true})
}

pub(super) fn formulas(config: Value) -> Value {
    let mut config = config;
    config["permission"] = json!("lines.compute");
    json!({"name": "Formulas", "implements": true, "config": config})
}

/// A Line whose total a source gives.
fn lines(source: &str) -> Value {
    json!({"Line": {"name": "Line", "role": "DBTable",
        "behaviors": [formulas(json!({"fields": {
            "total": {"from": ["quantity", "price"], "source": source}}}))],
        "fields": [super::key(), required("quantity", "number"), required("price", "number"), field("total", "number"),
            field("deletedAt", "Temporal.DateTime")]
    }})
}

const TIMES: &str = "({ quantity, price }) => quantity * price";
const TAXED: &str = "({ quantity, price }) => quantity * price * 2";

pub(super) fn id_of(row: &Value) -> String {
    row["id"].as_str().expect("a key").to_owned()
}

fn get(runtime: &mut Runtime, type_name: &str, id: &str) -> Value {
    ok(runtime, json!({"kind": "get", "type": type_name, "id": id}))
}

/// A publish that gives a source is refused with no evaluator, and with one
/// that refuses the source; a write's answer holds what the source gives;
/// one that never ends is its field's error, and the host serves on; and a
/// host with no evaluator does not serve the database.
pub fn sources(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut plain = host(open, binaries, &clock);
    let refused = plain
        .publish(&Publish::of(vec![document(lines(TIMES))]))
        .expect_err("no evaluator");
    assert!(
        refused.message.contains("this host has no evaluator"),
        "{refused:?}"
    );

    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let refused = runtime
        .publish(&Publish::of(vec![document(lines("({ quantity }) => {"))]))
        .expect_err("a source that does not compile");
    assert!(
        refused.message.contains("total's source is refused"),
        "{refused:?}"
    );
    publish(&mut runtime, lines(TIMES));

    let line = create(&mut runtime, "Line", json!({"quantity": 3, "price": 4.5}));
    assert_eq!(line["total"], json!(13.5), "{line}");
    let id = id_of(&line);
    assert_eq!(get(&mut runtime, "Line", &id)["total"], json!(13.5));
    let line = ok(
        &mut runtime,
        json!({"kind": "update", "type": "Line", "id": id, "patch": {"quantity": 4}}),
    );
    assert_eq!(line["total"], json!(18));
    let batch = ok(
        &mut runtime,
        json!({"kind": "batch", "items": [
            {"kind": "create", "type": "Line", "data": {"quantity": 1, "price": 2}},
            {"kind": "update", "type": "Line", "id": id, "patch": {"price": 1}}
        ]}),
    );
    assert_eq!(batch["results"][0]["total"], json!(2), "{batch}");
    assert_eq!(batch["results"][1]["total"], json!(4), "{batch}");

    // A restore that moves an input answers with what the source gives.
    ok(
        &mut runtime,
        json!({"kind": "delete", "type": "Line", "id": id}),
    );
    let line = ok(
        &mut runtime,
        json!({"kind": "restore", "type": "Line", "id": id, "patch": {"price": 5}}),
    );
    assert_eq!(line["total"], json!(20), "{line}");
    assert_eq!(get(&mut runtime, "Line", &id)["total"], json!(20));

    publish(
        &mut runtime,
        lines("({ quantity, price }) => { while (quantity > 9) {} return quantity * price; }"),
    );
    let started = Instant::now();
    let line = create(&mut runtime, "Line", json!({"quantity": 10, "price": 1}));
    assert!(line.get("total").is_none_or(Value::is_null), "{line}");
    assert_eq!(
        line["formulasErrors"]["total"]["class"], "timeout",
        "{line}"
    );
    assert!(started.elapsed().as_secs() < 20, "the source ran on");
    let line = create(&mut runtime, "Line", json!({"quantity": 5, "price": 2}));
    assert_eq!(line["total"], json!(10));

    let refused = ask(&mut plain, json!({"kind": "list", "type": "Line"}))
        .expect_err("the published source needs an evaluator");
    assert!(
        refused.message.contains("this host has no evaluator"),
        "{refused:?}"
    );
}

/// A source with a type error is refused at a publish and at its plan, as
/// one that does not compile is: the field, why, and where in the source. One
/// that does not compile is refused once, in the evaluator's words. What a
/// source is held to is what this host hands it: the text of a date-time and
/// a decimal as a number. A date-time it gives is text too, held as the row
/// gives one, and text that is none fails its field alone. So does a
/// fraction given for a scalar of whole numbers, whose column holds none.
pub fn source_types(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let stays = |label: &str, cost: &str| {
        let mut stays = document(json!({"Stay": {"name": "Stay", "role": "DBTable",
            "behaviors": [
                {"name": "Constants", "implements": true, "config": {"fields": ["room"]}},
                formulas(json!({"fields": {
                    "label": {"from": ["at", "nights"], "source": label},
                    "noon": {"from": ["at"], "source": "({ at }) => `${at.slice(0, 10)}T12:00+01:00`"},
                    "fee": {"from": ["rate", "nights"], "source": "({ rate, nights = 1 }) => rate * nights"},
                    "share": {"from": ["rate"], "source": "({ rate }) => rate"},
                    "roomAt": {"from": ["room"], "source": "({ room = '' }) => room"},
                    "cost": {"from": ["rate", "nights"], "source": cost}}}))],
            "fields": [super::key(), required("at", "Temporal.DateTime"), required("rate", "Generic.Decimal"),
                field("nights", "number"), field("room", "string"), field("label", "string"), field("cost", "number"),
                field("noon", "Temporal.DateTime"), field("roomAt", "Temporal.DateTime"),
                field("fee", "Finance.Money"), field("share", "Finance.Money")]
        }}));
        stays["scalars"]["Generic.Decimal"] = json!({"name": "Generic.Decimal", "languagePrimitive": "number", "typeMappings": {"sql": "NUMERIC"}});
        stays["scalars"]["Finance.Money"] = json!({"name": "Finance.Money", "languagePrimitive": "number", "typeMappings": {"sql": "BIGINT", "json_schema": "integer"}});
        Publish::of(vec![stays])
    };
    let (label, cost) = (
        "({ at }) => at.slice(0, 10)",
        "({ rate, nights = 1 }) => rate * nights",
    );
    let message = "type Stay: behavior Formulas config: fields: cost's source is refused: line 2, column 10: 'nights' is possibly 'undefined'.";
    let wrong = stays(label, "({ rate, nights }) =>\n  rate * nights");
    for refused in [
        runtime.plan(&wrong).expect_err("its plan"),
        runtime.publish(&wrong).expect_err("its publish"),
    ] {
        assert_eq!(refused.code, Code::InvalidSchema, "{refused:?}");
        assert_eq!(refused.class, "SchemaDocumentError");
        assert_eq!(refused.message, message);
        let details = refused.details.expect("the issue");
        assert_eq!(
            details["issues"],
            json!([{"use": "Formulas", "index": 1, "behavior": "Formulas", "kind": "rule", "path": "/config", "message": message}])
        );
    }

    let broken = runtime
        .publish(&stays("({ at }) => at.nights", "({ rate }) => {"))
        .expect_err("a source that does not compile");
    assert!(
        broken.message.starts_with(
            "type Stay: behavior Formulas config: fields: cost's source is refused: SyntaxError"
        ),
        "{broken:?}"
    );
    assert_eq!(
        broken.message.matches("is refused").count(),
        1,
        "{broken:?}"
    );
    let plain = host(open, binaries, &clock)
        .publish(&wrong)
        .expect_err("no evaluator");
    assert!(
        plain.message.contains("this host has no evaluator"),
        "{plain:?}"
    );

    runtime
        .publish(&stays(label, cost))
        .expect("both are right");
    let stay = create(
        &mut runtime,
        "Stay",
        json!({"at": "2026-03-04T05:06:07.000Z", "rate": 12.5, "nights": 2, "room": "blue"}),
    );
    for stay in [stay.clone(), get(&mut runtime, "Stay", &id_of(&stay))] {
        assert_eq!(stay["label"], "2026-03-04", "{stay}");
        assert_eq!(stay["cost"], json!(25), "{stay}");
        assert_eq!(stay["noon"], "2026-03-04T11:00:00.000Z", "{stay}");
        assert_eq!(stay["roomAt"], Value::Null, "{stay}");
        assert_eq!(stay["fee"], json!(25), "{stay}");
        assert_eq!(stay["share"], Value::Null, "{stay}");
        assert_eq!(stay["formulasStale"], json!([]), "{stay}");
        assert_eq!(
            stay["formulasErrors"],
            json!({
                "roomAt": {"class": "invalid", "message": "expected a date-time of a year from 1 to 9999"},
                "share": {"class": "invalid", "message": "expected an integer"}
            }),
            "{stay}"
        );
    }
}

/// An object and a list reach a source as such on every store, from the row,
/// from a linked row and from a set's: SQLite keeps each as text, which this
/// host reads by the document's type before the core sees it (#1314).
pub fn objects_and_lists(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let to = |name: &str, target: &str| json!({"name": name, "typeRef": {"name": target}, "relation": {"type": target, "onDelete": "CASCADE"}});
    let beds = json!({"name": "beds", "typeRef": {"name": "number", "isArray": true}});
    publish(
        &mut runtime,
        json!({
            "Address": {"name": "Address", "role": "EmbeddedStruct", "jsonField": true, "fields": [field("city", "string"), field("no", "number")]},
            "Hotel": {"name": "Hotel", "role": "DBTable", "fields": [super::key(), field("address", "Address")]},
            "Extra": {"name": "Extra", "role": "DBTable",
                "behaviors": [{"name": "Constants", "implements": true, "config": {"fields": ["note"]}}],
                "fields": [super::key(), to("stay", "Stay"), field("from", "Address"), field("note", "string")]},
            "Stay": {"name": "Stay", "role": "DBTable",
                "behaviors": [formulas(json!({
                    "sets": {"extras": {"schema": "Extra", "link": "stay", "fields": ["from"]}},
                    "fields": {
                        "own": {"from": ["home", "beds"], "source": "({ home, beds = [] }) => `${home?.city} ${beds.length}`"},
                        "linked": {"from": ["hotel.address"], "source": "row => row['hotel.address']?.city"},
                        "listed": {"from": ["extras"], "source": "({ extras }) => extras.map(extra => extra.from?.city).join()"}}}))],
                "fields": [super::key(), to("hotel", "Hotel"), field("home", "Address"), beds,
                    field("own", "string"), field("linked", "string"), field("listed", "string")]}
        }),
    );
    let hotel = create(&mut runtime, "Hotel", json!({"address": {"city": "Oslo"}}));
    let stay = create(
        &mut runtime,
        "Stay",
        json!({"hotelId": id_of(&hotel), "home": {"city": "Bergen", "no": 7}, "beds": [1, 2, 3]}),
    );
    create(
        &mut runtime,
        "Extra",
        json!({"stayId": id_of(&stay), "from": {"city": "Voss"}}),
    );
    while runtime.is_recalculating("") {
        runtime.run_due().expect("a pass");
    }
    let stay = get(&mut runtime, "Stay", &id_of(&stay));
    assert_eq!(stay["own"], "Bergen 3", "{stay}");
    assert_eq!(stay["linked"], "Oslo", "{stay}");
    assert_eq!(stay["listed"], "Voss", "{stay}");
    // A jsonb column gives an object's members in an order of its own.
    assert_eq!(stay["formulasStale"], json!([]), "{stay}");
}

/// A publish that moves a source answers first. The host that published
/// computes the rows again a page a pass, and another server settles by the
/// new source from its next request.
pub fn a_moved_source(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let evaluator = evaluator();
    let mut runtime = host(open, binaries, &clock)
        .with_formulas(evaluator.clone())
        .with_drain(Drain::WhenAsked);
    let mut other = host(open, binaries, &clock)
        .with_formulas(evaluator)
        .with_drain(Drain::WhenAsked);
    publish(&mut runtime, lines(TIMES));
    while runtime.is_recalculating("") {
        runtime.run_due().expect("a pass over no row");
    }
    let mut ids = Vec::new();
    for quantity in 0..120 {
        let line = create(
            &mut other,
            "Line",
            json!({"quantity": quantity, "price": 1}),
        );
        assert_eq!(line["total"], json!(quantity));
        ids.push(id_of(&line));
    }

    let moved = publish(&mut runtime, lines(TAXED));
    assert_eq!(moved["migrated"], false, "a source moves no table: {moved}");
    assert_eq!(moved["stale"][0]["fields"], json!(["total"]), "{moved}");
    assert!(runtime.is_recalculating(""));
    let line = create(&mut other, "Line", json!({"quantity": 7, "price": 1}));
    assert_eq!(line["total"], json!(14), "the server that follows");
    let line = ok(
        &mut other,
        json!({"kind": "update", "type": "Line", "id": ids[119], "patch": {"price": 3}}),
    );
    assert_eq!(line["total"], json!(714));

    let again = |runtime: &mut Runtime| {
        ids.iter()
            .enumerate()
            .take(119)
            .filter(|(at, id)| get(runtime, "Line", id)["total"] == json!(2 * at))
            .count()
    };
    runtime.run_due().expect("the first pass");
    let first = again(&mut runtime);
    assert!((90..=101).contains(&first), "one page a pass, not {first}");
    assert!(runtime.is_recalculating(""));
    runtime.run_due().expect("the second pass");
    assert_eq!(again(&mut runtime), 119);
    while runtime.is_recalculating("") {
        runtime.run_due().expect("a last pass");
    }

    // The other server finds nothing left to compute.
    let left = other.recalculate("", "Line").expect("it may read them");
    assert_eq!((left.rows, left.settled), (0, 0), "{left:?}");
}

/// A Sheet's Rows with a running total over the row before, priced from a
/// Rate their code finds.
fn sheets(rate_audience: Option<Value>) -> Value {
    let mut rate = json!({"name": "Rate", "role": "DBTable",
        "behaviors": [{"name": "Constants", "implements": true, "config": {"fields": ["kind"]}}],
        "fields": [super::key(), field("kind", "string"),
            {"name": "code", "typeRef": {"name": "string"}, "required": true, "unique": true},
            field("unit", "number"), field("owner", "string")]});
    if let Some(audience) = rate_audience {
        rate["audience"] = audience;
    }
    json!({"Rate": rate,
        "Row": {"name": "Row", "role": "DBTable",
            "behaviors": [
                {"name": "Ordered", "field": "rank", "config": {"within": "sheet"}},
                formulas(json!({
                    "lookups": {"rate": {"schema": "Rate", "key": {"code": "code"}}},
                    "before": {"previous": "rank"},
                    "fields": {
                        "net": {"from": ["amount", "rate.unit"], "source": "({ amount, 'rate.unit': unit }) => amount * (unit ?? 1)"},
                        "running": {"from": ["net", "previous.running"], "source": "row => row.net + (row['previous.running'] ?? 0)"}
                    }}))],
            "fields": [super::key(), field("sheet", "string"), field("code", "string"),
                required("amount", "number"), field("net", "number"), field("running", "number")]
    }})
}

/// The rows of a running total settle in order and in two messages a row,
/// the one of the write that finds it stale and the one of its settle; and
/// a message of another table queued meanwhile runs in its turn, not after
/// them.
pub fn a_running_total(open: Open<'_>, binaries: &Binaries, rows: usize) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock)
        .with_formulas(evaluator())
        .with_drain(Drain::WhenAsked);
    let planned = runtime
        .plan(&Publish::of(vec![document(sheets(None))]))
        .expect("the plan");
    // The migration adds the indexes a build adds: the order of the rows a
    // formula reads the one before in, and the fields a lookup's key is
    // taken from.
    for columns in ["(sheet, rank)", "(code)"] {
        assert!(
            planned["steps"].as_array().is_some_and(|steps| steps
                .iter()
                .map(|step| step.to_string().replace(['"', '\\'], ""))
                .any(|step| step.contains("CREATE INDEX") && step.contains(columns))),
            "no index on {columns}: {}",
            planned["steps"]
        );
    }
    publish(&mut runtime, sheets(None));
    let rate = id_of(&create(
        &mut runtime,
        "Rate",
        json!({"code": "a", "unit": 2}),
    ));
    let mut ids = Vec::new();
    for _ in 0..rows / 100 {
        let items: Vec<Value> = (0..100)
            .map(
                |_| json!({"kind": "create", "type": "Row", "data": {"sheet": "one", "amount": 1}}),
            )
            .collect();
        let made = ok(&mut runtime, json!({"kind": "batch", "items": items}));
        ids.extend(made["results"].as_array().unwrap().iter().map(id_of));
    }
    let drain = |runtime: &mut Runtime| {
        let mut ran = Vec::new();
        loop {
            let pass = runtime.run_due().expect("the queues run");
            if pass.is_empty() {
                return ran;
            }
            for one in pass {
                one.outcome
                    .as_ref()
                    .unwrap_or_else(|refusal| panic!("{:?} was refused: {refusal:?}", one.request));
                ran.push(one.request);
            }
        }
    };
    drain(&mut runtime);
    for (at, id) in ids.iter().enumerate().step_by(111) {
        assert_eq!(
            get(&mut runtime, "Row", id)["running"],
            json!(at + 1),
            "row {at}"
        );
    }

    // A write of the first row moves every total after it.
    let row = ok(
        &mut runtime,
        json!({"kind": "update", "type": "Row", "id": ids[0], "patch": {"amount": 11}}),
    );
    assert_eq!(row["running"], json!(11));
    assert_eq!(get(&mut runtime, "Row", &ids[1])["running"], json!(2));
    let other = create(
        &mut runtime,
        "Row",
        json!({"sheet": "two", "amount": 3, "code": "a"}),
    );
    assert_eq!(other["running"], json!(6));
    ok(
        &mut runtime,
        json!({"kind": "update", "type": "Rate", "id": rate, "patch": {"unit": 5}}),
    );
    let ran = drain(&mut runtime);
    assert!(
        ran.len() <= 2 * rows + 50,
        "{} messages settled {rows} rows",
        ran.len()
    );
    let of_rate = ran
        .iter()
        .position(
            |request| matches!(request, Request::Change { type_name, .. } if type_name == "Rate"),
        )
        .expect("the rate's message");
    assert!(of_rate < 10, "the rate's message waited for {of_rate}");
    for (at, id) in ids.iter().enumerate().skip(1).step_by(111) {
        assert_eq!(
            get(&mut runtime, "Row", id)["running"],
            json!(at + 11),
            "row {at}"
        );
    }
    assert_eq!(
        get(&mut runtime, "Row", &ids[rows - 1])["running"],
        json!(rows + 10)
    );
    let other = get(&mut runtime, "Row", &id_of(&other));
    assert_eq!((&other["net"], &other["running"]), (&json!(15), &json!(15)));
}

/// A lookup of a table that declares an audience is refused, and so is an
/// audience a table a lookup reads takes on later.
pub fn a_lookup_keeps_to_tables_without_an_audience(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let audience = json!({"owner": "owner", "default": "private"});
    let private = Publish::of(vec![document(sheets(Some(audience)))]);
    let refused = runtime.publish(&private).expect_err("a private rate");
    assert!(refused.message.contains("audience"), "{refused:?}");
    publish(&mut runtime, sheets(None));
    let row = create(&mut runtime, "Row", json!({"sheet": "one", "amount": 2}));
    assert_eq!(row["running"], json!(2));
    let refused = runtime.publish(&private).expect_err("it is looked up");
    assert_ne!(refused.code, Code::Internal, "{refused:?}");
    assert!(refused.message.contains("audience"), "{refused:?}");
    let row = create(&mut runtime, "Row", json!({"sheet": "one", "amount": 3}));
    assert_eq!(row["running"], json!(5), "the version before serves on");
}

/// A set's `where` over a relation follows what the set reads: the rows are
/// counted whoever reads the folder, and a caller cannot place a row under
/// an account it may not see to learn what the account holds, since the
/// write of the relation is refused.
pub fn a_sets_path_reads_what_the_set_reads(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let to = |name: &str, target: &str| json!({"name": name, "typeRef": {"name": target}, "relation": {"type": target, "onDelete": "CASCADE"}});
    publish(
        &mut runtime,
        json!({
            "Account": {"name": "Account", "role": "DBTable",
                "audience": {"owner": "owner", "default": "private"},
                "fields": [super::key(), field("tier", "string"),
                    {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}]},
            "Paper": {"name": "Paper", "role": "DBTable",
                "behaviors": [{"name": "Ordered", "field": "place", "config": {}}],
                "fields": [super::key(), to("folder", "Folder"), to("account", "Account")]},
            "Folder": {"name": "Folder", "role": "DBTable",
                "behaviors": [formulas(json!({
                    "sets": {"gold": {"schema": "Paper", "link": "folder", "fold": "count",
                        "where": {"account.tier": "gold"}}},
                    "fields": {"golds": {"from": ["gold"], "source": "({ gold }) => gold"}}}))],
                "fields": [super::key(), field("golds", "number")]}
        }),
    );
    let person = |n: u128| {
        let id = format!("00000000-0000-4000-8000-{n:012}");
        (id.clone(), Caller::new(id, Vec::<String>::new()))
    };
    let ((alice, as_alice), (_, as_bob)) = (person(1), person(2));
    let folder = id_of(&create(&mut runtime, "Folder", json!({})));
    let mut make = |by: &Caller, type_name: &str, data: Value| {
        runtime.answer(
            by,
            &json!({"kind": "create", "type": type_name, "data": data}),
        )
    };
    let account = make(
        &as_alice,
        "Account",
        json!({"tier": "gold", "owner": alice}),
    )
    .expect("alice's account");
    let paper = json!({"folderId": folder, "accountId": account["id"]});
    let refused = make(&as_bob, "Paper", paper.clone()).expect_err("an account bob may not see");
    assert_ne!(refused.code, Code::Internal, "{refused:?}");
    make(&as_alice, "Paper", paper).expect("alice's paper");
    runtime.run_due().expect("the queues run");
    for reader in [&as_alice, &as_bob] {
        let read = json!({"kind": "get", "type": "Folder", "id": folder});
        let read = runtime.answer(reader, &read).expect("the folder");
        assert_eq!(read["golds"], json!(1), "{read}");
    }
}
