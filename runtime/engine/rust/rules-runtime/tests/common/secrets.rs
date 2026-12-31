//! A `Secret<T>` field in runtime mode, on each database: a write takes one,
//! and a formula or a behavior that would answer it is refused. No row a
//! request answers holds one, no filter, sort, group or total takes one, and
//! a revision keeps it, so that a restore puts it back, and answers it to
//! nobody. A publish with a plan made elsewhere is held to the same checks
//! as one the host plans.

use serde_json::{json, Value};
use superschematic_rules::Code;
use superschematic_rules_runtime::{Binaries, Planned, Publish, Runtime};

use super::formulas::{evaluator, field, formulas, id_of, required};
use super::{ask, create, document, host, key, ok, planned, Clock, Open};

/// The secret every scenario writes, which no answer may hold.
const PIN: &str = "pin-4711";

fn secret(name: &str) -> Value {
    let mut field = field(name, "string");
    field["secret"] = json!(true);
    field
}

fn to(name: &str, target: &str) -> Value {
    json!({"name": name, "typeRef": {"name": target}, "relation": {"type": target, "onDelete": "CASCADE"}})
}

/// A door with a secret PIN and its history, and the visits to it.
fn doors() -> Value {
    json!({
        "Door": {"name": "Door", "role": "DBTable",
            "behaviors": [{"name": "Revisions", "implements": true,
                "config": {"review": {"permission": "projects.finish"}}}],
            "fields": [key(), required("name", "string"), secret("pin"), field("deletedAt", "Temporal.DateTime")]},
        "Visit": {"name": "Visit", "role": "DBTable",
            "fields": [key(), field("note", "string"), to("door", "Door")]}
    })
}

/// An answer that holds no secret, and no field that is one.
fn kept(answer: Value) -> Value {
    let text = answer.to_string();
    assert!(!text.contains("4711"), "{text}");
    answer
}

fn operation(id: &str, name: &str, params: Value) -> Value {
    json!({"kind": "operation", "type": "Door", "id": id, "use": "Revisions", "operation": name, "params": params})
}

/// The PIN a door's row holds in the database, which no request answers.
fn stored(runtime: &mut Runtime) -> Option<String> {
    let read = "SELECT pin FROM door";
    match runtime.sqlite() {
        Some(conn) => conn
            .query_row(read, [], |row| row.get(0))
            .expect("the door"),
        #[cfg(feature = "postgres")]
        None => runtime
            .postgres_client()
            .expect("a client")
            .query_one(read, &[])
            .expect("the door")
            .get(0),
        #[cfg(not(feature = "postgres"))]
        None => unreachable!("a SQLite file"),
    }
}

/// Every request that answers a row leaves its secret out, and the writes
/// among them keep it.
pub fn no_row_answers_one(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock);
    runtime
        .publish(&Publish::of(vec![document(doors())]))
        .expect("the doors publish");
    let door = kept(create(
        &mut runtime,
        "Door",
        json!({"name": "front", "pin": PIN}),
    ));
    assert_eq!(door["name"], "front", "{door}");
    assert_eq!(door.get("pin"), None, "{door}");
    let id = id_of(&door);
    assert_eq!(stored(&mut runtime).as_deref(), Some(PIN));
    let one = |more: Value| {
        let mut request = json!({"type": "Door", "id": id});
        for (name, value) in more.as_object().into_iter().flatten() {
            request[name] = value.clone();
        }
        request
    };
    for request in [
        one(json!({"kind": "get"})),
        json!({"kind": "lookup", "type": "Door", "key": {"id": id}}),
        json!({"kind": "list", "type": "Door"}),
        one(json!({"kind": "update", "patch": {"name": "back"}})),
        one(json!({"kind": "update", "patch": {"pin": format!("{PIN}2")}})),
        json!({"kind": "batch", "items": [{"kind": "update", "type": "Door", "id": id, "patch": {"pin": PIN}}]}),
        one(json!({"kind": "delete"})),
        json!({"kind": "list", "type": "Door", "deleted": true}),
        one(json!({"kind": "restore"})),
    ] {
        let answer = kept(ok(&mut runtime, request.clone()));
        assert!(
            !answer.to_string().contains("\"pin\""),
            "{request}: {answer}"
        );
    }
    assert_eq!(stored(&mut runtime).as_deref(), Some(PIN));
}

/// A filter, a sort, a group and a total of a secret would each say what it
/// is, so each is refused, by a relation too; and a type says which of its
/// fields is one.
pub fn no_read_asks_about_one(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock);
    runtime
        .publish(&Publish::of(vec![document(doors())]))
        .expect("the doors publish");
    let door = id_of(&create(
        &mut runtime,
        "Door",
        json!({"name": "front", "pin": PIN}),
    ));
    create(&mut runtime, "Visit", json!({"note": "in", "doorId": door}));
    for request in [
        json!({"kind": "list", "type": "Door", "filter": {"pin": {"eq": PIN}}}),
        json!({"kind": "list", "type": "Door", "filter": {"anyOf": [{"pin": {"isNull": false}}]}}),
        json!({"kind": "list", "type": "Door", "filter": {"$query": [["pin", "eq", PIN]]}}),
        json!({"kind": "list", "type": "Visit", "filter": {"door": {"pin": {"ilike": "pin%"}}}}),
        json!({"kind": "list", "type": "Door", "sort": [{"field": "pin"}]}),
        json!({"kind": "aggregate", "type": "Door", "filter": {"pin": {"eq": PIN}}}),
        json!({"kind": "aggregate", "type": "Door", "groupBy": [{"field": "pin"}]}),
        json!({"kind": "aggregate", "type": "Door", "measures": [{"name": "most", "op": "max", "field": "pin"}]}),
        json!({"kind": "aggregate", "type": "Door", "measures": [{"name": "held", "op": "count", "field": "pin"}]}),
        json!({"kind": "lookup", "type": "Door", "key": {"pin": PIN}}),
    ] {
        let refused = ask(&mut runtime, request.clone()).expect_err("a secret");
        assert_eq!(
            refused.code,
            Code::InvalidArgument,
            "{request}: {refused:?}"
        );
        assert!(refused.message.contains("secret"), "{request}: {refused:?}");
        assert!(!refused.message.contains("4711"), "{request}: {refused:?}");
    }
    let described = ok(&mut runtime, json!({"kind": "describe", "type": "Door"}));
    let fields = described["fields"].as_array().expect("the fields");
    let named = |name: &str| {
        fields
            .iter()
            .find(|field| field["name"] == name)
            .unwrap_or_else(|| panic!("no {name}: {described}"))
    };
    let pin = named("pin");
    assert_eq!(
        (&pin["secret"], &pin["filter"], &pin["sorts"]),
        (&json!(true), &json!([]), &json!(false)),
        "{pin}"
    );
    assert_eq!(named("name").get("secret"), None);
}

/// A revision holds the secret as a change left it and a proposal the one it
/// would write. Neither is answered, a proposal names the field, and what a
/// restore puts back and an approval writes is in the row.
pub fn no_history_answers_one(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock);
    runtime
        .publish(&Publish::of(vec![document(doors())]))
        .expect("the doors publish");
    let id = id_of(&create(
        &mut runtime,
        "Door",
        json!({"name": "front", "pin": PIN}),
    ));
    let next = format!("{PIN}-next");
    ok(
        &mut runtime,
        json!({"kind": "update", "type": "Door", "id": id, "patch": {"pin": next}}),
    );
    let mut run = |name: &str, params: Value| kept(ok(&mut runtime, operation(&id, name, params)));
    let listed = run("listRevisions", json!({}));
    assert_eq!(
        listed["items"].as_array().map(Vec::len),
        Some(2),
        "{listed}"
    );
    assert_eq!(
        listed["items"][0]["data"],
        json!({"name": "front"}),
        "{listed}"
    );
    let one = run("getRevision", json!({"revision": 1}));
    assert_eq!(one["data"], json!({"name": "front"}), "{one}");
    let restored = run("restoreRevision", json!({"revision": 1}));
    assert_eq!(restored["fields"], json!(["pin"]), "{restored}");
    assert_eq!(stored(&mut runtime).as_deref(), Some(PIN));

    let mut run = |name: &str, params: Value| kept(ok(&mut runtime, operation(&id, name, params)));
    let patch = json!({"name": "back", "pin": next});
    let proposed = run("propose", json!({"patch": patch}));
    let shown = |proposal: &Value| {
        assert_eq!(proposal["patch"], json!({"name": "back"}), "{proposal}");
        assert_eq!(proposal["secrets"], json!(["pin"]), "{proposal}");
    };
    shown(&proposed);
    shown(&run("listProposals", json!({}))["items"][0]);
    shown(&run("approve", json!({"proposal": proposed["id"]})));
    assert_eq!(stored(&mut runtime), Some(next));
}

/// The plan of the documents made elsewhere while their secret was none,
/// beside the documents as they are.
fn planned_open(runtime: &Runtime, binaries: &Binaries, types: &Value) -> Publish {
    let mut open = types.clone();
    for field in open
        .as_object_mut()
        .into_iter()
        .flatten()
        .filter_map(|(_, held)| held["fields"].as_array_mut())
        .flatten()
    {
        if let Some(field) = field.as_object_mut() {
            field.remove("secret");
        }
    }
    let plan: Planned = planned(
        binaries,
        runtime.dialect().as_str(),
        &[document(open)],
        Value::Null,
    );
    let mut publish = Publish::of(vec![document(types.clone())]);
    publish.planned = Some(plan);
    publish
}

/// What the compiler refuses of a secret, a publish refuses with a plan it
/// did not ask the compiler for.
pub fn a_ready_made_plan_answers_none(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_formulas(evaluator());
    let table = |name: &str, behaviors: Value, fields: Value| json!({"name": name, "role": "DBTable", "behaviors": behaviors, "fields": fields});
    let door = || table("Door", json!([]), json!([key(), secret("pin")]));
    let sum = |from: &str| json!({"fields": {"shown": {"from": [from], "source": "(read) => Object.values(read)[0]"}}});
    let visit = |config: Value| {
        table(
            "Visit",
            json!([formulas(config)]),
            json!([key(), to("door", "Door"), field("shown", "string")]),
        )
    };
    let search = |mut searchable: Value| {
        searchable["queue"] = json!("Indexing");
        let mut page = table(
            "Page",
            json!([]),
            json!([
                key(),
                field("name", "string"),
                field("note", "string"),
                secret("pin")
            ]),
        );
        page["searchable"] = searchable;
        json!({"Page": page,
            "Indexing": {"name": "Indexing", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []}})
    };
    for (what, types) in [
        (
            "a path",
            json!({"Door": door(), "Visit": visit(sum("door.pin"))}),
        ),
        (
            "a tree's label",
            json!({"Page": table("Page",
                json!([{"name": "Tree", "implements": true, "config": {"parent": "parent", "order": "rank", "label": "pin", "maxDepth": 4}},
                    {"name": "Ordered", "field": "rank", "config": {"within": "parent"}}]),
                json!([key(), secret("pin"), {"name": "parent", "typeRef": {"name": "Page"}, "relation": {"type": "Page"}}]))}),
        ),
        (
            "a shared draft",
            json!({"Page": table("Page",
                json!([{"name": "Collaborative", "implements": true, "config": {"fields": ["pin"]}}]),
                json!([key(), secret("pin")]))}),
        ),
        (
            "a rollup",
            json!({
                "Door": table("Door",
                    json!([{"name": "Rollups", "implements": true, "config": {"rollups": {
                        "pins": {"schema": "Visit", "link": "door", "function": "countBy", "field": "pin"}}}}]),
                    json!([key()])),
                "Visit": table("Visit",
                    json!([{"name": "Constants", "implements": true, "config": {"fields": ["note"]}}]),
                    json!([key(), field("note", "string"), secret("pin"), to("door", "Door")]))}),
        ),
        ("a search's title", search(json!({"title": "pin"}))),
        (
            "a search's body",
            search(json!({"title": "name", "body": ["note", "pin"]})),
        ),
        (
            "a search's scope",
            search(json!({"title": "name", "scope": "pin"})),
        ),
    ] {
        let publish = planned_open(&runtime, binaries, &types);
        let refused = runtime
            .publish(&publish)
            .expect_err(&format!("{what} was published"));
        assert_eq!(refused.code, Code::InvalidSchema, "{what}: {refused:?}");
        assert!(refused.message.contains("secret"), "{what}: {refused:?}");
    }
}
