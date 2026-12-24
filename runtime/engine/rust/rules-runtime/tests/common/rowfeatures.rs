//! Runtime mode serves the references a build serves over its
//! `@references` tables (D154, #1325): the answers a compiled server gives
//! for the same rows and callers (`rowfeatures_access_parity.json`, which
//! the generator's Rust tests ask too), and nothing of a row a caller may
//! not read on any path.

use std::collections::BTreeMap;

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::access::{system_caller, Policy};
use superschematic_rules_runtime::{Binaries, Drain, Publish, Runtime};

use super::audience::{
    create, does, fixture, host, http, lacks, named, of, refused, text, unseen, update, uuid,
};
use super::bucket::{sha256, MemoryBucket};
use super::{document, key, Clock, Open};

const PARITY: &str =
    include_str!("../../../../../../internal/generator/testdata/rowfeatures_access_parity.json");

fn person(n: u128) -> Caller {
    Caller::new(uuid(n), Vec::<String>::new())
}

/// A row as a request names it.
fn row(type_name: &str, id: &str) -> Value {
    json!({"table": type_name, "key": id})
}

fn references(type_name: &str, id: &str) -> Value {
    json!({"kind": "references", "type": type_name, "id": id})
}

fn backlinks(type_name: &str, id: &str) -> Value {
    json!({"kind": "backlinks", "type": type_name, "id": id})
}

fn points(kind: &str, (type_name, id): (&str, &str), to: Value) -> Value {
    json!({"kind": kind, "type": type_name, "id": id, "to": to})
}

/// The code a refusal is answered with.
pub(super) fn code(refusal: &Refusal) -> String {
    refusal
        .details
        .as_deref()
        .and_then(|details| details.get("rule"))
        .and_then(Value::as_str)
        .unwrap_or(refusal.code.as_str())
        .to_owned()
}

pub(super) fn publish(runtime: &mut Runtime, document: Value) {
    let mut publish = Publish::of(vec![document]);
    let plan = runtime.plan(&publish).expect("a plan");
    for hazard in plan["hazards"].as_array().expect("hazards") {
        publish = publish.allow(text(&hazard["id"]));
    }
    runtime.publish(&publish).expect("a publish");
}

/// The members of each item of an answer, in an order of their own.
fn each(items: &Value, members: &[&str]) -> Vec<Value> {
    let mut each: Vec<Value> = items
        .as_array()
        .unwrap_or_else(|| panic!("{items} is no list"))
        .iter()
        .map(|item| {
            members
                .iter()
                .map(|member| item.pointer(member).cloned().unwrap_or_default())
                .collect()
        })
        .collect();
    each.sort_by_key(Value::to_string);
    each
}

fn sorted(items: &Value) -> Vec<Value> {
    let mut items = items.as_array().expect("a list").clone();
    items.sort_by_key(Value::to_string);
    items
}

/// The compiled repositories' answers for the same rows and callers.
pub fn answers_as_a_compiled_server(open: Open<'_>, binaries: &Binaries) {
    let table: Value = serde_json::from_str(PARITY).expect("the table");
    let clock = Clock::now();
    let bucket = MemoryBucket::shared();
    let mut runtime = host(open, binaries, &clock).with_bucket(bucket.clone());
    runtime
        .publish(&Publish::of(vec![fixture(
            binaries,
            "fixture-references-db/src/records.schema.ts",
        )]))
        .expect("the records publish");
    let mut names: BTreeMap<String, String> = table["callers"]
        .as_object()
        .expect("callers")
        .iter()
        .map(|(name, n)| (name.clone(), uuid(n.as_u64().expect("a number").into())))
        .collect();
    for given in table["steps"].as_array().expect("steps") {
        let step = named(given, &names);
        let by = match text(&step["as"]).as_str() {
            "system" => system_caller(),
            name => Caller::new(names[name].clone(), Vec::<String>::new()),
        };
        let kind = text(&step["do"]);
        if kind == "create" {
            let made = does(
                &mut runtime,
                &by,
                create(&text(&step["table"]), step["row"].clone()),
            );
            names.insert(text(&step["name"]), text(&made["id"]));
            continue;
        }
        let named_kind = match kind.as_str() {
            "files" => "attachments",
            "caption" => "captionAttachment",
            "fileOnto" => "fileAttachment",
            "detach" => "removeAttachment",
            "upload" => "beginUpload",
            kind => kind,
        };
        let mut request = json!({"kind": named_kind, "type": step["row"][0], "id": step["row"][1]});
        if !step["to"].is_null() {
            request["to"] = row(&text(&step["to"][0]), &text(&step["to"][1]));
        }
        if !step["role"].is_null() {
            request["role"] = step["role"].clone();
        }
        for member in ["file", "caption", "name", "mediaType"] {
            if !step[member].is_null() {
                request[member] = step[member].clone();
            }
        }
        if kind == "upload" {
            let bytes = text(&step["text"]);
            let declared = step["declares"].as_str().unwrap_or(&bytes);
            request["size"] = json!(bytes.len());
            request["sha256"] = json!(sha256(declared.as_bytes()));
        }
        let mut begun = false;
        if kind == "upload" {
            // A begin that is answered is completed, which may refuse what
            // the bucket holds.
            if let Ok(answer) = runtime.answer(&by, &request) {
                bucket.upload(&answer["upload"], text(&step["text"]).as_bytes());
                request = json!({"kind": "completeUpload", "type": step["row"][0],
                    "id": step["row"][1], "file": answer["attachment"]["id"]});
                begun = true;
            }
        }
        if let Some(wanted) = step["refused"].as_str() {
            assert!(!begun || wanted.contains("mismatch"), "{given}");
            let refusal = refused(&mut runtime, &by, request);
            assert_eq!(code(&refusal), wanted, "{given}: {refusal:?}");
            continue;
        }
        let answer = does(&mut runtime, &by, request);
        match kind.as_str() {
            "references" => assert_eq!(
                each(&answer, &["/to/table", "/to/key", "/role"]),
                sorted(&step["answer"]),
                "{given}"
            ),
            "backlinks" => assert_eq!(
                (
                    each(&answer["items"], &["/table", "/key"]),
                    &answer["hidden"]
                ),
                (sorted(&step["answer"]), &step["hidden"]),
                "{given}"
            ),
            "addReference" => assert_eq!(
                json!([answer["to"]["table"], answer["to"]["key"], answer["role"]]),
                step["answer"],
                "{given}"
            ),
            "removeReference" => assert_eq!(answer["removed"], step["answer"], "{given}"),
            "files" => assert_eq!(
                each(&answer, &["/name"])
                    .iter()
                    .map(|file| file[0].clone())
                    .collect::<Vec<_>>(),
                sorted(&step["answer"]),
                "{given}"
            ),
            "download" => {
                assert_eq!(answer["attachment"]["name"], step["answer"], "{given}");
                assert_eq!(bucket.download(&text(&answer["url"])), b"The plan.");
            }
            "upload" | "fileOnto" => {
                assert_eq!(answer["name"], step["answer"], "{given}");
                let known = step.get("as_file").unwrap_or(&step["file"]);
                names.insert(text(known), text(&answer["id"]));
            }
            _ => {}
        }
    }
}

/// Topics anyone reads and pages with levels, each pointing at any row,
/// and labels that point nowhere.
fn wiki(points: bool) -> Value {
    let field = |name: &str, of: &str| json!({"name": name, "typeRef": {"name": of}});
    let mut types = json!({
        "Topic": {"name": "Topic", "role": "DBTable", "fields": [key(), field("title", "string")]},
        "Page": {"name": "Page", "role": "DBTable",
            "audience": {"owner": "owner", "levels": ["read", "edit"]},
            "fields": [key(), field("owner", "Identity.UUID"), field("title", "string")]},
        "Label": {"name": "Label", "role": "DBTable", "fields": [key(), field("title", "string")]}
    });
    if points {
        types["Cleared"] = json!({"name": "Cleared", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []});
        for holder in ["Topic", "Page"] {
            types[holder]["rowReferences"] = json!({"cleared": "Cleared"});
        }
    }
    document(types)
}

/// A wiki whose owner holds a page a reader reads and an editor writes, and
/// one it keeps, with a topic that points at both.
struct Wiki {
    runtime: Runtime,
    owner: Caller,
    reader: Caller,
    editor: Caller,
    stranger: Caller,
    topic: String,
    shared: String,
    kept: String,
}

impl Wiki {
    fn open(mut runtime: Runtime) -> Wiki {
        publish(&mut runtime, wiki(true));
        let (owner, reader, editor, stranger) = (person(1), person(2), person(3), person(4));
        let mut make = |type_name: &str, data: Value| {
            text(&does(&mut runtime, &owner, create(type_name, data))["id"])
        };
        let topic = make("Topic", json!({"title": "Gardens"}));
        let shared = make(
            "Page",
            json!({"title": "Shared", "owner": of(&owner), "audience": "named",
                "audienceNamed": [of(&reader)], "audienceEdit": [of(&editor)]}),
        );
        let kept = make(
            "Page",
            json!({"title": "Kept", "owner": of(&owner), "audience": "private"}),
        );
        for page in [&shared, &kept] {
            does(
                &mut runtime,
                &owner,
                points("addReference", ("Topic", &topic), row("Page", page)),
            );
        }
        Wiki {
            runtime,
            owner,
            reader,
            editor,
            stranger,
            topic,
            shared,
            kept,
        }
    }

    /// The keys a row points at, as a caller reads them.
    fn targets(&mut self, caller: &Caller, type_name: &str, id: &str) -> Vec<String> {
        let held = does(&mut self.runtime, caller, references(type_name, id));
        let mut keys: Vec<String> = held
            .as_array()
            .expect("references")
            .iter()
            .map(|one| text(&one["to"]["key"]))
            .collect();
        keys.sort();
        keys
    }
}

fn both(one: &str, other: &str) -> Vec<String> {
    let mut both = vec![one.to_owned(), other.to_owned()];
    both.sort();
    both
}

/// Every way a reference and a backlink are read says nothing of a row the
/// caller may not read, in any member of an answer.
pub fn references_hold_both_rows(open: Open<'_>, binaries: &Binaries) {
    let mut at = Wiki::open(host(open, binaries, &Clock::now()));
    let (owner, reader, stranger) = (at.owner.clone(), at.reader.clone(), at.stranger.clone());
    let (topic, shared, kept) = (at.topic.clone(), at.shared.clone(), at.kept.clone());

    assert_eq!(at.targets(&owner, "Topic", &topic), both(&shared, &kept));
    assert_eq!(
        at.targets(&system_caller(), "Topic", &topic),
        both(&shared, &kept)
    );
    assert_eq!(at.targets(&reader, "Topic", &topic), [shared.as_str()]);
    assert!(at.targets(&stranger, "Topic", &topic).is_empty());

    // A row the caller may not read answers as one that is not there.
    for request in [
        references("Page", &kept),
        backlinks("Page", &kept),
        points("addReference", ("Page", &kept), row("Topic", &topic)),
        points("removeReference", ("Page", &kept), row("Topic", &topic)),
        points("addReference", ("Topic", &topic), row("Page", &kept)),
    ] {
        unseen(&mut at.runtime, &reader, &kept, &request);
    }
    // One it reads and may not write says which level it lacks.
    for kind in ["addReference", "removeReference"] {
        lacks(
            &mut at.runtime,
            &reader,
            "edit",
            points(kind, ("Page", &shared), row("Topic", &topic)),
        );
    }
    let editor = at.editor.clone();
    does(
        &mut at.runtime,
        &editor,
        points("addReference", ("Page", &shared), row("Topic", &topic)),
    );
    does(
        &mut at.runtime,
        &owner,
        points("addReference", ("Page", &kept), row("Topic", &topic)),
    );

    // The rows that point at one everyone reads: a caller is given those it
    // reads, and no count of the others.
    let linked = does(&mut at.runtime, &reader, backlinks("Topic", &topic));
    assert_eq!(each(&linked["items"], &["/key"]), [json!([shared])]);
    assert!(linked.get("hidden").is_none(), "{linked}");
    let none = does(&mut at.runtime, &stranger, backlinks("Topic", &topic));
    assert_eq!(none, json!({"items": []}));

    // A row's owner is told how many point at it that it may not read, and
    // nothing else of them; no one else is told that much.
    let theirs = text(
        &does(
            &mut at.runtime,
            &stranger,
            create(
                "Page",
                json!({"title": "Theirs", "owner": of(&stranger), "audience": "private"}),
            ),
        )["id"],
    );
    does(
        &mut at.runtime,
        &system_caller(),
        points("addReference", ("Page", &theirs), row("Page", &shared)),
    );
    let told = does(&mut at.runtime, &owner, backlinks("Page", &shared));
    assert_eq!(told["hidden"], 1, "{told}");
    assert_eq!(each(&told["items"], &["/key"]), [json!([topic])]);
    assert!(!told.to_string().contains(&theirs), "{told}");
    for caller in [&reader, &editor] {
        let untold = does(&mut at.runtime, caller, backlinks("Page", &shared));
        assert_eq!(each(&untold["items"], &["/key"]), [json!([topic])]);
        assert!(untold.get("hidden").is_none(), "{untold}");
    }

    // Removing a reference to a row the caller does not read removes none,
    // and says so as for one that is not there.
    let removes = points("removeReference", ("Topic", &topic), row("Page", &kept));
    let removed = does(&mut at.runtime, &reader, removes.clone());
    assert_eq!(removed, json!({"removed": 0}));
    assert_eq!(at.targets(&owner, "Topic", &topic), both(&shared, &kept));

    // An audience that changes holds at once, both ways.
    does(
        &mut at.runtime,
        &owner,
        update("Page", &shared, json!({"audience": "private"})),
    );
    assert!(at.targets(&reader, "Topic", &topic).is_empty());
    let linked = does(&mut at.runtime, &reader, backlinks("Topic", &topic));
    assert_eq!(linked, json!({"items": []}));
    does(
        &mut at.runtime,
        &owner,
        update("Page", &kept, json!({"audience": "everyone"})),
    );
    assert_eq!(at.targets(&stranger, "Topic", &topic), [kept.as_str()]);
    assert_eq!(does(&mut at.runtime, &owner, removes)["removed"], 1);
}

/// The routes and the tools make the requests a caller would, an agent run
/// reads for whom it acts only with leave to, and a type the policy refuses
/// is no table a reference may point at, with no count of it either.
pub fn references_over_http_and_tools(open: Open<'_>, binaries: &Binaries) {
    let mut at = Wiki::open(host(open, binaries, &Clock::now()));
    let (owner, reader) = (at.owner.clone(), at.reader.clone());
    let (topic, shared, kept) = (at.topic.clone(), at.shared.clone(), at.kept.clone());
    let of_topic = format!("/schemas/Topic/instances/{topic}");
    let of_kept = format!("/schemas/Page/instances/{kept}");

    let held = format!("{of_topic}/references");
    let answer = http(&mut at.runtime, &reader, ("GET", &held), None, &[]);
    assert_eq!(answer.status, 200);
    let read = answer.json()["data"].clone();
    assert_eq!(each(&read, &["/to/key"]), [json!([shared])]);
    for (method, path, body) in [
        ("GET", "references", None),
        ("GET", "backlinks", None),
        (
            "POST",
            "references",
            Some(json!({"to": row("Topic", &topic)})),
        ),
        (
            "POST",
            "references/remove",
            Some(json!({"to": row("Topic", &topic)})),
        ),
    ] {
        let path = format!("{of_kept}/{path}");
        let answer = http(&mut at.runtime, &reader, (method, &path), body, &[]);
        assert_eq!(answer.status, 404, "{method} {path}: {:?}", answer.json());
    }
    let to_topic = json!({"to": row("Topic", &topic), "role": "about"});
    let answer = http(
        &mut at.runtime,
        &owner,
        ("POST", &format!("{of_kept}/references")),
        Some(to_topic.clone()),
        &[],
    );
    assert_eq!(answer.status, 200, "{:?}", answer.json());
    let back = format!("{of_topic}/backlinks?limit=1");
    let linked = http(&mut at.runtime, &owner, ("GET", &back), None, &[]).json()["data"].clone();
    assert_eq!(
        each(&linked["items"], &["/key", "/role"]),
        [json!([kept, "about"])]
    );
    let bad = format!("{of_topic}/backlinks?limit=many");
    let answer = http(&mut at.runtime, &owner, ("GET", &bad), None, &[]);
    assert_eq!(answer.status, 400);
    let answer = http(
        &mut at.runtime,
        &owner,
        ("POST", &format!("{of_kept}/references/remove")),
        Some(to_topic),
        &[],
    );
    assert_eq!(answer.json()["data"], json!({"removed": 1}));
    // A declaration's rule is answered by its own code.
    let nowhere = json!({"to": row("Label", &topic)});
    let answer = http(&mut at.runtime, &owner, ("POST", &held), Some(nowhere), &[]);
    assert_eq!(answer.status, 404, "{:?}", answer.json());
    let nowhere = json!({"to": row("Elsewhere", &topic)});
    let answer = http(&mut at.runtime, &owner, ("POST", &held), Some(nowhere), &[]);
    assert_eq!(
        (answer.status, &answer.json()["code"]),
        (422, &json!("not_a_target")),
        "{:?}",
        answer.json()
    );

    // Whom a run acts for widens what it reads, with leave to alone.
    let acting = [("Acting-For", of(&reader))];
    let run = Caller::new(uuid(9), Vec::<String>::new()).of_kind("agent");
    let read = |runtime: &mut Runtime, caller: &Caller, more: &[(&str, &str)]| {
        let answer = http(runtime, caller, ("GET", &held), None, more);
        (
            answer.status,
            answer.json()["data"].as_array().map(Vec::len),
        )
    };
    assert_eq!(read(&mut at.runtime, &run, &[]), (200, Some(0)));
    assert_eq!(read(&mut at.runtime, &run, &acting), (403, None));
    let allowed = Caller::new(uuid(9), ["actFor"]).of_kind("agent");
    assert_eq!(read(&mut at.runtime, &allowed, &acting), (200, Some(1)));

    // A tool is held as its request is, and its arguments name no other row
    // than the type it is of.
    let mut call = |name: &str, arguments: Value| {
        at.runtime
            .call_tool(&reader, name, arguments.as_object().expect("arguments"))
            .expect("the tools")
            .unwrap_or_else(|| panic!("no tool {name}"))
    };
    let held = call("topic_references", json!({"id": topic})).expect("references");
    assert_eq!(each(&held, &["/to/key"]), [json!([shared])]);
    let as_page = call("topic_references", json!({"id": shared, "type": "Page"}));
    assert_eq!(as_page.expect_err("no topic").code, Code::NotFound);
    for (name, more) in [
        ("page_references", json!({})),
        ("page_backlinks", json!({})),
        ("page_add_reference", json!({"to": row("Topic", &topic)})),
    ] {
        let mut arguments = more;
        arguments["id"] = json!(kept);
        assert_eq!(call(name, arguments).expect_err(name).code, Code::NotFound);
    }
    let tools = at.runtime.tools(&reader).expect("the tools");
    let offered =
        |tools: &[Value], name: &str| tools.iter().any(|tool| tool["tool"]["name"] == name);
    assert!(offered(&tools, "label_backlinks") && !offered(&tools, "label_references"));
}

/// A type the policy refuses a caller is no table a reference may point at
/// for them, no backlink is from it, and none is counted, though its rows
/// are the caller's own.
pub fn a_policy_answers_for_both_rows_types(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let at = Wiki::open(host(open, binaries, &clock));
    let owner = at.owner.clone();
    drop(at.runtime);
    let policy = Policy::from_json(&json!({"rules": [
        {"schema": "Page", "subject": of(&owner), "allow": false},
        {"allow": true}]}))
    .expect("a policy");
    let mut at = Wiki {
        runtime: host(open, binaries, &clock).with_policy(policy),
        ..at
    };
    let (topic, shared) = (at.topic.clone(), at.shared.clone());
    assert!(at.targets(&owner, "Topic", &topic).is_empty());
    does(
        &mut at.runtime,
        &system_caller(),
        points("addReference", ("Page", &shared), row("Topic", &topic)),
    );
    let linked = does(&mut at.runtime, &owner, backlinks("Topic", &topic));
    assert_eq!(linked, json!({"items": []}));

    let mut to = |type_name: &str| {
        let request = points("addReference", ("Topic", &topic), row(type_name, &shared));
        let refusal = refused(&mut at.runtime, &owner, request);
        (
            code(&refusal),
            refusal.message.replace(type_name, "Elsewhere"),
        )
    };
    assert_eq!(to("Page"), to("Elsewhere"));
    for request in [
        references("Page", &shared),
        backlinks("Page", &shared),
        points("addReference", ("Page", &shared), row("Topic", &topic)),
    ] {
        assert_eq!(refused(&mut at.runtime, &owner, request).status, 403);
    }
    let tools = at.runtime.tools(&owner).expect("the tools");
    let offered = |name: &str| tools.iter().any(|tool| tool["tool"]["name"] == name);
    assert!(offered("topic_references") && offered("topic_backlinks"));
    assert!(!["page_references", "page_backlinks", "page_add_reference"]
        .iter()
        .any(|name| offered(name)));

    // An event that names a row of the type is not theirs either.
    does(
        &mut at.runtime,
        &system_caller(),
        json!({"kind": "delete", "type": "Topic", "id": topic}),
    );
    let events = cleared(&mut at.runtime, &owner);
    assert!(events.is_empty(), "{events:?}");
}

/// The events a caller's page holds of cleared references.
fn cleared(runtime: &mut Runtime, caller: &Caller) -> Vec<Value> {
    let answer = http(runtime, caller, ("GET", "/events"), None, &[]);
    assert_eq!(answer.status, 200, "{:?}", answer.json());
    answer.json()["data"]["events"]
        .as_array()
        .expect("events")
        .iter()
        .filter(|event| event["use"] == "references")
        .cloned()
        .collect()
}

/// A target's delete clears the references to it, and tells each row that
/// held one in an event no caller reads who may not read the row that held
/// it or could not have been told of the row deleted.
pub fn a_delete_clears_references(open: Open<'_>, binaries: &Binaries) {
    let mut at = Wiki::open(host(open, binaries, &Clock::now()));
    let (owner, reader, stranger) = (at.owner.clone(), at.reader.clone(), at.stranger.clone());
    let (topic, shared, kept) = (at.topic.clone(), at.shared.clone(), at.kept.clone());
    let label = text(
        &does(
            &mut at.runtime,
            &owner,
            create("Label", json!({"title": "Oak"})),
        )["id"],
    );
    for page in [&shared, &kept] {
        does(
            &mut at.runtime,
            &owner,
            points("addReference", ("Page", page), row("Label", &label)),
        );
    }
    let delete = |type_name: &str, id: &str| json!({"kind": "delete", "type": type_name, "id": id});
    does(&mut at.runtime, &owner, delete("Label", &label));
    assert!(at.targets(&owner, "Page", &shared).is_empty());

    let held = |events: &[Value]| {
        let mut held: Vec<String> = events
            .iter()
            .map(|event| {
                assert_eq!(event["payload"]["to"], row("Label", &label), "{event}");
                text(&event["instanceId"])
            })
            .collect();
        held.sort();
        held
    };
    assert_eq!(
        held(&cleared(&mut at.runtime, &owner)),
        both(&shared, &kept)
    );
    assert_eq!(held(&cleared(&mut at.runtime, &reader)), [shared.as_str()]);
    assert!(cleared(&mut at.runtime, &stranger).is_empty());

    // The page deleted kept its name to some, and no row is left that says
    // to whom.
    does(&mut at.runtime, &owner, delete("Page", &kept));
    assert_eq!(at.targets(&owner, "Topic", &topic), [shared.as_str()]);
    for caller in [&owner, &reader, &stranger] {
        let events = cleared(&mut at.runtime, caller);
        assert!(
            events
                .iter()
                .all(|event| event["instanceId"] != json!(topic)),
            "{events:?}"
        );
    }
    let all = cleared(&mut at.runtime, &system_caller());
    assert!(
        all.iter().any(|event| event["instanceId"] == json!(topic)
            && event["payload"]["to"] == row("Page", &kept)),
        "{all:?}"
    );
}

/// A table with rows takes references, changes which tables they point at,
/// and drops them, as a compiled migration leaves it.
pub fn a_publish_adds_and_drops_references(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_drain(Drain::WhenAsked);
    publish(&mut runtime, wiki(false));
    let owner = person(1);
    let mut make = |type_name: &str, title: &str| {
        let made = does(
            &mut runtime,
            &owner,
            create(type_name, json!({"title": title})),
        );
        text(&made["id"])
    };
    let (topic, other, label) = (
        make("Topic", "One"),
        make("Topic", "Two"),
        make("Label", "Oak"),
    );
    let to_label = points("addReference", ("Topic", &topic), row("Label", &label));
    let refusal = refused(&mut runtime, &owner, to_label.clone());
    assert!(!refusal.message.is_empty());

    publish(&mut runtime, wiki(true));
    does(&mut runtime, &owner, to_label.clone());
    does(
        &mut runtime,
        &owner,
        points("addReference", ("Topic", &topic), row("Topic", &other)),
    );

    // Fewer tables to point at: one added is refused, and those there are
    // stay as a build leaves them.
    let mut narrowed = wiki(true);
    narrowed["types"]["Topic"]["rowReferences"]["tables"] = json!(["Topic"]);
    publish(&mut runtime, narrowed);
    let refusal = refused(
        &mut runtime,
        &owner,
        points("addReference", ("Topic", &other), row("Label", &label)),
    );
    assert_eq!(code(&refusal), "table_not_allowed", "{refusal:?}");
    let held = does(&mut runtime, &owner, references("Topic", &topic));
    assert_eq!(held.as_array().map(Vec::len), Some(2), "{held}");

    publish(&mut runtime, wiki(false));
    refused(&mut runtime, &owner, references("Topic", &topic));
    let row = does(
        &mut runtime,
        &owner,
        json!({"kind": "get", "type": "Topic", "id": topic}),
    );
    assert_eq!(row["title"], "One");
    // Declared again, it holds none.
    publish(&mut runtime, wiki(true));
    let held = does(&mut runtime, &owner, references("Topic", &topic));
    assert_eq!(held, json!([]));
}

/// A row deleted by a mark is there for no request of its references or its
/// files, and for no row that points at it.
pub fn a_marked_row_is_not_there(open: Open<'_>, binaries: &Binaries) {
    let bucket = MemoryBucket::shared();
    let mut runtime = host(open, binaries, &Clock::now()).with_bucket(bucket.clone());
    let mut types = wiki(true);
    types["types"]["Released"] =
        json!({"name": "Released", "role": "EmbeddedStruct", "queue": {}, "fields": []});
    let topic = &mut types["types"]["Topic"];
    topic["attachments"] = json!({"released": "Released"});
    topic["fields"]
        .as_array_mut()
        .expect("fields")
        .push(json!({"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}}));
    publish(&mut runtime, types);
    let me = person(1);
    let mut make = |title: &str| {
        text(&does(&mut runtime, &me, create("Topic", json!({"title": title})))["id"])
    };
    let (gone, kept) = (make("Gone"), make("Kept"));
    for (from, to) in [(&gone, &kept), (&kept, &gone)] {
        let points = points("addReference", ("Topic", from), row("Topic", to));
        does(&mut runtime, &me, points);
    }
    let begins = json!({"kind": "beginUpload", "type": "Topic", "id": gone, "name": "a.txt",
        "mediaType": "text/plain", "size": 1, "sha256": sha256(b"a")});
    let begun = does(&mut runtime, &me, begins.clone());
    bucket.upload(&begun["upload"], b"a");
    let file = begun["attachment"]["id"].clone();
    let of_file = |kind: &str| json!({"kind": kind, "type": "Topic", "id": gone, "file": file});
    does(&mut runtime, &me, of_file("completeUpload"));
    does(
        &mut runtime,
        &me,
        json!({"kind": "delete", "type": "Topic", "id": gone}),
    );
    for by in [&me, &system_caller()] {
        for request in [
            references("Topic", &gone),
            backlinks("Topic", &gone),
            points("addReference", ("Topic", &gone), row("Topic", &kept)),
            points("addReference", ("Topic", &kept), row("Topic", &gone)),
            json!({"kind": "attachments", "type": "Topic", "id": gone}),
            of_file("download"),
            of_file("removeAttachment"),
            begins.clone(),
        ] {
            let refusal = refused(&mut runtime, by, request);
            assert_eq!(refusal.code, Code::NotFound, "{refusal:?}");
        }
        assert_eq!(
            does(&mut runtime, by, references("Topic", &kept)),
            json!([])
        );
        let linked = does(&mut runtime, by, backlinks("Topic", &kept));
        assert_eq!(linked, json!({"items": []}));
    }
}

/// A ref block in a row's conversation points at its row as a reference
/// does, for a caller who reads the row it is in.
pub fn a_conversations_ref_blocks_are_backlinks(open: Open<'_>, binaries: &Binaries) {
    let mut runtime = host(open, binaries, &Clock::now());
    let mut types = wiki(true);
    types["types"]["Page"]["behaviors"] =
        json!([{"name": "Comments", "implements": true, "config": {}}]);
    publish(&mut runtime, types);
    let (owner, stranger) = (person(1), person(2));
    let mut make = |type_name: &str, data: Value| {
        text(&does(&mut runtime, &owner, create(type_name, data))["id"])
    };
    let topic = make("Topic", json!({"title": "Oaks"}));
    let page = make(
        "Page",
        json!({"title": "Kept", "owner": of(&owner), "audience": "private"}),
    );
    let post = json!({"kind": "operation", "type": "Page", "id": page, "use": "Comments", "operation": "post",
        "params": {"body": "See the oaks.", "blocks": [{"kind": "ref", "schema": "Topic", "id": topic}]}});
    does(&mut runtime, &owner, post);
    let linked = does(&mut runtime, &owner, backlinks("Topic", &topic));
    assert_eq!(
        each(&linked["items"], &["/table", "/key", "/via", "/message"]),
        [json!(["Page", page, "comment", 1])]
    );
    let none = does(&mut runtime, &stranger, backlinks("Topic", &topic));
    assert_eq!(none, json!({"items": []}));
}
