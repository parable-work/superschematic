//! Runtime mode serves the search a build serves over its `@searchable`
//! tables (D155, #1325): the answers a compiled server gives for the same
//! rows and callers (`search_access_parity.json`, which the generator's
//! Rust tests ask too), an index the background keeps, and no word of a
//! row a caller may not read.

use std::collections::BTreeMap;

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::access::{system_caller, Policy};
use superschematic_rules_runtime::{Binaries, Drain, Publish, Runtime};

use super::audience::{create, does, fixture, host, http, named, of, refused, text, update, uuid};
use super::{document, key, Clock, Open};

const PARITY: &str =
    include_str!("../../../../../../internal/generator/testdata/search_access_parity.json");

const NOW: &str = "2026-01-02T03:04:05.000Z";

fn person(n: u128) -> Caller {
    Caller::new(uuid(n), Vec::<String>::new())
}

fn search(q: &str) -> Value {
    json!({"kind": "search", "q": q})
}

/// The keys a search finds, with its total, its pages' count held to it.
fn found(runtime: &mut Runtime, caller: &Caller, request: Value) -> Vec<String> {
    let answer = does(runtime, caller, request.clone());
    let keys: Vec<String> = answer["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|hit| text(&hit["key"]))
        .collect();
    assert_eq!(answer["total"], keys.len(), "{request}: {answer}");
    keys
}

/// The compiled repositories' answers for the same rows and callers.
pub fn answers_as_a_compiled_server(open: Open<'_>, binaries: &Binaries) {
    let table: Value = serde_json::from_str(PARITY).expect("the table");
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock);
    // The types the rows are of: a list of another table's rows as a field,
    // which Contract holds, is no field runtime mode serves.
    let mut records = fixture(binaries, "fixture-search-db/src/records.schema.ts");
    records["types"]
        .as_object_mut()
        .expect("types")
        .retain(|name, _| {
            ["Folder", "Document", "Note", "SearchIndexing"].contains(&name.as_str())
        });
    runtime
        .publish(&Publish::of(vec![records]))
        .expect("the records publish");
    let mut names: BTreeMap<String, String> = table["callers"]
        .as_object()
        .expect("callers")
        .iter()
        .map(|(name, n)| (name.clone(), uuid(n.as_u64().expect("a number").into())))
        .collect();
    let caller = |names: &BTreeMap<String, String>, name: &Value| match text(name).as_str() {
        "system" => system_caller(),
        name => Caller::new(names[name].clone(), Vec::<String>::new()),
    };
    for row in table["rows"].as_array().expect("rows") {
        let by = caller(&names, &row["as"]);
        let of_type = text(&row["table"]);
        let mut data = named(&row["row"], &names);
        // What a compiled repository stamps, a runtime's writer says (D117).
        if of_type != "Note" {
            data["createdAt"] = json!(NOW);
        }
        if of_type == "Document" {
            data["createdBy"] = json!(of(&by));
        }
        let key = text(&does(&mut runtime, &by, create(&of_type, data))["id"]);
        if row["deleted"] == true {
            does(
                &mut runtime,
                &by,
                json!({"kind": "delete", "type": of_type, "id": key}),
            );
        }
        names.insert(text(&row["name"]), key);
    }
    let asked = |given: &Value| {
        let mut request = given.clone();
        request["kind"] = json!("search");
        request
    };
    for case in table["searches"].as_array().expect("searches") {
        let answer = does(
            &mut runtime,
            &caller(&names, &case["as"]),
            asked(&case["request"]),
        );
        let mut hits: Vec<Value> = answer["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|hit| json!([hit["table"], hit["key"], hit["matched"]]))
            .collect();
        let mut wanted = named(&case["found"], &names)
            .as_array()
            .expect("found")
            .clone();
        if case["anyOrder"] == true {
            hits.sort_by_key(Value::to_string);
            wanted.sort_by_key(Value::to_string);
        }
        assert_eq!(hits, wanted, "{case}");
        assert_eq!(
            (&answer["total"], answer["more"] == true),
            (&case["total"], case["more"] == true),
            "{case}"
        );
    }
    for case in table["refused"].as_array().expect("refused") {
        let refusal = refused(
            &mut runtime,
            &caller(&names, &case["as"]),
            asked(&case["request"]),
        );
        assert_eq!(refusal.code, Code::InvalidArgument, "{case}: {refusal:?}");
    }
}

/// A shelf and the cards in it: a card's audience is its shelf's unless it
/// has its own, and `Note` is a type with none.
fn library(searchable: bool, note: Option<Value>) -> Value {
    let field = |name: &str, of: &str| json!({"name": name, "typeRef": {"name": of}});
    let mut types = json!({
        "Shelf": {"name": "Shelf", "role": "DBTable", "audience": {"owner": "owner"}, "fields": [
            key(), field("owner", "Identity.UUID"), field("name", "string")]},
        "Card": {"name": "Card", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "shelf"}, "fields": [
            key(), field("owner", "Identity.UUID"), field("title", "string"), field("body", "string"),
            {"name": "shelf", "typeRef": {"name": "Shelf"}, "relation": {"type": "Shelf"}}]},
        "Note": {"name": "Note", "role": "DBTable", "fields": [
            key(), field("title", "string"), field("body", "string")]}
    });
    if searchable {
        types["Indexing"] = json!({"name": "Indexing", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []});
        types["Card"]["searchable"] =
            json!({"title": "title", "body": ["body"], "queue": "Indexing"});
    }
    if let Some(note) = note {
        types["Note"]["searchable"] = note;
    }
    document(types)
}

fn noted() -> Option<Value> {
    Some(json!({"title": "title", "queue": "Indexing"}))
}

fn publish(runtime: &mut Runtime, document: Value) {
    let mut publish = Publish::of(vec![document]);
    let plan = runtime.plan(&publish).expect("a plan");
    for hazard in plan["hazards"].as_array().expect("hazards") {
        publish = publish.allow(text(&hazard["id"]));
    }
    runtime.publish(&publish).expect("a publish");
}

/// An environment whose owner holds a shelf its reader reads, a card of it
/// that follows the shelf, one of its own the reader does not read, and a
/// note anyone reads; none is indexed yet.
fn oaks(
    open: Open<'_>,
    binaries: &Binaries,
    clock: &Clock,
) -> (Runtime, String, String, String, String) {
    let mut runtime = host(open, binaries, clock).with_drain(Drain::WhenAsked);
    publish(&mut runtime, library(true, noted()));
    let (owner, reader) = (person(1), person(2));
    let mut make = |type_name: &str, mut data: Value| {
        if type_name != "Note" {
            data["owner"] = json!(of(&owner));
        }
        text(&does(&mut runtime, &owner, create(type_name, data))["id"])
    };
    let shelf = make(
        "Shelf",
        json!({"name": "s", "audience": "named", "audienceNamed": [of(&reader)]}),
    );
    let shared = make(
        "Card",
        json!({"title": "Oak table", "body": "seats six", "shelfId": shelf}),
    );
    let kept = make(
        "Card",
        json!({"title": "Oak oak oak", "body": "oak", "shelfId": shelf, "audience": "private"}),
    );
    let note = make("Note", json!({"title": "Oak note"}));
    (runtime, shelf, shared, kept, note)
}

/// No path of a search says anything of a row its caller may not read: the
/// hits, the total, the pages and the places, over the kinds, the route and
/// the tool, for a person, a team, an agent run and whom it acts for.
pub fn a_search_holds_every_row(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let (mut runtime, shelf, shared, kept, note) = oaks(open, binaries, &clock);
    let (owner, reader, stranger) = (person(1), person(2), person(3));
    // Before the background has run no one finds a row, and after it each
    // caller finds its own, ranked and counted without the rest.
    assert!(found(&mut runtime, &reader, search("oak")).is_empty());
    runtime.run_due().expect("the background");
    let cards = |q: &str| json!({"kind": "search", "q": q, "tables": ["Card"]});
    assert_eq!(found(&mut runtime, &owner, cards("oak")).len(), 2);
    assert_eq!(
        found(&mut runtime, &reader, cards("oak")),
        [shared.as_str()]
    );
    assert!(found(&mut runtime, &stranger, cards("oak")).is_empty());
    assert_eq!(
        found(&mut runtime, &stranger, search("oak")),
        [note.as_str()]
    );
    let first = does(
        &mut runtime,
        &reader,
        json!({"kind": "search", "q": "oak", "tables": ["Card"], "limit": 1}),
    );
    assert_eq!(
        (&first["items"][0]["place"], &first["more"], &first["total"]),
        (&json!(1), &json!(false), &json!(1))
    );
    assert!(!first.to_string().contains(&kept));
    assert_eq!(found(&mut runtime, &system_caller(), cards("oak")).len(), 2);

    // The route and the tool answer the same.
    let page = http(
        &mut runtime,
        &reader,
        ("GET", "/search?q=oak&tables=Card,Note"),
        None,
        &[],
    )
    .json();
    assert_eq!(page["data"]["total"], 2, "{page}");
    let bad = http(
        &mut runtime,
        &reader,
        ("GET", "/search?q=oak&limit=x"),
        None,
        &[],
    );
    assert_eq!(bad.status, 400);
    let arguments = json!({"q": "oak", "tables": ["Card"]});
    let mut called = |caller: &Caller| {
        runtime
            .call_tool(caller, "search", arguments.as_object().expect("arguments"))
            .expect("a call")
            .expect("the tool")
            .expect("an answer")["total"]
            .clone()
    };
    assert_eq!((called(&reader), called(&stranger)), (json!(1), json!(0)));

    // A team's name reaches a row through its members, and an agent run
    // reads as whom it acts for, where the row lets an agent in.
    let team = uuid(9);
    does(
        &mut runtime,
        &owner,
        update(
            "Shelf",
            &shelf,
            json!({"audienceNamed": [of(&reader), team]}),
        ),
    );
    let mut member = person(4);
    member.teams = vec![team];
    assert_eq!(
        found(&mut runtime, &member, cards("oak")),
        [shared.as_str()]
    );
    let mut run = Caller::new("run-1", ["actFor"]);
    run.kind = Some("agent".to_owned());
    assert!(found(&mut runtime, &run, cards("oak")).is_empty());
    let as_reader = [("Acting-For", of(&reader))];
    let total = |runtime: &mut Runtime, run: &Caller| {
        http(
            runtime,
            run,
            ("GET", "/search?q=oak&tables=Card"),
            None,
            &as_reader,
        )
        .json()["data"]["total"]
            .clone()
    };
    assert_eq!(total(&mut runtime, &run), 1);
    does(
        &mut runtime,
        &owner,
        update("Card", &shared, json!({"agentAccess": "none"})),
    );
    assert_eq!(total(&mut runtime, &run), 0);
    // One without leave to say whom it acts for is refused.
    let mut unnamed = Caller::new("run-2", Vec::<String>::new());
    unnamed.kind = Some("agent".to_owned());
    let refusal = http(
        &mut runtime,
        &unnamed,
        ("GET", "/search?q=oak"),
        None,
        &as_reader,
    );
    assert_eq!(refusal.status, 403);
    drop(runtime);

    // The policy answers for a type before its rows: one a caller may not
    // read is left out of the search and of its count, and a search of no
    // type a caller may read is no tool of theirs.
    let policy = |rules: Value| Policy::from_json(&rules).expect("a policy");
    let mut runtime = host(open, binaries, &clock).with_policy(policy(json!({"rules": [
        {"schema": "Card", "subject": of(&stranger), "allow": false},
        {"allow": true}]})));
    assert_eq!(found(&mut runtime, &stranger, search("oak")), [note]);
    assert!(found(&mut runtime, &stranger, cards("oak")).is_empty());
    assert_eq!(found(&mut runtime, &reader, search("oak")).len(), 2);
    let mut runtime = host(open, binaries, &clock).with_policy(policy(json!({"rules": [
        {"action": "read", "subject": of(&stranger), "allow": false},
        {"allow": true}]})));
    let mut offered = |caller: &Caller| {
        runtime
            .tools(caller)
            .expect("the tools")
            .iter()
            .any(|entry| entry["tool"]["name"] == "search")
    };
    assert!(offered(&reader) && !offered(&stranger));
}

/// The row's own audience is asked, not the index's copy of it, and a row
/// whose text waits to be indexed is given to no caller an audience holds.
pub fn a_search_follows_the_row_and_not_the_index(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let (mut runtime, shelf, shared, kept, _) = oaks(open, binaries, &clock);
    let (owner, reader, stranger) = (person(1), person(2), person(3));
    let cards = |q: &str| json!({"kind": "search", "q": q, "tables": ["Card"]});
    runtime.run_due().expect("the background");
    assert_eq!(
        found(&mut runtime, &reader, cards("oak")),
        [shared.as_str()]
    );

    // An audience that changes after a row was indexed holds at once, both
    // ways, with no background between.
    does(
        &mut runtime,
        &owner,
        update("Shelf", &shelf, json!({"audience": "private"})),
    );
    assert!(found(&mut runtime, &reader, cards("oak")).is_empty());
    does(
        &mut runtime,
        &owner,
        update("Shelf", &shelf, json!({"audience": "everyone"})),
    );
    assert_eq!(
        found(&mut runtime, &stranger, cards("oak")),
        [shared.as_str()]
    );

    // Text a row held before it was shared is no one's to find: until the
    // row is indexed again only the system is given it.
    let two = json!({"title": "Pine", "body": "pine", "audience": "everyone"});
    does(&mut runtime, &owner, update("Card", &kept, two));
    for caller in [&owner, &stranger] {
        assert_eq!(found(&mut runtime, caller, cards("oak")), [shared.as_str()]);
    }
    assert_eq!(found(&mut runtime, &system_caller(), cards("oak")).len(), 2);
    runtime.run_due().expect("the background");
    assert_eq!(
        found(&mut runtime, &stranger, cards("pine")),
        [kept.as_str()]
    );

    // A row that is gone is found by no one, at once.
    does(
        &mut runtime,
        &owner,
        json!({"kind": "delete", "type": "Card", "id": kept}),
    );
    assert!(found(&mut runtime, &system_caller(), cards("pine")).is_empty());
}

/// A table with rows that becomes searchable is indexed by the background,
/// whichever server runs it, one searched by other fields is indexed again,
/// and one that is searchable no more is searched no more, nor are its old
/// words when it is searchable again.
pub fn a_publish_indexes_the_rows_there_are(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock);
    let owner = person(1);
    publish(&mut runtime, library(false, None));
    assert!(runtime
        .tools(&owner)
        .expect("the tools")
        .iter()
        .all(|entry| entry["tool"]["name"] != "search"));
    // More than a round of the background indexes.
    const NOTES: usize = 45;
    let mut last = String::new();
    for n in 0..NOTES {
        let note = json!({"title": format!("Elm {n}"), "body": "ash"});
        last = text(&does(&mut runtime, &owner, create("Note", note))["id"]);
    }
    publish(&mut runtime, library(true, noted()));
    host(open, binaries, &clock)
        .run_due()
        .expect("another server's background");
    let total = |runtime: &mut Runtime, q: &str| {
        let answer = does(runtime, &person(1), search(q));
        answer["total"].as_u64().expect("a total") as usize
    };
    assert_eq!(total(&mut runtime, "elm"), NOTES);
    assert_eq!(total(&mut runtime, "ash"), 0);

    // By its body too, whose rows are found by their titles meanwhile.
    let mut runtime = host(open, binaries, &clock).with_drain(Drain::WhenAsked);
    let with_body = json!({"title": "title", "body": ["body"], "queue": "Indexing"});
    publish(&mut runtime, library(true, Some(with_body)));
    assert_eq!(total(&mut runtime, "elm"), NOTES);
    runtime.run_due().expect("the background");
    assert_eq!(total(&mut runtime, "ash"), NOTES);

    publish(&mut runtime, library(true, None));
    assert_eq!(total(&mut runtime, "elm"), 0);
    does(
        &mut runtime,
        &owner,
        update("Note", &last, json!({"title": "Yew"})),
    );
    publish(&mut runtime, library(true, noted()));
    runtime.run_due().expect("the background");
    assert_eq!(total(&mut runtime, "elm"), NOTES - 1);
    assert_eq!(total(&mut runtime, "yew"), 1);

    // A host may have every row indexed again.
    runtime
        .reindex_search_in("default")
        .expect("the rows are marked");
    runtime.run_due().expect("the background");
    assert_eq!(total(&mut runtime, "elm"), NOTES - 1);
}
