//! Runtime mode holds each row to its type's `@audience` (D156, #1325):
//! the answers a compiled server gives for the same rows and callers
//! (`audience_parity.json`, which the generator's Rust server test runs
//! too), and every other way a row leaves the handler or is changed
//! through it.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Behavior, Caller, Code, ConfigError, ConfigTarget, Core, Declaration, Hook, NamespaceCx,
    Refusal, TableDecl,
};
use superschematic_rules_handler::access::system_caller;
use superschematic_rules_handler::events::EventsQuery;
use superschematic_rules_handler::http::{HttpRequest, HttpResponse, JSON};
use superschematic_rules_handler::values::base62;
use superschematic_rules_handler::{
    serve, Context, Declarations, Handler, Reading, Request, Store,
};
use superschematic_rules_runtime::{hub, Binaries, Drain, Publish, Runtime, Served};

use super::{document, key, run, scalars, Clock, Open};

const PARITY: &str =
    include_str!("../../../../../../internal/generator/testdata/audience_parity.json");

/// The host of a scenario, with the compiled filters and validators where
/// the build has them: both hold a row alike.
pub(super) fn host(open: Open<'_>, binaries: &Binaries, clock: &Clock) -> Runtime {
    let runtime = super::host(open, binaries, clock);
    #[cfg(feature = "jit")]
    let runtime = runtime.with_jit();
    runtime
}

/// The UUID the compiled server's test gives a number, in its wire form.
pub(super) fn uuid(n: u128) -> String {
    base62((0x4000_u128 << 64) | (0x8000_u128 << 48) | n)
}

/// A compiled fixture's schema document, as `format --to=json` writes it.
pub(super) fn fixture(binaries: &Binaries, file: &str) -> Value {
    let schema = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../../../internal/loader/tsreader/testdata/services")
        .join(file);
    let written = run(
        &binaries.superschematic,
        &[
            "format",
            "--to=json",
            "--stdout",
            schema.to_str().expect("a path"),
        ],
        b"",
    );
    serde_json::from_slice(&written).expect("the document")
}

/// Text with each `$name` read as its value, the longest name first.
pub(super) fn named(value: &Value, names: &BTreeMap<String, String>) -> Value {
    let mut names: Vec<(&String, &String)> = names.iter().collect();
    names.sort_by_key(|(name, _)| std::cmp::Reverse(name.len()));
    let text = names.iter().fold(value.to_string(), |text, (name, value)| {
        text.replace(&format!("${name}"), value)
    });
    serde_json::from_str(&text).expect("JSON")
}

/// The handler's request of a call the compiled server takes over HTTP.
fn request_of(call: &str, body: Option<Value>) -> Value {
    let (method, path) = call.split_once(' ').expect("a method and a path");
    let segments: Vec<&str> = path.split('/').collect();
    let type_name = if segments[0].starts_with("folder") {
        "Folder"
    } else {
        "Document"
    };
    match (method, segments.as_slice()) {
        ("POST", [_]) => {
            // A runtime environment's writer says when it changed the row,
            // where a compiled repository stamps it (D117).
            let mut data = body.expect("a row");
            if type_name == "Document" {
                data["updatedAt"] = json!("2026-01-02T03:04:05.000Z");
            }
            json!({"kind": "create", "type": type_name, "data": data})
        }
        ("GET", [_]) => json!({"kind": "list", "type": type_name}),
        ("GET", [_, id]) => json!({"kind": "get", "type": type_name, "id": id}),
        ("PATCH", [_, id]) => {
            json!({"kind": "update", "type": type_name, "id": id, "patch": body.expect("a patch")})
        }
        ("DELETE", [_, id]) => json!({"kind": "delete", "type": type_name, "id": id}),
        ("POST", [_, id, used, operation]) => {
            let mut words = operation.split('-');
            let first = words.next().unwrap_or_default().to_owned();
            let operation = words.fold(first, |name, word| {
                format!("{name}{}{}", word[..1].to_uppercase(), &word[1..])
            });
            let used = format!("{}{}", used[..1].to_uppercase(), &used[1..]);
            json!({"kind": "operation", "type": type_name, "id": id, "use": used,
                "operation": operation, "params": body.unwrap_or_else(|| json!({}))})
        }
        _ => panic!("{call} is no call"),
    }
}

/// A refusal's whole answer, with a key read as another.
fn said(refusal: &Refusal, key: &str, other: &str) -> String {
    serde_json::to_string(refusal)
        .expect("JSON")
        .replace(key, other)
}

pub(super) fn needs(refusal: &Refusal) -> Option<&str> {
    refusal
        .details
        .as_deref()
        .and_then(|details| details.get("needs"))
        .and_then(Value::as_str)
}

/// The compiled server's answers for the same rows and callers: each step
/// of `audience_parity.json` through the handler.
pub fn answers_as_a_compiled_server(open: Open<'_>, binaries: &Binaries) {
    let table: Value = serde_json::from_str(PARITY).expect("the table");
    let clock = Clock::now();
    // The fixture's documents keep files.
    let mut runtime =
        host(open, binaries, &clock).with_bucket(super::bucket::MemoryBucket::shared());
    runtime
        .publish(&Publish::of(vec![fixture(
            binaries,
            "fixture-audience-levels-db/src/library.schema.ts",
        )]))
        .expect("the library publishes");
    let mut names = BTreeMap::new();
    for (name, n) in table["callers"].as_object().expect("callers") {
        let n = u128::from_str_radix(n.as_str().expect("hex"), 16).expect("hex");
        names.insert(name.clone(), uuid(n));
    }
    let nowhere = uuid(0xff);
    for step in table["steps"].as_array().expect("steps") {
        let Some(call) = step["call"].as_str() else {
            println!("case: {}", step["case"]);
            continue;
        };
        clock.advance(1);
        let as_ = step["as"].as_str().expect("a caller");
        let (who, permissions) = as_.split_once(':').unwrap_or((as_, ""));
        let permissions = permissions.split(',').filter(|held| !held.is_empty());
        let caller = match who
            .strip_prefix("agent=")
            .and_then(|agent| agent.split_once('/'))
        {
            Some((run, for_whom)) => Caller::new(&names[run], permissions)
                .of_kind("agent")
                .acting_for(&names[for_whom]),
            None => Caller::new(&names[who], permissions),
        };
        let ask = |names: &BTreeMap<String, String>| {
            let call = named(&json!(call), names);
            let body = step.get("body").map(|body| named(body, names));
            request_of(call.as_str().expect("a call"), body)
        };
        let request = ask(&names);
        if let Some(titles) = step.get("titles") {
            let (pages, listed) = walk(&mut runtime, &caller, &request, &step["limit"]);
            let mut listed: Vec<String> = listed
                .iter()
                .map(|row| row["title"].as_str().expect("a title").to_owned())
                .collect();
            listed.sort();
            assert_eq!(
                (json!(pages), &json!(listed)),
                (step["pages"].clone(), titles),
                "{step}"
            );
            continue;
        }
        let answer = runtime.answer(&caller, &request);
        if let Some(level) = step["lacks"].as_str() {
            let refused = answer.expect_err(call);
            assert_eq!(
                (refused.status, needs(&refused)),
                (403, Some(level)),
                "{step}: {refused:?}"
            );
        } else if let Some(hidden) = step["alike"].as_str() {
            let refused = answer.expect_err(call);
            if step["absent"] == true {
                assert_eq!(refused.code, Code::NotFound, "{step}: {refused:?}");
            }
            let mut elsewhere = names.clone();
            let row = elsewhere
                .insert(hidden.trim_start_matches('$').to_owned(), nowhere.clone())
                .expect("a saved row");
            let missing = runtime
                .answer(&caller, &ask(&elsewhere))
                .expect_err("a key no row holds");
            assert_eq!(
                said(&refused, &row, &nowhere),
                said(&missing, &row, &nowhere),
                "{step}"
            );
        } else {
            let row = answer.unwrap_or_else(|refusal| panic!("{step}: {refusal:?}"));
            for (name, shown) in step["shows"].as_object().into_iter().flatten() {
                assert_eq!(row[name], named(shown, &names), "{step}: {row}");
            }
            if let Some(name) = step["save"].as_str() {
                names.insert(
                    name.to_owned(),
                    row["id"].as_str().expect("a key").to_owned(),
                );
            }
        }
    }
}

/// How many rows each page of a list holds, and the rows.
fn walk(
    runtime: &mut Runtime,
    caller: &Caller,
    request: &Value,
    limit: &Value,
) -> (Vec<usize>, Vec<Value>) {
    let mut request = request.clone();
    request["limit"] = limit.clone();
    let (mut pages, mut listed) = (Vec::new(), Vec::new());
    loop {
        let page = runtime.answer(caller, &request).expect("a page");
        let items = page["items"].as_array().expect("items");
        pages.push(items.len());
        listed.extend(items.iter().cloned());
        if page["next"].is_null() {
            return (pages, listed);
        }
        request["cursor"] = page["next"].clone();
    }
}

const LEVELS: [&str; 3] = ["read", "comment", "edit"];

/// The studio: shelves shared at levels, the books on them, a slip with
/// readers alone, a tag it names, a note that names a book, workers a pool
/// picks from, steps a person orders, and a ticket with a deadline. A tag
/// and a note have no audience.
fn studio() -> Value {
    let owner = || json!({"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true});
    let text = |name: &str| json!({"name": name, "typeRef": {"name": "string"}, "required": true});
    let number = |name: &str| json!({"name": name, "typeRef": {"name": "Generic.Int64"}});
    let to = |name: &str, target: &str, on_delete: &str| json!({"name": name, "typeRef": {"name": target}, "relation": {"type": target, "onDelete": on_delete}});
    let mut unique = text("title");
    unique["unique"] = json!(true);
    json!({"name": "studio-db", "kind": "DB", "scalars": scalars(), "types": {
        "Shelf": {"name": "Shelf", "role": "DBTable",
            "audience": {"owner": "owner", "default": "private", "levels": LEVELS, "sharePermission": "studio.share"},
            "behaviors": [{"name": "Rollups", "implements": true, "config": {"rollups": {
                "count": {"schema": "Book", "link": "shelf", "function": "count"},
                "pages": {"schema": "Book", "link": "shelf", "function": "sum", "field": "pages"}
            }}}],
            "fields": [key(), owner(), text("name")]},
        "Book": {"name": "Book", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "shelf", "levels": LEVELS,
                "operationLevels": {"Workflow.transition": "comment"}},
            "behaviors": [
                {"name": "Workflow", "field": "status", "config": {
                    "states": ["draft", "out"], "transitions": [{"from": "draft", "to": "out"}]}},
                {"name": "Comments", "implements": true, "config": {}},
                {"name": "Moderation", "implements": true, "config": {"reasons": ["spam"],
                    "moderatorPermission": "studio.moderate", "tombstoneField": "body", "authorField": "owner"}}
            ],
            "fields": [key(), owner(), unique, number("pages"), to("shelf", "Shelf", "CASCADE"),
                {"name": "body", "typeRef": {"name": "string"}}]},
        "Tag": {"name": "Tag", "role": "DBTable", "fields": [key(), text("name")]},
        "Slip": {"name": "Slip", "role": "DBTable", "audience": {"owner": "owner", "default": "private"},
            "fields": [key(), owner(), text("text"), to("tag", "Tag", "RESTRICT")]},
        "Note": {"name": "Note", "role": "DBTable",
            "fields": [key(), text("text"), to("book", "Book", "SET NULL")]},
        "Worker": {"name": "Worker", "role": "DBTable", "audience": {"owner": "owner", "default": "private"},
            "behaviors": [{"name": "Pool", "implements": true, "config": {"order": "priority"}}],
            "fields": [key(), owner(), text("name"),
                {"name": "priority", "typeRef": {"name": "Generic.Int64"}, "required": true}]},
        "Step": {"name": "Step", "role": "DBTable", "audience": {"owner": "owner", "default": "everyone"},
            "behaviors": [{"name": "Ordered", "field": "rank", "config": {}}],
            "fields": [key(), owner(), text("title")]},
        "Ticket": {"name": "Ticket", "role": "DBTable", "audience": {"owner": "owner", "default": "private"},
            "behaviors": [
                {"name": "Timers", "implements": true, "config": {
                    "deadlines": {"respond": {"start": {"create": true}, "afterMs": 3_600_000, "then": {"transition": "escalated"}, "until": {"leaves": "open"}}},
                    "permission": "tickets.timers"}},
                {"name": "Workflow", "field": "status", "config": {
                    "states": ["open", "escalated"],
                    "transitions": [{"from": "open", "to": "escalated"}]}}
            ],
            "fields": [key(), owner(), text("title")]}
    }})
}

/// The people of the studio, and its rows: O's shelf, which R reads, C
/// comments on and E edits, with a book everyone of the shelf reads and
/// one private to O; O's private shelf with a book; and X's own book.
struct Studio {
    runtime: Runtime,
    owner: Caller,
    reader: Caller,
    commenter: Caller,
    editor: Caller,
    stranger: Caller,
    shelf: String,
    book: String,
    kept: String,
    closed: String,
    hidden: String,
    own: String,
}

pub(super) fn text(value: &Value) -> String {
    value
        .as_str()
        .unwrap_or_else(|| panic!("{value} is no text"))
        .to_owned()
}

/// What a caller is answered, which must be no refusal.
pub(super) fn does(runtime: &mut Runtime, caller: &Caller, request: Value) -> Value {
    runtime
        .answer(caller, &request)
        .unwrap_or_else(|refusal| panic!("{request} was refused: {refusal:?}"))
}

pub(super) fn refused(runtime: &mut Runtime, caller: &Caller, request: Value) -> Refusal {
    match runtime.answer(caller, &request) {
        Err(refusal) => refusal,
        Ok(answer) => panic!("{request} answered {answer}"),
    }
}

/// Holds a request about a row its caller may not read to the answer of
/// the same request of a key no row has, word for word.
pub(super) fn unseen(runtime: &mut Runtime, caller: &Caller, id: &str, request: &Value) {
    let nowhere = uuid(0xfff);
    let hidden = refused(runtime, caller, request.clone());
    let elsewhere =
        serde_json::from_str(&request.to_string().replace(id, &nowhere)).expect("a request");
    let missing = refused(runtime, caller, elsewhere);
    assert_eq!(
        said(&hidden, id, &nowhere),
        said(&missing, id, &nowhere),
        "{request}"
    );
}

pub(super) fn lacks(runtime: &mut Runtime, caller: &Caller, level: &str, request: Value) {
    let refusal = refused(runtime, caller, request.clone());
    assert_eq!(
        (refusal.code, refusal.status, needs(&refusal)),
        (Code::Forbidden, 403, Some(level)),
        "{request}: {refusal:?}"
    );
}

pub(super) fn of(caller: &Caller) -> &str {
    &caller.subject
}

pub(super) fn create(type_name: &str, data: Value) -> Value {
    json!({"kind": "create", "type": type_name, "data": data})
}

pub(super) fn get(type_name: &str, id: &str) -> Value {
    json!({"kind": "get", "type": type_name, "id": id})
}

pub(super) fn update(type_name: &str, id: &str, patch: Value) -> Value {
    json!({"kind": "update", "type": type_name, "id": id, "patch": patch})
}

pub(super) fn operation(type_name: &str, id: &str, used: &str, name: &str, params: Value) -> Value {
    json!({"kind": "operation", "type": type_name, "id": id, "use": used, "operation": name, "params": params})
}

impl Studio {
    fn open(mut runtime: Runtime) -> Studio {
        runtime
            .publish(&Publish::of(vec![studio()]))
            .expect("the studio publishes");
        let person = |n: u128| Caller::new(uuid(n), Vec::<String>::new());
        let (owner, reader, commenter, editor, stranger) =
            (person(1), person(2), person(3), person(4), person(5));
        let mut make = |by: &Caller, type_name: &str, data: Value| {
            let mut data = data;
            data["owner"] = json!(of(by));
            text(&does(&mut runtime, by, create(type_name, data))["id"])
        };
        let shelf = make(
            &owner,
            "Shelf",
            json!({"name": "Shared", "audience": "named", "audienceNamed": [of(&reader)],
                "audienceComment": [of(&commenter)], "audienceEdit": [of(&editor)]}),
        );
        let book = make(
            &owner,
            "Book",
            json!({"title": "Open", "pages": 10, "shelfId": shelf}),
        );
        let kept = make(
            &owner,
            "Book",
            json!({"title": "Kept", "pages": 5, "shelfId": shelf, "audience": "private"}),
        );
        let closed = make(&owner, "Shelf", json!({"name": "Closed"}));
        let hidden = make(
            &owner,
            "Book",
            json!({"title": "Hidden", "pages": 20, "shelfId": closed}),
        );
        let own = make(&stranger, "Book", json!({"title": "Own", "pages": 40}));
        Studio {
            runtime,
            owner,
            reader,
            commenter,
            editor,
            stranger,
            shelf,
            book,
            kept,
            closed,
            hidden,
            own,
        }
    }

    fn titles(
        &mut self,
        caller: &Caller,
        type_name: &str,
        field: &str,
        more: Value,
    ) -> Vec<String> {
        let mut request = json!({"kind": "list", "type": type_name});
        for (name, value) in more.as_object().into_iter().flatten() {
            request[name] = value.clone();
        }
        does(&mut self.runtime, caller, request)["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|row| text(&row[field]))
            .collect()
    }
}

/// Every read of rows answers the rows whose audience admits the caller:
/// a get, a lookup, a list's filter, sort and pages, and an aggregate's
/// groups.
pub fn reads_hold_every_row(open: Open<'_>, binaries: &Binaries) {
    let mut at = Studio::open(host(open, binaries, &Clock::now()));
    let (owner, reader, stranger) = (at.owner.clone(), at.reader.clone(), at.stranger.clone());
    let (hidden, kept) = (at.hidden.clone(), at.kept.clone());

    // A row's resolved audience is what the database resolved, in the
    // answer of the write as in a read.
    let read = does(&mut at.runtime, &owner, get("Book", &at.book));
    assert_eq!(
        read["effectiveAudience"],
        json!([
            of(&owner),
            of(&at.reader),
            of(&at.commenter),
            of(&at.editor)
        ]),
        "{read}"
    );
    let private = json!({"title": "Written", "owner": of(&owner), "audience": "private",
        "effectiveAudience": [of(&stranger)], "effectiveEdit": null, "effectiveAgents": "none"});
    let written = does(&mut at.runtime, &owner, create("Book", private));
    assert_eq!(
        written["effectiveAudience"],
        json!([of(&owner)]),
        "{written}"
    );
    assert_eq!(written["effectiveAgents"], "followRole", "{written}");
    let written_id = text(&written["id"]);
    let same = |written: &Value, read: &Value| {
        for (name, value) in written.as_object().expect("a row") {
            assert_eq!(value, &read[name], "{name} of {written} and of {read}");
        }
        assert_eq!(read.get("effectiveEdit"), written.get("effectiveEdit"));
    };
    same(
        &written,
        &does(&mut at.runtime, &owner, get("Book", &written_id)),
    );
    let shared = does(
        &mut at.runtime,
        &owner,
        update(
            "Book",
            &written_id,
            json!({"audience": "everyone", "effectiveAudience": [of(&owner)]}),
        ),
    );
    assert!(shared.get("effectiveAudience").is_none(), "{shared}");
    same(
        &shared,
        &does(&mut at.runtime, &stranger, get("Book", &written_id)),
    );
    does(
        &mut at.runtime,
        &owner,
        json!({"kind": "delete", "type": "Book", "id": written_id}),
    );

    unseen(&mut at.runtime, &reader, &hidden, &get("Book", &hidden));
    unseen(&mut at.runtime, &reader, &kept, &get("Book", &kept));

    // A lookup by a unique key.
    let lookup = |title: &str| json!({"kind": "lookup", "type": "Book", "key": {"title": title}});
    assert_eq!(
        does(&mut at.runtime, &reader, lookup("Open"))["id"],
        json!(at.book)
    );
    let one = refused(&mut at.runtime, &reader, lookup("Hidden"));
    let none = refused(&mut at.runtime, &reader, lookup("Nowhere"));
    assert_eq!(one.code, Code::NotFound);
    assert_eq!(said(&one, "Hidden", "Nowhere"), said(&none, "", ""));

    // A list, whatever its filter and sort.
    assert_eq!(at.titles(&reader, "Book", "title", json!({})), ["Open"]);
    assert_eq!(at.titles(&stranger, "Book", "title", json!({})), ["Own"]);
    assert_eq!(
        at.titles(
            &owner,
            "Book",
            "title",
            json!({"sort": [{"field": "pages", "desc": true}]})
        ),
        ["Hidden", "Open", "Kept"]
    );
    assert_eq!(
        at.titles(
            &reader,
            "Book",
            "title",
            json!({"filter": {"anyOf": [{"title": {"eq": "Hidden"}}, {"pages": {"gte": 0}}]}})
        ),
        ["Open"]
    );
    assert_eq!(
        at.titles(&system_caller(), "Book", "title", json!({}))
            .len(),
        4
    );
    // A caller who is no principal of an id reads what everyone may.
    let nobody = Caller::new("billing", ["*"]);
    assert!(at.titles(&nobody, "Book", "title", json!({})).is_empty());
    // One the host says is in a team a row names.
    let member = Caller::new(uuid(77), Vec::<String>::new()).in_teams([of(&reader)]);
    assert_eq!(at.titles(&member, "Book", "title", json!({})), ["Open"]);

    // Pages are full, and the last says so.
    for n in 0..5 {
        for (by, title) in [(&owner, format!("o{n}")), (&stranger, format!("x{n}"))] {
            let data = json!({"title": title, "pages": n, "owner": of(by), "audience": "private"});
            does(&mut at.runtime, by, create("Book", data));
        }
    }
    let sorted = json!({"kind": "list", "type": "Book", "sort": [{"field": "pages"}]});
    let (pages, rows) = walk(&mut at.runtime, &stranger, &sorted, &json!(2));
    let titles: Vec<String> = rows.iter().map(|row| text(&row["title"])).collect();
    assert_eq!(pages, [2, 2, 2]);
    assert_eq!(titles, ["x0", "x1", "x2", "x3", "x4", "Own"]);

    // An aggregate counts and folds the caller's rows alone, and has no
    // group of any other.
    let folded = |caller: &Caller, runtime: &mut Runtime, by: Value| {
        does(
            runtime,
            caller,
            json!({"kind": "aggregate", "type": "Book", "groupBy": by,
                "measures": [{"name": "n", "op": "count"}, {"name": "sum", "op": "sum", "field": "pages"}]}),
        )["groups"]
            .clone()
    };
    let all = folded(&reader, &mut at.runtime, json!([]));
    assert_eq!(all, json!([{"key": {}, "measures": {"n": 1, "sum": 10}}]));
    let by_title = folded(&reader, &mut at.runtime, json!([{"field": "title"}]));
    assert_eq!(by_title.as_array().map(Vec::len), Some(1), "{by_title}");
    let by_shelf = folded(&owner, &mut at.runtime, json!([{"field": "shelfId"}]));
    assert_eq!(by_shelf.as_array().map(Vec::len), Some(3), "{by_shelf}");
}

/// What one row says of another is held too: a filter through a relation
/// and the values a behavior computes read the caller's rows alone, and an
/// agent run reads those of whom it acts for.
pub fn reads_through_a_row_hold_every_row(open: Open<'_>, binaries: &Binaries) {
    let mut at = Studio::open(host(open, binaries, &Clock::now()));
    let (owner, reader, hidden) = (at.owner.clone(), at.reader.clone(), at.hidden.clone());

    // A filter through a relation asks nothing of a row the caller does
    // not read.
    for (note, book) in [("on open", &at.book), ("on hidden", &hidden)] {
        does(
            &mut at.runtime,
            &owner,
            create("Note", json!({"text": note, "bookId": book})),
        );
    }
    let through = json!({"filter": {"book": {"pages": {"gte": 0}}}});
    assert_eq!(
        at.titles(&reader, "Note", "text", through.clone()),
        ["on open"]
    );
    let mut both = at.titles(&owner, "Note", "text", through);
    both.sort();
    assert_eq!(both, ["on hidden", "on open"]);
    let either = json!({"kind": "aggregate", "type": "Note", "measures": [{"name": "n", "op": "count"}],
        "filter": {"anyOf": [{"book": {"title": {"eq": "Hidden"}}}, {"text": {"eq": "no"}}]}});
    let counted = does(&mut at.runtime, &reader, either);
    assert_eq!(
        counted["groups"],
        json!([{"key": {}, "measures": {"n": 0}}])
    );

    // Rollups' values fold the rows below that the caller reads.
    let rolled = |caller: &Caller, runtime: &mut Runtime, shelf: &str| {
        does(runtime, caller, get("Shelf", shelf))["rollupsValues"].clone()
    };
    let shelf = at.shelf.clone();
    assert_eq!(
        rolled(&owner, &mut at.runtime, &shelf),
        json!({"count": 2, "pages": 15})
    );
    assert_eq!(
        rolled(&reader, &mut at.runtime, &shelf),
        json!({"count": 1, "pages": 10})
    );

    // An agent run reads what whom it acts for may, unless the row lets no
    // agent in.
    let run = Caller::new(uuid(9), Vec::<String>::new())
        .of_kind("agent")
        .acting_for(of(&reader));
    assert_eq!(at.titles(&run, "Book", "title", json!({})), ["Open"]);
    let book = at.book.clone();
    does(
        &mut at.runtime,
        &owner,
        update("Book", &book, json!({"agentAccess": "none"})),
    );
    assert!(at.titles(&run, "Book", "title", json!({})).is_empty());
    unseen(&mut at.runtime, &run, &book, &get("Book", &book));
    assert_eq!(at.titles(&reader, "Book", "title", json!({})), ["Open"]);
}

/// Every write is held to the row's level before anything else is said of
/// it, and what a refusal or an answer names is what its caller reads.
pub fn writes_hold_every_row(open: Open<'_>, binaries: &Binaries) {
    let mut at = Studio::open(host(open, binaries, &Clock::now()));
    let (owner, reader, commenter, editor, stranger) = (
        at.owner.clone(),
        at.reader.clone(),
        at.commenter.clone(),
        at.editor.clone(),
        at.stranger.clone(),
    );
    let (shelf, book, hidden, closed, own) = (
        at.shelf.clone(),
        at.book.clone(),
        at.hidden.clone(),
        at.closed.clone(),
        at.own.clone(),
    );

    // The row is reached before its version, its patch or its operation's
    // parameters are looked at.
    let stale = |id: &str| json!({"kind": "update", "type": "Book", "id": id, "patch": {"pages": "x"}, "expectedVersion": 99});
    unseen(&mut at.runtime, &stranger, &book, &stale(&book));
    lacks(&mut at.runtime, &reader, "edit", stale(&book));
    let expected = refused(&mut at.runtime, &editor, stale(&book));
    assert_eq!(expected.status, 412, "{expected:?}");
    for (kind, id) in [("delete", &book), ("delete", &hidden)] {
        let request = json!({"kind": kind, "type": "Book", "id": id, "expectedVersion": 99});
        unseen(&mut at.runtime, &stranger, id, &request);
    }
    let bad = operation("Book", &book, "status", "transition", json!({"to": 7}));
    unseen(&mut at.runtime, &stranger, &book, &bad);
    // operationLevels lowers the transition to a commenter's.
    lacks(&mut at.runtime, &reader, "comment", bad);
    let out = operation("Book", &book, "status", "transition", json!({"to": "out"}));
    does(&mut at.runtime, &commenter, out);
    assert_eq!(
        does(&mut at.runtime, &reader, get("Book", &book))["status"],
        "out"
    );
    unseen(
        &mut at.runtime,
        &stranger,
        &book,
        &operation(
            "Book",
            &book,
            "Comments",
            "getMessage",
            json!({"message": 1}),
        ),
    );

    // A unique key another row holds is said to be held, and by which row
    // to a caller who reads it.
    for request in [
        create("Book", json!({"title": "Hidden", "owner": of(&stranger)})),
        update("Book", &own, json!({"title": "Hidden"})),
    ] {
        let conflict = refused(&mut at.runtime, &stranger, request);
        assert_eq!(conflict.code, Code::Conflict);
        assert_eq!(
            conflict.details.as_deref().cloned(),
            json!({"fields": ["title"]}).as_object().cloned(),
            "{conflict:?}"
        );
        assert!(!conflict.message.contains(&hidden), "{conflict:?}");
    }
    let conflict = refused(
        &mut at.runtime,
        &owner,
        update("Book", &book, json!({"title": "Hidden"})),
    );
    assert_eq!(
        conflict
            .details
            .as_deref()
            .and_then(|details| details.get("holder")),
        Some(&json!(hidden))
    );

    // A relation to a row the caller does not read is one to no row.
    unseen(
        &mut at.runtime,
        &reader,
        &hidden,
        &create("Note", json!({"text": "n", "bookId": hidden})),
    );
    let note = text(
        &does(
            &mut at.runtime,
            &owner,
            create("Note", json!({"text": "n", "bookId": hidden})),
        )["id"],
    );
    // One it holds already is no reference its caller makes.
    does(
        &mut at.runtime,
        &reader,
        update("Note", &note, json!({"text": "m", "bookId": hidden})),
    );
    unseen(
        &mut at.runtime,
        &stranger,
        &book,
        &update("Note", &note, json!({"bookId": book})),
    );

    // A create under a parent, and a move there.
    let under = |shelf: &str| {
        create(
            "Book",
            json!({"title": "New", "owner": of(&reader), "shelfId": shelf}),
        )
    };
    lacks(&mut at.runtime, &reader, "edit", under(&shelf));
    lacks(&mut at.runtime, &commenter, "edit", under(&shelf));
    unseen(&mut at.runtime, &stranger, &shelf, &under(&shelf));
    let made = does(&mut at.runtime, &editor, under(&shelf));
    assert_eq!(made["shelfId"], json!(shelf));
    let made = text(&made["id"]);
    unseen(
        &mut at.runtime,
        &editor,
        &closed,
        &update("Book", &made, json!({"shelfId": closed})),
    );
    unseen(
        &mut at.runtime,
        &stranger,
        &shelf,
        &update("Book", &own, json!({"shelfId": shelf})),
    );
    does(
        &mut at.runtime,
        &editor,
        update("Book", &made, json!({"shelfId": null, "pages": 3})),
    );

    // Whom a row is shared with, its owner included.
    for patch in [
        json!({"owner": of(&editor)}),
        json!({"audience": "private"}),
        json!({"audienceNamed": [of(&stranger)]}),
        json!({"audienceComment": []}),
    ] {
        lacks(
            &mut at.runtime,
            &editor,
            "share",
            update("Shelf", &shelf, patch),
        );
    }
    let sharer = Caller::new(of(&editor), ["studio.share"]);
    does(
        &mut at.runtime,
        &sharer,
        update("Shelf", &shelf, json!({"audienceNamed": [of(&reader)]})),
    );
    // A Book names no permission, so its owner alone shares it.
    lacks(
        &mut at.runtime,
        &sharer,
        "share",
        update("Book", &book, json!({"audience": "everyone"})),
    );

    // A row with readers alone is its readers' to change, an agent's only
    // where it follows their role.
    let slip = |by: &Caller, more: Value| {
        let mut data = json!({"owner": of(by), "text": "s"});
        for (name, value) in more.as_object().into_iter().flatten() {
            data[name] = value.clone();
        }
        create("Slip", data)
    };
    let named =
        json!({"audience": "named", "audienceNamed": [of(&reader)], "agentAccess": "readOnly"});
    let shared = text(&does(&mut at.runtime, &owner, slip(&owner, named))["id"]);
    does(
        &mut at.runtime,
        &reader,
        update("Slip", &shared, json!({"text": "t"})),
    );
    let run = Caller::new(uuid(9), Vec::<String>::new())
        .of_kind("agent")
        .acting_for(of(&reader));
    does(&mut at.runtime, &run, get("Slip", &shared));
    let kept = update("Slip", &shared, json!({"text": "u"}));
    unseen(&mut at.runtime, &run, &shared, &kept);

    // A delete a relation restricts names the row that restricts it to a
    // caller who reads it.
    let tag = text(&does(&mut at.runtime, &owner, create("Tag", json!({"name": "t"})))["id"]);
    let holder = json!({"tagId": tag});
    let holder = text(&does(&mut at.runtime, &owner, slip(&owner, holder))["id"]);
    let drop = json!({"kind": "delete", "type": "Tag", "id": tag});
    let blind = refused(&mut at.runtime, &stranger, drop.clone());
    assert_eq!(blind.code, Code::Conflict);
    assert!(
        !serde_json::to_string(&blind)
            .expect("JSON")
            .contains(&holder),
        "{blind:?}"
    );
    let seen = refused(&mut at.runtime, &owner, drop);
    assert!(seen.message.contains(&holder), "{seen:?}");

    // A batch holds each item, and a refused one takes the rest with it.
    let batch = |items: Value| json!({"kind": "batch", "items": items});
    let mixed = batch(json!([
        update("Book", &own, json!({"pages": 41})),
        update("Book", &book, json!({"pages": 11})),
    ]));
    unseen(&mut at.runtime, &stranger, &book, &mixed);
    assert_eq!(
        does(&mut at.runtime, &stranger, get("Book", &own))["pages"],
        40
    );
    let made_both = does(
        &mut at.runtime,
        &editor,
        batch(json!([
            create("Shelf", json!({"name": "Batch", "owner": of(&editor)})),
            update("Book", &book, json!({"pages": 12})),
        ])),
    );
    assert_eq!(
        made_both["results"][0]["effectiveAudience"],
        json!([of(&editor)]),
        "{made_both}"
    );

    // A cascade goes with the row, and names the rows its caller read.
    let gone = does(
        &mut at.runtime,
        &editor,
        json!({"kind": "delete", "type": "Shelf", "id": shelf}),
    );
    assert!(gone.to_string().contains(&book), "{gone}");
    assert!(!gone.to_string().contains(&at.kept), "{gone}");
    let kept = at.kept.clone();
    assert_eq!(
        refused(&mut at.runtime, &system_caller(), get("Book", &kept)).code,
        Code::NotFound
    );
}

/// An operation of the table answers its caller's rows and writes none it
/// may not, and the background's own runs reach every row.
pub fn table_operations_and_the_background(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut at = Studio::open(host(open, binaries, &clock));
    let (owner, stranger) = (at.owner.clone(), at.stranger.clone());
    let worker = |by: &Caller, name: &str, priority: i64| {
        create(
            "Worker",
            json!({"owner": of(by), "name": name, "priority": priority}),
        )
    };
    does(&mut at.runtime, &owner, worker(&owner, "first", 1));
    let pick = json!({"kind": "tableOperation", "type": "Worker", "use": "Pool", "operation": "pick", "params": {}});
    let none = does(&mut at.runtime, &stranger, pick.clone());
    assert!(!none.to_string().contains("first"), "{none}");
    let theirs = text(&does(&mut at.runtime, &stranger, worker(&stranger, "second", 2))["id"]);
    assert_eq!(
        does(&mut at.runtime, &stranger, pick.clone())["member"]["key"],
        json!(theirs)
    );
    let first = does(&mut at.runtime, &owner, pick.clone());
    assert_ne!(first["member"]["key"], json!(theirs), "{first}");

    // A worker named to a team outranks both: who is in the team picks it,
    // who is not does not, and the host's own run picks among every one
    // (#1260).
    let team = uuid(0x7ea);
    let mut shared = worker(&owner, "shared", 0);
    shared["data"]["audience"] = json!("named");
    shared["data"]["audienceNamed"] = json!([team]);
    let shared = text(&does(&mut at.runtime, &owner, shared)["id"]);
    let member = Caller::new(of(&stranger), Vec::<String>::new()).in_teams([team]);
    for (by, key) in [
        (&stranger, &theirs),
        (&member, &shared),
        (&system_caller(), &shared),
    ] {
        let picked = does(&mut at.runtime, by, pick.clone());
        assert_eq!(picked["member"]["key"], json!(key), "{by:?}: {picked}");
    }
    // With both out, the soonest time is the one of the workers the caller
    // sees: the shared one's, which is the sooner, for the member alone.
    let now = clock.get();
    let out = |id: &str, until: i64| {
        operation(
            "Worker",
            id,
            "Pool",
            "markOut",
            json!({"until": until, "reason": "quota"}),
        )
    };
    does(&mut at.runtime, &owner, out(&shared, now + 60_000));
    does(&mut at.runtime, &stranger, out(&theirs, now + 120_000));
    for (by, until) in [(&stranger, now + 120_000), (&member, now + 60_000)] {
        let picked = does(&mut at.runtime, by, pick.clone());
        assert_eq!(picked, json!({"member": null, "until": until}), "{by:?}");
    }

    // Steps everyone reads, one of which is private: an arrange of the
    // table that names it is the arrange of a row that is not there.
    let step = |by: &Caller, title: &str, audience: &str| {
        create(
            "Step",
            json!({"owner": of(by), "title": title, "audience": audience}),
        )
    };
    let mut steps = Vec::new();
    for (title, audience) in [("a", "everyone"), ("b", "everyone"), ("c", "private")] {
        steps.push(text(
            &does(&mut at.runtime, &owner, step(&owner, title, audience))["id"],
        ));
    }
    let arrange = |keys: Value| json!({"kind": "tableOperation", "type": "Step", "use": "rank", "operation": "arrange", "params": {"ids": keys}});
    unseen(
        &mut at.runtime,
        &stranger,
        &steps[2],
        &arrange(json!([steps[2], steps[0]])),
    );
    does(
        &mut at.runtime,
        &stranger,
        arrange(json!([steps[1], steps[0]])),
    );
    // An agent run that may read the steps and not write them.
    does(
        &mut at.runtime,
        &owner,
        update("Step", &steps[0], json!({"agentAccess": "readOnly"})),
    );
    let run = Caller::new(uuid(9), Vec::<String>::new())
        .of_kind("agent")
        .acting_for(of(&stranger));
    let held = refused(&mut at.runtime, &run, arrange(json!([steps[0], steps[1]])));
    assert_eq!(held.code, Code::NotFound, "{held:?}");

    // A deadline of a private row fires, and its owner reads what it did.
    let ticket = create("Ticket", json!({"owner": of(&owner), "title": "t"}));
    let ticket = text(&does(&mut at.runtime, &owner, ticket)["id"]);
    clock.advance(3_600_001);
    at.runtime.run_due().expect("the background runs");
    assert_eq!(
        does(&mut at.runtime, &owner, get("Ticket", &ticket))["status"],
        "escalated"
    );
    unseen(&mut at.runtime, &stranger, &ticket, &get("Ticket", &ticket));
}

pub(super) fn http(
    runtime: &mut Runtime,
    caller: &Caller,
    (method, path): (&str, &str),
    body: Option<Value>,
    more: &[(&str, &str)],
) -> HttpResponse {
    let (path, query) = path.split_once('?').unwrap_or((path, ""));
    let mut headers: Vec<(String, String)> = more
        .iter()
        .map(|(name, value)| ((*name).to_owned(), (*value).to_owned()))
        .collect();
    let body = body.map(|body| {
        headers.push(("Content-Type".to_owned(), JSON.to_owned()));
        body.to_string().into_bytes()
    });
    let request = HttpRequest {
        method: method.into(),
        path: format!("/namespaces/default{path}"),
        query: query.into(),
        headers,
        body,
    };
    match runtime.http(Some(caller), &request, "req-1") {
        Served::Response(response) => response,
        other => panic!("{method} {path} served {other:?}"),
    }
}

fn stream(runtime: &mut Runtime, caller: &Caller) -> (EventsQuery, hub::Subscription) {
    let request = HttpRequest {
        method: "GET".into(),
        path: "/namespaces/default/events".into(),
        query: "signals=1&after=head".into(),
        headers: vec![("Accept".into(), "text/event-stream".into())],
        body: None,
    };
    match runtime.http(Some(caller), &request, "req-1") {
        Served::Stream { query, caller } => {
            let open = hub::Subscription::open(runtime.hub(), &caller, &query);
            (query, open)
        }
        other => panic!("no stream: {other:?}"),
    }
}

/// The event queue and the signals reach a caller about the rows it reads,
/// a page says nothing of the ones it left out, a tool is held as the
/// request it makes, and an agent run names whom it acts for only with
/// leave to.
pub fn events_signals_and_tools_hold_every_row(open: Open<'_>, binaries: &Binaries) {
    let mut at = Studio::open(host(open, binaries, &Clock::now()));
    let (owner, reader, stranger) = (at.owner.clone(), at.reader.clone(), at.stranger.clone());
    let (book, hidden, own) = (at.book.clone(), at.hidden.clone(), at.own.clone());
    let kept = at.kept.clone();
    let post = |id: &str| {
        operation(
            "Book",
            id,
            "Moderation",
            "report",
            json!({"reason": "spam"}),
        )
    };

    let (query, theirs) = stream(&mut at.runtime, &stranger);
    let (_, readers) = stream(&mut at.runtime, &reader);
    does(&mut at.runtime, &owner, post(&book));
    does(&mut at.runtime, &stranger, post(&own));
    does(&mut at.runtime, &owner, post(&hidden));
    does(&mut at.runtime, &owner, post(&kept));

    let page = |runtime: &mut Runtime, caller: &Caller, query: &str| {
        let answer = http(
            runtime,
            caller,
            ("GET", &format!("/events{query}")),
            None,
            &[],
        );
        assert_eq!(answer.status, 200, "{:?}", answer.json());
        answer.json()["data"].clone()
    };
    let about = |page: &Value| -> Vec<String> {
        let mut ids: Vec<String> = page["events"]
            .as_array()
            .expect("events")
            .iter()
            .map(|event| text(&event["instanceId"]))
            .collect();
        ids.dedup();
        ids
    };
    let all = page(&mut at.runtime, &owner, "");
    assert!(about(&all).contains(&hidden), "{all}");
    let read = page(&mut at.runtime, &reader, "");
    assert_eq!(about(&read), std::slice::from_ref(&book), "{read}");
    // The two events after the reader's last are not there for it: no
    // more, and the cursor it reads on from is its own last event's.
    assert_eq!(read["more"], false, "{read}");
    let last = read["events"].as_array().and_then(|events| events.last());
    assert_eq!(read["next"], last.expect("an event")["cursor"], "{read}");
    let head = page(&mut at.runtime, &reader, "?after=head");
    assert_eq!(head["next"], read["next"], "{head}");
    let named = page(
        &mut at.runtime,
        &reader,
        &format!("?schema=Book&instanceId={hidden}"),
    );
    assert_eq!(named["events"], json!([]), "{named}");
    let (events, _) = at
        .runtime
        .events_since(&stranger, &query, 0)
        .expect("the stream's events");
    assert!(!events.is_empty());
    assert!(events.iter().all(|event| event.id == own), "{events:?}");

    // A signal of a row reaches who reads the row, and says nothing of who
    // else does.
    let typing = |id: &str| json!({"kind": "signal", "type": "Book", "id": id, "behavior": "Comments", "name": "typing", "data": {}});
    unseen(&mut at.runtime, &stranger, &book, &typing(&book));
    theirs.drain();
    readers.drain();
    does(&mut at.runtime, &owner, typing(&book));
    does(&mut at.runtime, &owner, typing(&hidden));
    does(&mut at.runtime, &stranger, typing(&own));
    let heard: Vec<String> = theirs
        .drain()
        .into_iter()
        .map(|signal| signal.instance_id)
        .collect();
    assert_eq!(heard, std::slice::from_ref(&own));
    let heard = readers.drain();
    assert_eq!(heard.len(), 1, "{heard:?}");
    let frame = superschematic_rules_handler::signals::frame(&heard[0]);
    assert!(!frame.contains("readers"), "{frame}");

    // The rows of an event that are gone are no caller's.
    does(
        &mut at.runtime,
        &owner,
        json!({"kind": "delete", "type": "Book", "id": hidden}),
    );
    let after = page(&mut at.runtime, &owner, "");
    assert!(!about(&after).contains(&hidden), "{after}");

    // A tool makes the request a caller would.
    let tools = at.runtime.tools(&reader).expect("the tools");
    let named = |kind: &str| {
        let tool = tools
            .iter()
            .find(|tool| tool["call"]["kind"] == kind && tool["call"]["type"] == "Book")
            .unwrap_or_else(|| panic!("no tool of {kind}: {tools:?}"));
        text(&tool["tool"]["name"])
    };
    let (list, read, create_tool) = (named("list"), named("get"), named("create"));
    let mut calls = |name: &str, arguments: Value| {
        at.runtime
            .call_tool(&reader, name, arguments.as_object().expect("arguments"))
            .expect("the tools")
            .expect("a tool offered")
    };
    let listed = calls(&list, json!({})).expect("a list");
    assert_eq!(listed["items"].as_array().map(Vec::len), Some(1));
    let kept = calls(&read, json!({"id": at.kept})).expect_err("a row kept from it");
    assert_eq!(kept.code, Code::NotFound);
    let schema = tools
        .iter()
        .find(|tool| tool["tool"]["name"] == json!(create_tool))
        .map(|tool| tool["tool"].to_string())
        .expect("the tool");
    assert!(schema.contains("audienceNamed") && !schema.contains("effectiveAudience"));
    let described = does(
        &mut at.runtime,
        &reader,
        json!({"kind": "describe", "type": "Book"}),
    );
    let entry = |name: &str| {
        described["fields"]
            .as_array()
            .and_then(|fields| fields.iter().find(|field| field["name"] == name))
            .cloned()
            .unwrap_or_else(|| panic!("no {name}: {described}"))
    };
    assert_eq!(entry("effectiveAudience")["readOnly"], true);
    assert!(entry("audience").get("readOnly").is_none());

    // Whom an agent run acts for widens what it reads, so its header names
    // one its host did not only with leave to.
    let run = Caller::new(uuid(9), Vec::<String>::new()).of_kind("agent");
    let at_book = format!("/schemas/Book/instances/{book}");
    let acting = [("Acting-For", of(&reader))];
    let answer = |runtime: &mut Runtime, caller: &Caller, more: &[(&str, &str)]| {
        http(runtime, caller, ("GET", &at_book), None, more).status
    };
    assert_eq!(answer(&mut at.runtime, &run, &[]), 404);
    assert_eq!(answer(&mut at.runtime, &run, &acting), 403);
    let allowed = Caller::new(uuid(9), ["actFor"]).of_kind("agent");
    assert_eq!(answer(&mut at.runtime, &allowed, &acting), 200);
    // A user who acts for another reads no more for it.
    assert_eq!(answer(&mut at.runtime, &stranger, &acting), 404);
}

/// A Note with the audience given, or none, and an Item that inherits its.
fn notes(audience: Option<Value>, item: Option<Value>) -> Value {
    let mut types = json!({
        "Note": {"name": "Note", "role": "DBTable", "fields": [
            key(),
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true}
        ]},
        "Item": {"name": "Item", "role": "DBTable", "fields": [
            key(),
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
            {"name": "note", "typeRef": {"name": "Note"}, "relation": {"type": "Note", "onDelete": "CASCADE"}}
        ]}
    });
    for (name, audience) in [("Note", audience), ("Item", item)] {
        if let Some(audience) = audience {
            types[name]["audience"] = audience;
        }
    }
    document(types)
}

/// A publish that gives a table with rows an audience, changes it, adds
/// its levels and takes it off resolves every row as a build's migration
/// does.
pub fn publishes_resolve_every_row(open: Open<'_>, binaries: &Binaries) {
    let mut runtime = host(open, binaries, &Clock::now());
    let publish = |runtime: &mut Runtime, document: Value| {
        let mut publish = Publish::of(vec![document]);
        let plan = runtime.plan(&publish).expect("a plan");
        for hazard in plan["hazards"].as_array().expect("hazards") {
            publish = publish.allow(text(&hazard["id"]));
        }
        runtime.publish(&publish).expect("a publish")
    };
    let (owner, reader) = (
        Caller::new(uuid(1), Vec::<String>::new()),
        Caller::new(uuid(2), Vec::<String>::new()),
    );
    let inherits = || Some(json!({"owner": "owner", "inheritFrom": "note"}));
    publish(&mut runtime, notes(None, None));
    let note = does(
        &mut runtime,
        &owner,
        create("Note", json!({"owner": of(&owner), "title": "n"})),
    );
    assert!(note.get("audience").is_none(), "{note}");
    let note = text(&note["id"]);
    let item = create("Item", json!({"owner": of(&owner), "noteId": note}));
    let item = text(&does(&mut runtime, &owner, item)["id"]);
    does(&mut runtime, &reader, get("Note", &note));

    // Private by default: the row there takes the default.
    let private = json!({"owner": "owner", "default": "private"});
    publish(&mut runtime, notes(Some(private), inherits()));
    unseen(&mut runtime, &reader, &note, &get("Note", &note));
    unseen(&mut runtime, &reader, &item, &get("Item", &item));
    let row = does(&mut runtime, &owner, get("Item", &item));
    assert_eq!(row["audience"], "inherit", "{row}");
    assert_eq!(row["effectiveAudience"], json!([of(&owner)]), "{row}");
    does(
        &mut runtime,
        &owner,
        update(
            "Note",
            &note,
            json!({"audience": "named", "audienceNamed": [of(&reader)]}),
        ),
    );
    does(
        &mut runtime,
        &reader,
        update("Note", &note, json!({"title": "changed by a reader"})),
    );

    // With levels, a reader is one: it no longer writes.
    let levels = |mut audience: Value| {
        audience["levels"] = json!(LEVELS);
        audience
    };
    publish(
        &mut runtime,
        notes(
            Some(levels(json!({"owner": "owner", "default": "private"}))),
            inherits().map(levels),
        ),
    );
    does(&mut runtime, &reader, get("Item", &item));
    for (type_name, id, patch) in [
        ("Note", &note, json!({"title": "again"})),
        ("Item", &item, json!({"noteId": null})),
    ] {
        lacks(&mut runtime, &reader, "edit", update(type_name, id, patch));
    }
    does(
        &mut runtime,
        &owner,
        update("Note", &note, json!({"audienceEdit": [of(&reader)]})),
    );
    does(
        &mut runtime,
        &reader,
        update("Item", &item, json!({"owner": of(&owner)})),
    );

    // Off the table, no row is kept.
    let stranger = Caller::new(uuid(5), Vec::<String>::new());
    unseen(&mut runtime, &stranger, &note, &get("Note", &note));
    publish(&mut runtime, notes(None, None));
    let row = does(&mut runtime, &stranger, get("Note", &note));
    assert!(row.get("audience").is_none(), "{row}");
}

/// An audience a queue passes down is resolved by the background, as a
/// build's worker resolves it: until it has run, a page keeps the audience
/// it had, for a reader who gains it and for one who loses it, in a read of
/// one row and in a list's and an aggregate's query alike. Any server of
/// the environment may run it, and the queue's class is no type.
pub fn a_queue_passes_an_audience_down(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock).with_drain(Drain::WhenAsked);
    let folders = fixture(binaries, "fixture-audience-queue-db/src/folders.schema.ts");
    let published = runtime
        .publish(&Publish::of(vec![folders.clone()]))
        .expect("the folders publish");
    assert_eq!(published["versions"], json!({"Folder": 1, "Page": 1}));
    let person = |n: u128| Caller::new(uuid(n), Vec::<String>::new());
    let (owner, reader) = (person(1), person(2));
    let now = "2026-01-02T03:04:05.000Z";
    let folder = create(
        "Folder",
        json!({"name": "f", "owner": of(&owner), "audience": "private", "createdAt": now}),
    );
    let folder = text(&does(&mut runtime, &owner, folder)["id"]);
    // More pages than one statement resolves.
    const PAGES: usize = 503;
    let mut page = String::new();
    for n in 0..PAGES {
        let data = json!({"title": format!("p{n:03}"), "folderId": folder, "createdAt": now});
        page = text(&does(&mut runtime, &owner, create("Page", data))["id"]);
    }
    let own = json!({"title": "own", "folderId": folder, "audience": "private", "createdAt": now});
    does(&mut runtime, &owner, create("Page", own));

    let count = |runtime: &mut Runtime, caller: &Caller| {
        does(
            runtime,
            caller,
            json!({"kind": "aggregate", "type": "Page", "measures": [{"name": "n", "op": "count"}]}),
        )["groups"][0]["measures"]["n"]
            .clone()
    };
    let share = |audience: &str| update("Folder", &folder, json!({"audience": audience}));
    assert_eq!(count(&mut runtime, &owner), PAGES + 1);
    unseen(&mut runtime, &reader, &page, &get("Page", &page));

    // The reader gains the folder at once and its pages when the
    // background has run, here on another server of the environment.
    does(&mut runtime, &owner, share("everyone"));
    does(&mut runtime, &reader, get("Folder", &folder));
    unseen(&mut runtime, &reader, &page, &get("Page", &page));
    assert_eq!(count(&mut runtime, &reader), 0);
    host(open, binaries, &clock)
        .run_due()
        .expect("another server's background");
    does(&mut runtime, &reader, get("Page", &page));
    assert_eq!(count(&mut runtime, &reader), PAGES);

    // It loses them the same way.
    does(&mut runtime, &owner, share("private"));
    unseen(&mut runtime, &reader, &folder, &get("Folder", &folder));
    does(&mut runtime, &reader, get("Page", &page));
    runtime.run_due().expect("the background runs");
    unseen(&mut runtime, &reader, &page, &get("Page", &page));
    assert_eq!(count(&mut runtime, &reader), 0);
    assert_eq!(count(&mut runtime, &owner), PAGES + 1);

    // A host that drains after each request leaves no window behind an
    // answer.
    let mut runtime = host(open, binaries, &clock);
    does(&mut runtime, &owner, share("everyone"));
    assert_eq!(count(&mut runtime, &reader), PAGES);

    // The queue's messages are no rows of a type.
    let listed = json!({"kind": "list", "type": "AudienceResolving"});
    assert_eq!(refused(&mut runtime, &owner, listed).code, Code::NotFound);

    // A publish that takes the queue off, with a message still on it,
    // resolves every row in its own steps, and leaves nothing to run.
    let mut runtime = host(open, binaries, &clock).with_drain(Drain::WhenAsked);
    does(&mut runtime, &owner, share("private"));
    let mut inline = folders;
    let types = inline["types"].as_object_mut().expect("types");
    types.remove("AudienceResolving");
    types["Page"]["audience"]
        .as_object_mut()
        .expect("an audience")
        .remove("queue");
    let mut publish = Publish::of(vec![inline]);
    let plan = runtime.plan(&publish).expect("a plan");
    for hazard in plan["hazards"].as_array().expect("hazards") {
        publish = publish.allow(text(&hazard["id"]));
    }
    runtime.publish(&publish).expect("a publish");
    runtime.run_due().expect("the background runs");
    assert_eq!(count(&mut runtime, &reader), 0);
}

/// A development store's rows move under the audience the published
/// document gives them (decision 5): a row with fields of the audience of
/// its own keeps them, one without takes the declaration's default, and
/// neither is held to who runs the move.
pub fn a_move_gives_every_row_its_audience<S: Store>(
    open: Open<'_>,
    binaries: &Binaries,
    dev: &mut superschematic_rules_dev::Dev<S>,
) {
    let (owner, friend) = (uuid(1), uuid(2));
    let id = |name: &str| json!({"name": name, "typeRef": {"name": "Identity.UUID"}});
    let of = |name: &str, extra: Vec<Value>| {
        let mut fields = vec![
            json!({"name": "id", "typeRef": {"name": "Identity.UUID"}, "key": true}),
            id("owner"),
            json!({"name": "title", "typeRef": {"name": "string"}}),
        ];
        fields.extend(extra);
        json!({"kind": "General", "name": name, "types": {name: {"name": name, "role": "EmbeddedStruct", "fields": fields}}})
    };
    let to_folder =
        json!({"name": "folder", "typeRef": {"name": "Folder"}, "relation": {"type": "Folder"}});
    let mut named = id("audienceNamed");
    named["typeRef"]["isArray"] = json!(true);
    let given = vec![
        json!({"name": "audience", "typeRef": {"name": "string"}}),
        named,
    ];
    let me = Caller::new("developer", Vec::<String>::new());
    let mut ask = |request: Value| {
        let request = serde_json::from_value(request).expect("a request");
        dev.request(&me, &request)
            .unwrap_or_else(|refusal| panic!("{request:?}: {refusal:?}"))
    };
    for (name, extra) in [("Folder", given), ("Leaf", vec![to_folder.clone()])] {
        ask(json!({"kind": "define", "document": of(name, extra)}));
        ask(json!({"kind": "publish", "type": name}));
    }
    let mut keys = 0x100..;
    let mut next = || keys.next().expect("a key");
    let shared = text(
        &ask(
            json!({"kind": "create", "type": "Folder", "data": {"id": uuid(next()), "owner": owner, "title": "Shared",
            "audience": "named", "audienceNamed": [friend]}}),
        )["id"],
    );
    let plain = text(
        &ask(
            json!({"kind": "create", "type": "Folder", "data": {"id": uuid(next()), "owner": owner, "title": "Plain"}}),
        )["id"],
    );
    for (title, folder) in [("In shared", &shared), ("In plain", &plain)] {
        ask(json!({"kind": "create", "type": "Leaf",
            "data": {"id": uuid(next()), "owner": owner, "title": title, "folderId": folder}}));
    }

    // The tables the rows move to declare the audience.
    let table = |name: &str, audience: Value, extra: Vec<Value>| {
        let mut fields = vec![
            key(),
            id("owner"),
            json!({"name": "title", "typeRef": {"name": "string"}}),
        ];
        fields[1]["required"] = json!(true);
        fields.extend(extra);
        json!({"name": name, "role": "DBTable", "audience": audience, "fields": fields})
    };
    let document = json!({"name": "tree-db", "kind": "DB", "scalars": scalars(), "types": {
        "Folder": table("Folder", json!({"owner": "owner", "default": "private"}), Vec::new()),
        "Leaf": table("Leaf", json!({"owner": "owner", "inheritFrom": "folder"}), vec![to_folder]),
    }});
    let mut runtime = host(open, binaries, &Clock::now()).with_runner(me.clone());
    let moved = runtime
        .publish_from(dev.store(), &Publish::of(vec![document]))
        .expect("the rows move");
    assert_eq!(moved["rows"], json!({"replayed": 4, "refused": []}));
    let mut titles = |who: &str, type_name: &str| -> Vec<String> {
        let caller = Caller::new(who, Vec::<String>::new());
        let listed = does(
            &mut runtime,
            &caller,
            json!({"kind": "list", "type": type_name}),
        );
        let mut titles: Vec<String> = listed["items"]
            .as_array()
            .expect("rows")
            .iter()
            .map(|row| text(&row["title"]))
            .collect();
        titles.sort();
        titles
    };
    assert_eq!(titles(&owner, "Folder"), ["Plain", "Shared"]);
    assert_eq!(titles(&owner, "Leaf"), ["In plain", "In shared"]);
    assert_eq!(titles(&friend, "Folder"), ["Shared"]);
    assert_eq!(titles(&friend, "Leaf"), ["In shared"]);
    assert_eq!(titles("developer", "Folder"), [""; 0]);
}

/// A behavior named Comments whose namespace operations read, and write
/// beside, the messages of every type that composes it. The core has none
/// of its own (#713), and a project's behavior may.
struct EveryMessage;

impl Behavior for EveryMessage {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Comments")
            .sub_table(TableDecl::new("messages", "id", ["id", "body"]))
            .namespace_operation("search", false)
            .namespace_operation("claim", true)
    }

    fn parse_config(
        &self,
        config: &Value,
        _target: &ConfigTarget<'_>,
    ) -> Result<Value, ConfigError> {
        Ok(config.clone())
    }

    fn namespace(&self, cx: &NamespaceCx<'_>, _name: &str, params: &Value) -> Hook<Value> {
        let mut said = Vec::new();
        for (spec, used) in cx.uses()? {
            for row in &cx.read_rows(&spec.name, &Map::new(), &[], None)?.rows {
                for message in cx.sub_rows(&spec.name, &row.key, used.id(), "messages")? {
                    said.push(message.values.get("body").cloned().unwrap_or_default());
                }
            }
            // A row named by its key is held alike.
            for key in params["keys"].as_array().into_iter().flatten() {
                let key = key.as_str().unwrap_or_default();
                let found = cx.sub_rows(&spec.name, key, used.id(), "messages")?.len();
                said.push(json!(found));
            }
        }
        Ok(json!(said))
    }
}

/// An operation of the namespace as a whole reads the rows its caller may
/// read alone, and one that writes is the host's own caller's.
pub fn namespace_operations_hold_every_row(open: Open<'_>, binaries: &Binaries) {
    let owner = Caller::new(uuid(1), Vec::<String>::new());
    let friend = Caller::new(uuid(2), Vec::<String>::new());
    let clock = Clock::now();
    let mut runtime = host(open, binaries, &clock);
    let topic = json!({"name": "topics-db", "kind": "DB", "scalars": scalars(), "types": {
        "Topic": {"name": "Topic", "role": "DBTable",
            "audience": {"owner": "owner", "default": "private"},
            "behaviors": [{"name": "Comments", "implements": true, "config": {}}],
            "fields": [key(), {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}]}
    }});
    runtime
        .publish(&Publish::of(vec![topic]))
        .expect("the topics publish");
    let mut keys = Vec::new();
    for (body, audience) in [("kept", "private"), ("open", "everyone")] {
        let made = does(
            &mut runtime,
            &owner,
            create(
                "Topic",
                json!({"owner": owner.subject, "audience": audience}),
            ),
        );
        let id = text(&made["id"]);
        does(
            &mut runtime,
            &owner,
            operation("Topic", &id, "Comments", "post", json!({"body": body})),
        );
        keys.push(id);
    }

    let mut core = Core::new();
    core.push(EveryMessage);
    let declarations = Declarations::ported();
    let handler = Handler::new(&core, &declarations).with_reading(Reading::Queries);
    let mut ask = |caller: &Caller, operation: &str| {
        let request = Request::NamespaceOperation {
            behavior: "Comments".into(),
            operation: operation.into(),
            params: json!({"keys": keys}),
        };
        let context = Context::new(caller.clone(), 1, "r1", 7);
        serve(&handler, runtime.store(), &request, &context)
    };
    let sorted = |answer: Result<Value, Refusal>| {
        let answer = answer.expect("what was said");
        let mut said: Vec<String> = answer
            .as_array()
            .expect("a list")
            .iter()
            .map(Value::to_string)
            .collect();
        said.sort();
        said.join(" ")
    };
    assert_eq!(sorted(ask(&owner, "search")), r#""kept" "open" 1 1"#);
    assert_eq!(sorted(ask(&friend, "search")), r#""open" 0 1"#);
    assert_eq!(
        sorted(ask(&system_caller(), "claim")),
        r#""kept" "open" 1 1"#
    );
    let refused = ask(&owner, "claim").expect_err("a write across the namespace");
    assert_eq!(refused.code, Code::Forbidden, "{refused:?}");
    assert!(refused.message.contains("Topic"), "{refused:?}");
}
