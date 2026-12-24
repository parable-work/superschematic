//! `Tree` (#1360) on published tables, on each database: moves, a trash that
//! comes back whole, in part or under another parent, its purge, what an
//! audience keeps out of a delete's reach, and moves two servers make at
//! once. A table with no soft delete answers as development mode does.

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_dev::Dev;
use superschematic_rules_handler::values::base62;
use superschematic_rules_handler::Request;
use superschematic_rules_runtime::{type_document, Binaries, Publish, Runtime};

use super::{host, key, scalars, Clock, Open};

const DAY: i64 = 86_400_000;

/// A key by its number, in the wire form a request names a row by.
fn id(n: u128) -> String {
    base62((0x4000_u128 << 64) | (0x8000_u128 << 48) | n)
}

fn person(n: u128) -> Caller {
    Caller::new(id(n), Vec::<String>::new())
}

/// A wiki's page, read and edited by whom its parent's is unless it names
/// its own, and a folder a delete deletes for good.
fn wiki() -> Value {
    let title = json!({"name": "title", "typeRef": {"name": "string"}, "required": true});
    json!({"name": "wiki-db", "kind": "DB", "scalars": scalars(), "types": {
        "Page": {"name": "Page", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "parent", "levels": ["read", "comment", "edit"]},
            "behaviors": [
                {"name": "Tree", "implements": true, "config": {
                    "parent": "parent", "order": "rank", "label": "title", "maxDepth": 6, "trash": {"purgeAfterDays": 30}}},
                {"name": "Ordered", "field": "rank", "config": {"within": "parent"}}
            ],
            "fields": [key(), title,
                {"name": "parent", "typeRef": {"name": "Page"}, "relation": {"type": "Page", "onDelete": "SET NULL"}},
                {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
                {"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}}]},
        "Folder": {"name": "Folder", "role": "DBTable",
            "behaviors": [
                {"name": "Tree", "implements": true, "config": {"parent": "parent", "order": "rank", "label": "title", "maxDepth": 4}},
                {"name": "Ordered", "field": "rank", "config": {"within": "parent"}}
            ],
            "fields": [key(), title,
                {"name": "parent", "typeRef": {"name": "Folder"}, "relation": {"type": "Folder"}}]}
    }})
}

fn move_to(type_name: &str, n: u128, params: Value) -> Value {
    json!({"kind": "operation", "type": type_name, "id": id(n), "use": "Tree", "operation": "moveTo", "params": params})
}

fn read(type_name: &str, n: u128, name: &str, params: Value) -> Value {
    json!({"kind": "operation", "type": type_name, "id": id(n), "use": "Tree", "operation": name, "params": params})
}

fn delete(type_name: &str, n: u128) -> Value {
    json!({"kind": "delete", "type": type_name, "id": id(n)})
}

fn restore(n: u128, patch: Value) -> Value {
    json!({"kind": "restore", "type": "Page", "id": id(n), "patch": patch})
}

/// A veto's own code, or the refusal's.
fn why(refusal: &Refusal) -> String {
    let refusal = serde_json::to_value(refusal).expect("a refusal");
    refusal
        .pointer("/details/vetoCode")
        .or_else(|| refusal.get("code"))
        .and_then(Value::as_str)
        .map_or_else(|| refusal.to_string(), str::to_owned)
}

struct Wiki {
    runtime: Runtime,
}

impl Wiki {
    fn ok(&mut self, by: &Caller, request: Value) -> Value {
        self.runtime
            .answer(by, &request)
            .unwrap_or_else(|refusal| panic!("{request} was refused: {refusal:?}"))
    }

    fn refused(&mut self, by: &Caller, request: Value) -> String {
        match self.runtime.answer(by, &request) {
            Err(refusal) => why(&refusal),
            Ok(answer) => panic!("{request} answered {answer}"),
        }
    }

    /// 1 > 2 > 4, 1 > 3, and 9 beside them, each `by`'s.
    fn plant(&mut self, by: &Caller) {
        for (n, parent) in [
            (1, None),
            (2, Some(1)),
            (3, Some(1)),
            (4, Some(2)),
            (9, None),
        ] {
            self.page(by, n, parent, json!({}));
        }
    }

    fn page(&mut self, by: &Caller, n: u128, parent: Option<u128>, more: Value) {
        let mut data = json!({"id": id(n), "title": format!("p{n}"), "owner": by.subject, "parentId": parent.map(id)});
        for (name, value) in more.as_object().into_iter().flatten() {
            data[name] = value.clone();
        }
        self.ok(by, json!({"kind": "create", "type": "Page", "data": data}));
    }

    fn titles(&mut self, by: &Caller, deleted: bool) -> Vec<String> {
        let mut request = json!({"kind": "list", "type": "Page", "sort": [{"field": "title"}]});
        if deleted {
            request["deleted"] = json!(true);
        }
        self.ok(by, request)["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|row| row["title"].as_str().unwrap_or_default().to_owned())
            .collect()
    }

    /// The rows below a page, each with its depth, in the tree's order.
    fn below(&mut self, by: &Caller, n: u128) -> Vec<String> {
        self.ok(by, read("Page", n, "subtree", json!({})))["rows"]
            .as_array()
            .expect("rows")
            .iter()
            .map(|row| format!("{}@{}", row["label"].as_str().unwrap_or("?"), row["depth"]))
            .collect()
    }
}

fn published(open: Open<'_>, binaries: &Binaries, clock: &Clock) -> Runtime {
    let mut runtime = host(open, binaries, clock);
    runtime
        .publish(&Publish::of(vec![wiki()]))
        .expect("the wiki publishes");
    runtime
}

/// The trash of a published tree.
pub fn trash(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut wiki = Wiki {
        runtime: published(open, binaries, &clock),
    };
    let owner = person(1);
    wiki.plant(&owner);

    // 3 was in the trash before 1's delete took the rest along.
    wiki.ok(&owner, delete("Page", 3));
    clock.advance(1000);
    wiki.ok(&owner, delete("Page", 1));
    assert_eq!(wiki.titles(&owner, false), ["p9"]);
    assert_eq!(wiki.titles(&owner, true), ["p1", "p3"], "the roots alone");
    let back = wiki.ok(&owner, restore(1, json!({})));
    assert_eq!(back["title"], "p1");
    assert_eq!(wiki.titles(&owner, false), ["p1", "p2", "p4", "p9"]);
    assert_eq!(wiki.below(&owner, 1), ["p2@1", "p4@2"]);
    assert_eq!(wiki.titles(&owner, true), ["p3"]);

    // One taken along, its parent still deleted: at the top, with its own.
    wiki.ok(&owner, delete("Page", 1));
    assert_eq!(
        wiki.refused(&owner, restore(2, json!({"parentId": id(1)}))),
        "invalid_instance",
        "a write names no deleted row"
    );
    let back = wiki.ok(&owner, restore(2, json!({})));
    assert!(back.get("parentId").is_none_or(Value::is_null), "{back}");
    assert_eq!(wiki.below(&owner, 2), ["p4@1"]);

    // Under a parent the caller names.
    let back = wiki.ok(&owner, restore(3, json!({"parentId": id(9)})));
    assert_eq!(back["parentId"], id(9));
    assert_eq!(wiki.below(&owner, 9), ["p3@1"]);
    assert_eq!(wiki.refused(&owner, restore(3, json!({}))), "not_found");

    // The purge, at its time: 1 alone is left, and a message of a row that
    // was restored writes nothing.
    assert_eq!(wiki.titles(&owner, true), ["p1"]);
    clock.advance(29 * DAY);
    wiki.runtime.run_due().expect("nothing is due");
    assert_eq!(wiki.titles(&owner, true), ["p1"]);
    clock.advance(2 * DAY);
    wiki.runtime.run_due().expect("the purge runs");
    assert_eq!(wiki.titles(&owner, true), Vec::<String>::new());
    assert_eq!(wiki.titles(&owner, false), ["p2", "p3", "p4", "p9"]);
    wiki.page(&owner, 1, None, json!({}));

    // An id in its other form names the same row, whichever request has it.
    let two = "00000000-0000-4000-8000-000000000002";
    let written = |mut request: Value| {
        request["id"] = json!(two);
        request
    };
    wiki.ok(&owner, written(delete("Page", 2)));
    assert_eq!(wiki.titles(&owner, true), ["p2"]);
    wiki.ok(&owner, restore(2, json!({})));
    assert_eq!(wiki.below(&owner, 2), ["p4@1"]);
    wiki.ok(&owner, delete("Page", 2));
    wiki.ok(&owner, written(restore(2, json!({}))));
    assert_eq!(wiki.below(&owner, 2), ["p4@1"]);
    for request in [
        move_to("Page", 2, json!({"parent": two})),
        written(move_to("Page", 2, json!({"parent": id(2)}))),
        written(move_to("Page", 2, json!({"parent": id(4)}))),
    ] {
        assert_eq!(wiki.refused(&owner, request), "cycle");
    }

    // A whole tree goes with its root.
    wiki.ok(&owner, delete("Page", 2));
    clock.advance(31 * DAY);
    wiki.runtime.run_due().expect("the purge runs");
    assert_eq!(wiki.titles(&owner, false), ["p1", "p3", "p9"]);
    assert_eq!(wiki.refused(&owner, restore(4, json!({}))), "not_found");
}

/// What a caller may not edit is out of reach of its delete and its moves.
pub fn reach(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut wiki = Wiki {
        runtime: published(open, binaries, &clock),
    };
    let (owner, editor) = (person(1), person(2));
    wiki.page(
        &owner,
        1,
        None,
        json!({"audience": "named", "audienceNamed": [editor.subject], "audienceEdit": [editor.subject]}),
    );
    // 2 the editor edits as it does 1; 4 below it, it reads; 5 it does not.
    wiki.page(&owner, 2, Some(1), json!({}));
    wiki.page(
        &owner,
        4,
        Some(2),
        json!({"audience": "named", "audienceNamed": [editor.subject]}),
    );
    wiki.page(&owner, 5, None, json!({"audience": "private"}));
    wiki.page(&editor, 6, None, json!({}));

    for n in [1, 2] {
        assert_eq!(wiki.refused(&editor, delete("Page", n)), "out_of_reach");
    }
    assert_eq!(
        wiki.refused(&editor, move_to("Page", 6, json!({"parent": id(4)}))),
        "out_of_reach"
    );
    assert_eq!(
        wiki.refused(&editor, move_to("Page", 6, json!({"parent": id(5)}))),
        "not_found"
    );
    assert_eq!(wiki.titles(&editor, false), ["p1", "p2", "p4", "p6"]);
    // A private row below hides itself from the subtree, and still holds
    // the delete.
    wiki.page(&owner, 7, Some(1), json!({"audience": "private"}));
    assert_eq!(wiki.below(&editor, 1), ["p2@1", "p4@2"]);
    wiki.ok(&owner, delete("Page", 4));
    assert_eq!(wiki.refused(&editor, delete("Page", 1)), "out_of_reach");
    wiki.ok(&editor, delete("Page", 2));

    // Who may not edit the deleted row does not restore it, and who does not
    // read one does not see it in the trash.
    assert_eq!(wiki.titles(&editor, true), ["p2", "p4"]);
    assert_eq!(wiki.refused(&editor, restore(4, json!({}))), "forbidden");
    wiki.ok(&owner, delete("Page", 5));
    assert_eq!(wiki.refused(&editor, restore(5, json!({}))), "not_found");
    assert_eq!(wiki.titles(&editor, true), ["p2", "p4"]);
    wiki.ok(&editor, restore(2, json!({})));

    // One taken along comes back at the top, where its audience is its
    // owner's alone. The table resolves the pages below it again, which
    // moves their versions in the same command.
    let open = json!({"audience": "named", "audienceNamed": [editor.subject], "audienceEdit": [editor.subject]});
    wiki.page(&owner, 10, None, open);
    wiki.page(&owner, 11, Some(10), json!({}));
    wiki.page(&owner, 12, Some(11), json!({}));
    wiki.page(&owner, 13, Some(12), json!({}));
    assert_eq!(wiki.below(&editor, 10), ["p11@1", "p12@2", "p13@3"]);
    wiki.ok(&owner, delete("Page", 10));
    wiki.ok(&owner, restore(11, json!({})));
    assert_eq!(wiki.below(&owner, 11), ["p12@1", "p13@2"]);
    assert_eq!(
        wiki.refused(&editor, read("Page", 13, "subtree", json!({}))),
        "not_found"
    );
}

/// A table with no soft delete, asked of development and runtime mode.
pub fn answers_as_development_mode(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let documents = vec![wiki()];
    let mut runtime = published(open, binaries, &clock);
    let dev_clock = clock.clone();
    let mut dev = Dev::memory()
        .expect("development mode in memory")
        .with_clock(move || dev_clock.get());
    let caller = person(1);
    // Development mode takes no type with an audience.
    let document = type_document(&documents, "Folder").expect("a type document");
    dev.request(&caller, &Request::Define { document })
        .expect("defined");
    let publish = Request::Publish {
        type_name: "Folder".into(),
        discard: false,
        renames: Vec::new(),
    };
    dev.request(&caller, &publish).expect("published");
    let mut same = |request: Value| -> Result<Value, (Code, String)> {
        let typed: Request = serde_json::from_value(request.clone()).expect("a request");
        let told = |refusal: Refusal| (refusal.code, why(&refusal));
        let dev = dev.request(&caller, &typed).map_err(told);
        let runtime = runtime.answer(&caller, &request).map_err(told);
        assert_eq!(runtime, dev, "the modes differ on {request}");
        dev
    };
    for (n, parent) in [
        (1, None),
        (2, Some(1)),
        (3, Some(1)),
        (4, Some(2)),
        (5, Some(1)),
        (9, None),
    ] {
        same(json!({"kind": "create", "type": "Folder", "data": {"id": id(n), "title": format!("f{n}"), "parentId": parent.map(id)}}))
            .expect("a folder");
    }
    let folder = |n, params| move_to("Folder", n, params);
    // Beside a row of the parent, last, and where it is already.
    same(folder(5, json!({"parent": id(1), "before": id(2)}))).expect("first");
    same(folder(4, json!({"parent": id(1), "after": id(2)}))).expect("between");
    same(folder(4, json!({"parent": id(1)}))).expect("unchanged");
    let below = |n| read("Folder", n, "subtree", json!({"limit": 2}));
    let page = same(below(1)).expect("a page");
    let next = page["next"].clone();
    same(read(
        "Folder",
        1,
        "subtree",
        json!({"limit": 2, "after": next}),
    ))
    .expect("the rest");
    same(read("Folder", 4, "ancestors", json!({}))).expect("its path");
    let refusals = [
        (folder(1, json!({"parent": id(4)})), "cycle"),
        (folder(1, json!({"parent": id(1)})), "cycle"),
        (folder(1, json!({"parent": id(77)})), "not_found"),
    ];
    for (request, code) in refusals {
        assert_eq!(same(request).expect_err("refused").1, code);
    }
    same(folder(2, json!({"parent": id(4)}))).expect("moved");
    same(folder(9, json!({"parent": id(2)}))).expect("the fourth level");
    assert_eq!(
        same(folder(1, json!({"parent": null, "before": id(9)})))
            .expect_err("9 is not at the top")
            .0,
        Code::InvalidArgument
    );
    same(json!({"kind": "create", "type": "Folder", "data": {"id": id(10), "title": "f10"}}))
        .expect("a folder");
    assert_eq!(
        same(folder(10, json!({"parent": id(9)})))
            .expect_err("a fifth level")
            .1,
        "too_deep"
    );
    same(delete("Folder", 4)).expect("deleted with what is below it");
    let left = same(json!({"kind": "list", "type": "Folder"})).expect("the folders");
    assert_eq!(left["items"].as_array().map(Vec::len), Some(4), "{left}");
}

/// Two servers of one database, each moving a page under the other's: the
/// two together would close a cycle, so one is refused, whichever is first.
pub fn moves_at_once(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut wiki = Wiki {
        runtime: published(open, binaries, &clock),
    };
    let owner = person(1);
    for round in 0..6_u128 {
        let (one, other) = (100 + 2 * round, 101 + 2 * round);
        for n in [one, other] {
            wiki.page(&owner, n, None, json!({}));
        }
        let start = std::sync::Arc::new(std::sync::Barrier::new(2));
        let moves = [(one, other), (other, one)].map(|(n, under)| {
            let mut runtime = host(open, binaries, &clock);
            let (start, owner) = (start.clone(), owner.clone());
            std::thread::spawn(move || {
                start.wait();
                runtime
                    .answer(&owner, &move_to("Page", n, json!({"parent": id(under)})))
                    .map_err(|refusal| why(&refusal))
            })
        });
        let moved = moves.map(|moving| moving.join().expect("a server"));
        let refused: Vec<&String> = moved
            .iter()
            .filter_map(|moved| moved.as_ref().err())
            .collect();
        assert_eq!(refused, ["cycle"], "{moved:?}");
    }
}
