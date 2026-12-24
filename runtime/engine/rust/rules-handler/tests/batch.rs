//! Development-mode integration tests for a batch (#1317): types defined
//! as JSON documents, with no generated code, and several writes of their
//! rows as one request. Its items apply in order in one transaction, all of
//! them or none; each is checked as the request it would be alone; the
//! first one refused refuses the batch and names the item; and a store that
//! applies one unit a request runs a batch whole, where no item reads what
//! an item before it wrote.

mod common;

use common::{object, Host};
use serde_json::{json, Map, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::http::{route, HttpRequest, Routed};
use superschematic_rules_handler::{
    serve, tools, Context, Declarations, Handler, HandlerStep, MemoryStore, Policy, Request, Store,
    StoreAnswers, MAX_BATCH_ITEMS,
};

fn task_doc() -> Value {
    json!({
        "name": "Task",
        "fields": [
            {"name": "title", "typeRef": {"name": "string"}, "required": true},
            {"name": "reference", "typeRef": {"name": "string"}, "unique": true},
            {"name": "estimate", "typeRef": {"name": "number"}}
        ]
    })
}

fn review_doc() -> Value {
    json!({
        "name": "Review",
        "fields": [{"name": "title", "typeRef": {"name": "string"}}],
        "behaviors": [{"name": "Comments", "config": {"events": true}}]
    })
}

fn sheet_doc() -> Value {
    json!({
        "name": "Sheet",
        "fields": [{"name": "title", "typeRef": {"name": "string"}}]
    })
}

fn row_doc() -> Value {
    json!({
        "name": "Row",
        "fields": [
            {"name": "sheet", "typeRef": {"name": "Sheet"}, "relation": {"type": "Sheet"}},
            {"name": "title", "typeRef": {"name": "string"}, "required": true}
        ],
        "behaviors": [{"name": "Ordered", "field": "rank", "config": {}}]
    })
}

fn create(type_name: &str, data: Value) -> Request {
    Request::Create {
        type_name: type_name.into(),
        data: object(data),
        params: Map::new(),
    }
}

fn update(type_name: &str, id: &str, patch: Value, expected_version: Option<i64>) -> Request {
    Request::Update {
        type_name: type_name.into(),
        id: id.into(),
        patch: object(patch),
        preconditions: Map::new(),
        expected_version,
    }
}

fn upsert(type_name: &str, key: Value, data: Value) -> Request {
    Request::Upsert {
        type_name: type_name.into(),
        key: object(key),
        data: object(data),
        params: Map::new(),
    }
}

fn delete(type_name: &str, id: &str) -> Request {
    Request::Delete {
        type_name: type_name.into(),
        id: id.into(),
        preconditions: Map::new(),
        expected_version: None,
    }
}

fn post(id: &str, params: Value) -> Request {
    Request::Operation {
        type_name: "Review".into(),
        id: id.into(),
        use_id: String::new(),
        operation: "post".into(),
        params,
        preconditions: Map::new(),
        expected_version: None,
    }
}

fn batch(items: Vec<Request>) -> Request {
    Request::Batch {
        items,
        offset: 0,
        total: None,
    }
}

fn results(answer: &Value) -> &[Value] {
    answer["results"].as_array().expect("results")
}

fn item_of(refusal: &Refusal) -> Option<u64> {
    refusal
        .details
        .as_deref()
        .and_then(|details| details.get("item"))
        .and_then(Value::as_u64)
}

fn titles(host: &mut Host, type_name: &str) -> Vec<String> {
    let page = host.ok(&Request::List {
        type_name: type_name.into(),
        filter: json!({}),
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    });
    page["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| item["title"].as_str().unwrap_or_default().to_owned())
        .collect()
}

// whole runs a request as a store that applies one unit a request runs it:
// every read answered from the state before the request, and its unit
// applied once.
fn whole(host: &mut Host, request: &Request) -> Result<Value, Refusal> {
    let handler = Handler::new(&host.core, &host.declarations);
    let context = Context::new(
        common::admin(),
        host.now,
        "whole",
        0x77 << 64 | 0x4000 << 64,
    );
    let mut answers = StoreAnswers::new();
    host.store.begin().expect("begins");
    for _ in 0..64 {
        match handler.run(request, &context, &answers) {
            HandlerStep::Read(reads) => {
                for read in reads {
                    let answer = host.store.read(&read).expect("reads");
                    answers.answer(read, answer);
                }
            }
            HandlerStep::Done(done) => {
                if done.response.is_ok() {
                    assert!(host.store.apply(&done.unit).expect("applies"), "moved");
                    host.store.commit().expect("commits");
                } else {
                    assert!(done.unit.is_empty(), "a refused batch writes nothing");
                    host.store.rollback().expect("rolls back");
                }
                return done.response;
            }
        }
    }
    panic!("the request kept asking for reads");
}

#[test]
fn a_batch_applies_its_items_in_order_and_answers_each_ones_result() {
    let mut host = Host::new();
    host.publish(task_doc());
    host.publish(review_doc());
    host.create(
        "Task",
        json!({"id": "t0", "title": "Old", "reference": "R-0"}),
    )
    .expect("a task");
    host.create("Task", json!({"id": "gone", "title": "Gone"}))
        .expect("a task");
    host.create("Review", json!({"id": "r1", "title": "Plan"}))
        .expect("a review");

    let answer = host.ok(&batch(vec![
        create(
            "Task",
            json!({"id": "t1", "title": "One", "reference": "R-1"}),
        ),
        create("Task", json!({"title": "Two"})),
        create("Task", json!({"title": "Three"})),
        update("Task", "t0", json!({"estimate": 3}), Some(1)),
        // An item reads what the ones before it wrote: the row an earlier
        // item made, at the version that item left it.
        update("Task", "t1", json!({"estimate": 5}), Some(1)),
        delete("Task", "gone"),
        post("r1", json!({"body": "Look, bob.", "mentions": ["bob"]})),
    ]));
    let results = results(&answer);
    assert_eq!(results.len(), 7);
    assert_eq!(results[0]["id"], "t1");
    assert_eq!(results[0]["_version"], 1);
    assert_eq!(results[3]["estimate"], 3);
    assert_eq!(results[3]["_version"], 2);
    assert_eq!(results[4]["estimate"], 5);
    assert_eq!(results[4]["_version"], 2);
    assert_eq!(
        results[5],
        json!({"deleted": [{"type": "Task", "id": "gone"}]})
    );
    assert_eq!(results[6]["body"], "Look, bob.");
    // Each create that names no key draws one of its own.
    let (two, three) = (
        results[1]["id"].as_str().expect("an id"),
        results[2]["id"].as_str().expect("an id"),
    );
    assert_ne!(two, three);
    assert_eq!(host.get("Task", two).expect("two")["title"], "Two");
    assert_eq!(host.get("Task", three).expect("three")["title"], "Three");
    assert_eq!(host.get("Task", "t1").expect("t1")["_version"], 2);
    assert_eq!(host.get("Task", "gone").unwrap_err().code, Code::NotFound);
    // The event the last item emitted committed with the batch.
    let events = host.store.events();
    assert_eq!(events.len(), 1);
    assert_eq!(
        (events[0].kind.as_str(), events[0].id.as_str()),
        ("mentioned", "r1")
    );
}

#[test]
fn a_batch_whose_fifth_item_is_refused_writes_nothing_and_names_the_item() {
    let mut host = Host::new();
    host.publish(task_doc());
    host.publish(review_doc());
    host.create("Task", json!({"id": "t0", "title": "Old"}))
        .expect("a task");
    host.create("Review", json!({"id": "r1", "title": "Plan"}))
        .expect("a review");

    let refused = host.refused(&batch(vec![
        create("Task", json!({"id": "t1", "title": "One"})),
        update("Task", "t0", json!({"title": "New"}), None),
        post("r1", json!({"body": "Look, bob.", "mentions": ["bob"]})),
        delete("Task", "t0"),
        // No title, which the type requires.
        create("Task", json!({"id": "t5", "estimate": 2})),
        create("Task", json!({"id": "t6", "title": "Six"})),
    ]));
    assert_eq!(refused.code, Code::InvalidInstance);
    assert_eq!(item_of(&refused), Some(4));
    assert!(
        refused.message.starts_with("batch item 4 (create Task): "),
        "{}",
        refused.message
    );
    assert!(
        refused
            .details
            .as_deref()
            .is_some_and(|d| d.contains_key("issues")),
        "the item's own details stay beside its index: {:?}",
        refused.details
    );
    // Nothing of the items before it stands.
    assert_eq!(host.get("Task", "t1").unwrap_err().code, Code::NotFound);
    let kept = host.get("Task", "t0").expect("t0 stands");
    assert_eq!(
        (&kept["title"], &kept["_version"]),
        (&json!("Old"), &json!(1))
    );
    assert!(host.store.events().is_empty());
    assert!(host
        .store
        .sub_rows("Review", "r1", "Comments", "messages")
        .is_empty());
}

#[test]
fn each_item_is_held_to_what_it_would_be_alone() {
    let mut host = Host::new();
    host.publish(task_doc());
    host.create(
        "Task",
        json!({"id": "t0", "title": "Old", "reference": "R-0"}),
    )
    .expect("a task");

    // A version an item expects, against the one the item before it left.
    let moved = host.refused(&batch(vec![
        update("Task", "t0", json!({"estimate": 1}), Some(1)),
        update("Task", "t0", json!({"estimate": 2}), Some(1)),
    ]));
    assert_eq!((moved.status, item_of(&moved)), (412, Some(1)));
    assert_eq!(host.get("Task", "t0").expect("t0")["_version"], 1);

    // A unique field two items of the batch would hold.
    let held = host.refused(&batch(vec![
        create("Task", json!({"id": "a", "title": "A", "reference": "R-9"})),
        create("Task", json!({"id": "b", "title": "B", "reference": "R-9"})),
    ]));
    assert_eq!((held.code, item_of(&held)), (Code::Conflict, Some(1)));
    assert_eq!(host.get("Task", "a").unwrap_err().code, Code::NotFound);

    // A key an item before it made.
    let exists = host.refused(&batch(vec![
        create("Task", json!({"id": "a", "title": "A"})),
        create("Task", json!({"id": "a", "title": "Again"})),
    ]));
    assert_eq!((exists.code, item_of(&exists)), (Code::Conflict, Some(1)));

    // A row that is not there.
    let missing = host.refused(&batch(vec![
        create("Task", json!({"id": "a", "title": "A"})),
        delete("Task", "nobody"),
    ]));
    assert_eq!((missing.code, item_of(&missing)), (Code::NotFound, Some(1)));
    assert_eq!(
        missing.message,
        "batch item 1 (delete Task nobody): Task nobody does not exist"
    );
    assert_eq!(host.get("Task", "a").unwrap_err().code, Code::NotFound);
}

#[test]
fn each_item_asks_the_policy_its_own_question() {
    let core = superschematic_rules_behaviors::core();
    let declarations = Declarations::ported();
    let mut store = MemoryStore::new();
    let policy = Policy::from_json(&json!({"rules": [
        {"action": ["define", "publish"], "require": "schemas"},
        {"action": "read", "allow": true},
        {"action": "write", "require": "{schema}.write"}
    ]}))
    .expect("the policy reads");
    let handler = Handler::new(&core, &declarations).with_policy(&policy);
    let mut n = 0u128;
    let mut as_ = |store: &mut MemoryStore, caller: &Caller, request: &Request| {
        n += 1;
        let context = Context::new(
            caller.clone(),
            1_000_000,
            format!("r{n}"),
            n << 64 | 0x4000 << 64,
        );
        serve(&handler, store, request, &context)
    };
    let owner = Caller::new("owner", ["schemas", "Task.write", "Sheet.write"]);
    let tasks = Caller::new("tasks", ["Task.write"]);
    for document in [task_doc(), sheet_doc()] {
        let type_name = document["name"].as_str().expect("a name").to_owned();
        as_(&mut store, &owner, &Request::Define { document }).expect("defined");
        let publish = Request::Publish {
            type_name,
            discard: false,
            renames: Vec::new(),
        };
        as_(&mut store, &owner, &publish).expect("published");
    }
    let both = batch(vec![
        create("Task", json!({"id": "t1", "title": "One"})),
        create("Sheet", json!({"id": "s1", "title": "Sheet"})),
    ]);
    let refused = as_(&mut store, &tasks, &both).unwrap_err();
    assert_eq!(
        (refused.code, item_of(&refused)),
        (Code::Forbidden, Some(1))
    );
    assert!(store.row("Task", "t1").is_none(), "the batch wrote nothing");
    as_(&mut store, &owner, &both).expect("the owner may write both");
    assert!(store.row("Task", "t1").is_some() && store.row("Sheet", "s1").is_some());

    // The tool is offered to a caller who may write a row of some type.
    let offered = |store: &mut MemoryStore, caller: &Caller| {
        let context = Context::new(caller.clone(), 1_000_000, "tools", 9 << 64 | 0x4000 << 64);
        let listed = serve(&handler, store, &Request::Tools, &context).expect("tools");
        listed
            .as_array()
            .expect("a list")
            .iter()
            .find(|entry| entry["tool"]["name"] == "batch")
            .cloned()
    };
    let tool = offered(&mut store, &tasks).expect("a writer is offered the batch");
    assert_eq!(tool["call"], json!({"kind": "batch"}));
    assert!(offered(&mut store, &Caller::new("reader", Vec::<String>::new())).is_none());
    // A call of it makes the batch.
    let arguments = object(json!({"items": [
        {"kind": "update", "type": "Task", "id": "t1", "patch": {"estimate": 2}, "expectedVersion": 1}
    ]}));
    let made = tools::request_of(&tool["call"], &arguments).expect("a request");
    assert_eq!(
        made,
        batch(vec![update("Task", "t1", json!({"estimate": 2}), Some(1))])
    );
}

#[test]
fn rows_a_batch_adds_to_an_ordered_table_stand_in_the_order_of_its_items() {
    let mut host = Host::new();
    host.publish(sheet_doc());
    host.publish(row_doc());
    // A row may point at a row an item before it made.
    let answer = host.ok(&batch(vec![
        create("Sheet", json!({"id": "s1", "title": "Budget"})),
        create("Row", json!({"sheetId": "s1", "title": "a"})),
        create("Row", json!({"sheetId": "s1", "title": "b"})),
        create("Row", json!({"sheetId": "s1", "title": "c"})),
    ]));
    assert_eq!(results(&answer).len(), 4);
    assert_eq!(titles(&mut host, "Row"), ["a", "b", "c"]);
}

#[test]
fn a_batch_is_bounded_and_holds_writes_of_rows_alone() {
    let mut host = Host::new();
    host.publish(task_doc());
    let many = (0..=MAX_BATCH_ITEMS)
        .map(|n| create("Task", json!({"title": format!("t{n}")})))
        .collect();
    let refused = host.refused(&batch(many));
    assert_eq!(refused.code, Code::InvalidArgument);
    assert_eq!(
        refused.message,
        "batch: 1001 items, and a batch holds at most 1000"
    );
    assert!(titles(&mut host, "Task").is_empty());

    for (item, kind) in [
        (
            Request::List {
                type_name: "Task".into(),
                filter: Value::Null,
                sort: Vec::new(),
                limit: None,
                cursor: None,
                deleted: false,
            },
            "list",
        ),
        (batch(Vec::new()), "batch"),
    ] {
        let refused = host.refused(&batch(vec![
            create("Task", json!({"id": "t1", "title": "One"})),
            item,
        ]));
        assert_eq!(
            (refused.code, item_of(&refused)),
            (Code::InvalidArgument, Some(1))
        );
        assert_eq!(
            refused.message,
            format!("batch item 1 ({kind}): a batch's item is a create, an update, an upsert, a delete, a restore or an operation of a row")
        );
    }
    assert!(titles(&mut host, "Task").is_empty());
    // A batch of nothing writes nothing.
    assert_eq!(host.ok(&batch(Vec::new())), json!({"results": []}));
    // A full one applies.
    let full = (0..MAX_BATCH_ITEMS)
        .map(|n| create("Task", json!({"title": format!("t{n}")})))
        .collect();
    assert_eq!(results(&host.ok(&batch(full))).len(), MAX_BATCH_ITEMS);
}

#[test]
fn a_store_of_one_unit_a_request_runs_a_batch_whole() {
    let mut host = Host::new();
    host.publish(sheet_doc());
    host.publish(row_doc());
    host.publish(review_doc());
    host.create("Sheet", json!({"id": "s0", "title": "Old"}))
        .expect("a sheet");
    host.create("Review", json!({"id": "r1", "title": "Plan"}))
        .expect("a review");

    // Items that read nothing an item before them wrote are one unit.
    let answer = whole(
        &mut host,
        &batch(vec![
            create("Sheet", json!({"id": "s1", "title": "One"})),
            create("Sheet", json!({"id": "s2", "title": "Two"})),
            update("Sheet", "s0", json!({"title": "New"}), Some(1)),
            post("r1", json!({"body": "Look, bob.", "mentions": ["bob"]})),
        ]),
    )
    .expect("the batch applies");
    assert_eq!(results(&answer).len(), 4);
    assert_eq!(titles(&mut host, "Sheet"), ["New", "One", "Two"]);
    assert_eq!(host.store.events().len(), 1);

    // One that reads a row an item before it wrote is refused, and the
    // batch with it: it would read the row as it was before the batch.
    let refused = whole(
        &mut host,
        &batch(vec![
            create("Sheet", json!({"id": "s3", "title": "Three"})),
            update("Sheet", "s3", json!({"title": "3"}), None),
        ]),
    )
    .unwrap_err();
    assert_eq!(
        (refused.code, item_of(&refused)),
        (Code::InvalidArgument, Some(1))
    );
    assert!(
        refused.message.starts_with(
            "batch item 1 (update Sheet s3): it reads what an item before it writes (Sheet s3), and this store applies a batch as one unit"
        ),
        "{}",
        refused.message
    );
    assert_eq!(host.get("Sheet", "s3").unwrap_err().code, Code::NotFound);

    // So is a second row of an ordered table, whose place reads the rows
    // before it; and a refusal of an item's own still names the item.
    let ordered = whole(
        &mut host,
        &batch(vec![
            create("Row", json!({"sheetId": "s1", "title": "a"})),
            create("Row", json!({"sheetId": "s1", "title": "b"})),
        ]),
    )
    .unwrap_err();
    assert_eq!(
        (ordered.code, item_of(&ordered)),
        (Code::InvalidArgument, Some(1))
    );
    let invalid = whole(
        &mut host,
        &batch(vec![
            create("Sheet", json!({"id": "s4", "title": "Four"})),
            create("Row", json!({"sheetId": "s1"})),
        ]),
    )
    .unwrap_err();
    assert_eq!(
        (invalid.code, item_of(&invalid)),
        (Code::InvalidInstance, Some(1))
    );
    assert_eq!(host.get("Sheet", "s4").unwrap_err().code, Code::NotFound);
}

#[test]
fn the_route_reads_a_batchs_items_as_the_requests_they_are() {
    let post_batch = |body: Value| {
        route(
            &HttpRequest {
                method: "POST".into(),
                path: "/namespaces/east/batch".into(),
                query: String::new(),
                headers: vec![("content-type".into(), "application/json".into())],
                body: Some(serde_json::to_vec(&body).expect("a body")),
            },
            "q1",
        )
    };
    let Routed::Handle {
        namespace, request, ..
    } = post_batch(json!({"items": [
        {"kind": "create", "type": "Task", "id": "t1", "data": {"title": "One"}, "behaviors": {"Workflow": {"state": "todo"}}},
        {"kind": "update", "type": "Task", "id": "t0", "patch": {"title": null}, "expectedVersion": 3},
        {"kind": "delete", "type": "Task", "id": "t2"},
        {"kind": "operation", "type": "Task", "id": "t3", "operation": "status.transition", "params": {"to": "done"}}
    ]}))
    else {
        panic!("a batch routes to the handler");
    };
    assert_eq!(namespace, "east");
    assert_eq!(
        *request,
        batch(vec![
            Request::Create {
                type_name: "Task".into(),
                data: object(json!({"title": "One", "id": "t1"})),
                params: object(json!({"Workflow": {"state": "todo"}})),
            },
            update("Task", "t0", json!({"title": null}), Some(3)),
            delete("Task", "t2"),
            Request::Operation {
                type_name: "Task".into(),
                id: "t3".into(),
                use_id: "status".into(),
                operation: "transition".into(),
                params: json!({"to": "done"}),
                preconditions: Map::new(),
                expected_version: None,
            },
        ])
    );
    for (body, detail) in [
        (
            json!([]),
            "A batch body is a JSON object with the writes as \"items\", a list",
        ),
        (
            json!({"items": [], "also": 1}),
            "A batch body is a JSON object with the writes as \"items\", a list",
        ),
        (
            json!({"items": {}}),
            "batch: items is a list of creates, updates, upserts, deletes, restores and operations",
        ),
        (
            json!({"items": [{"kind": "list", "type": "Task"}]}),
            "batch item 0: kind is create, update, upsert, delete, restore or operation, not list",
        ),
        (
            json!({"items": [{"kind": "delete", "type": "Task", "id": "t1"}, {"kind": "update", "type": "Task", "id": "t1"}]}),
            "batch item 1: patch is required",
        ),
        (
            json!({"items": [{"kind": "delete", "type": "Task", "id": "t1", "patch": {}}]}),
            "batch item 0: a delete has no \"patch\"",
        ),
        (
            json!({"items": [{"kind": "create", "data": {}}]}),
            "batch item 0: type is required",
        ),
    ] {
        let Routed::Answer(answer) = post_batch(body.clone()) else {
            panic!("{body} routes to a problem");
        };
        assert_eq!(answer.status, 400, "{body}");
        assert_eq!(answer.json()["detail"], detail, "{body}");
    }
}

/// An upsert (#1315) updates the row that holds a unique key's values and
/// creates one that does when there is none, in a batch or alone.
#[test]
fn an_upsert_updates_the_row_that_holds_its_key_or_creates_it() {
    let mut host = Host::new();
    host.publish(task_doc());
    host.create(
        "Task",
        json!({"id": "t0", "title": "Old", "reference": "R-0", "estimate": 3}),
    )
    .expect("a task");

    let answer = host.ok(&batch(vec![
        // Held: a merge patch of the row's other fields.
        upsert("Task", json!({"reference": "R-0"}), json!({"title": "New"})),
        // Held by none: a row with the key's values and the data.
        upsert("Task", json!({"reference": "R-1"}), json!({"title": "One"})),
        // Held by the row the item before it made.
        upsert("Task", json!({"reference": "R-1"}), json!({"estimate": 5})),
        // By the type's own key.
        upsert("Task", json!({"id": "t9"}), json!({"title": "Nine"})),
    ]));
    let rows = results(&answer);
    assert_eq!(
        (
            &rows[0]["id"],
            &rows[0]["title"],
            &rows[0]["estimate"],
            &rows[0]["_version"]
        ),
        (&json!("t0"), &json!("New"), &json!(3), &json!(2))
    );
    assert_eq!(
        (&rows[1]["reference"], &rows[1]["title"]),
        (&json!("R-1"), &json!("One"))
    );
    assert_eq!(rows[2]["id"], rows[1]["id"]);
    assert_eq!(
        (&rows[2]["title"], &rows[2]["estimate"]),
        (&json!("One"), &json!(5))
    );
    assert_eq!(rows[3]["id"], "t9");
    assert_eq!(titles(&mut host, "Task").len(), 3);

    // Alone, and as a body's item is read.
    let alone = upsert("Task", json!({"id": "t9"}), json!({"estimate": 1}));
    assert_eq!(host.ok(&alone)["title"], "Nine");
    let read = |item: Value| {
        tools::request_of(&json!({"kind": "batch"}), &object(json!({"items": [item]})))
    };
    assert_eq!(
        read(
            json!({"kind": "upsert", "type": "Task", "key": {"id": "t9"}, "data": {"estimate": 1}})
        )
        .expect("an upsert"),
        batch(vec![alone])
    );
    for (item, says) in [
        (
            json!({"kind": "upsert", "type": "Task", "data": {}}),
            "key is required",
        ),
        (
            json!({"kind": "upsert", "type": "Task", "key": {"id": "t9"}, "expectedVersion": 1}),
            "an upsert has no \"expectedVersion\"",
        ),
    ] {
        let refused = read(item).expect_err("it is no upsert");
        assert_eq!(refused.message, format!("batch item 0: {says}"));
    }

    // Each is held to what its create and its update are held to, and
    // names the fields of one unique key, which its data leaves alone.
    for (item, code, says) in [
        (
            upsert("Task", json!({"reference": "R-7"}), json!({})),
            Code::InvalidInstance,
            "title is required",
        ),
        (
            upsert("Task", json!({"title": "New"}), json!({})),
            Code::InvalidArgument,
            "a key names the fields of one unique key",
        ),
        (
            upsert(
                "Task",
                json!({"reference": "R-0"}),
                json!({"reference": "R-2"}),
            ),
            Code::InvalidArgument,
            "reference is given by the key",
        ),
    ] {
        let refused = host.refused(&batch(vec![
            upsert("Task", json!({"reference": "R-0"}), json!({"title": "No"})),
            item,
        ]));
        assert_eq!((refused.code, item_of(&refused)), (code, Some(1)));
        assert!(refused.message.contains(says), "{}", refused.message);
        assert!(refused.message.starts_with("batch item 1 (upsert Task)"));
    }
    assert_eq!(host.get("Task", "t0").expect("t0")["title"], "New");

    // As a store that applies one unit a request runs it, one that reads
    // what an item before it writes is refused.
    let moved = whole(
        &mut host,
        &batch(vec![
            upsert("Task", json!({"reference": "R-5"}), json!({"title": "a"})),
            upsert("Task", json!({"reference": "R-5"}), json!({"title": "b"})),
        ]),
    )
    .expect_err("it reads what the first wrote");
    assert_eq!(
        (moved.code, item_of(&moved)),
        (Code::InvalidArgument, Some(1))
    );
}

/// An upsert asks the policy both to read the type, since it finds its row
/// as a lookup does, and to write it.
#[test]
fn an_upsert_asks_to_read_and_to_write() {
    let core = superschematic_rules_behaviors::core();
    let declarations = Declarations::ported();
    let mut store = MemoryStore::new();
    let policy = Policy::from_json(&json!({"rules": [
        {"action": ["define", "publish"], "require": "schemas"},
        {"action": "read", "require": "{schema}.read"},
        {"action": "write", "require": "{schema}.write"}
    ]}))
    .expect("the policy reads");
    let handler = Handler::new(&core, &declarations).with_policy(&policy);
    let mut n = 0u128;
    let mut ask = |permissions: &[&str], request: &Request| {
        n += 1;
        let caller = Caller::new("someone", permissions.iter().copied());
        let id = n << 64 | 0x4000 << 64;
        let context = Context::new(caller, 1_000_000, format!("r{n}"), id);
        serve(&handler, &mut store, request, &context)
    };
    let document = task_doc();
    ask(&["schemas"], &Request::Define { document }).expect("defined");
    let publish = Request::Publish {
        type_name: "Task".into(),
        discard: false,
        renames: Vec::new(),
    };
    ask(&["schemas"], &publish).expect("published");
    let one = batch(vec![upsert(
        "Task",
        json!({"reference": "R-0"}),
        json!({"title": "One"}),
    )]);
    for held in [&["Task.write"][..], &["Task.read"][..]] {
        let refused = ask(held, &one).expect_err("it holds one of the two");
        assert_eq!(refused.code, Code::Forbidden, "{held:?}");
    }
    ask(&["Task.read", "Task.write"], &one).expect("it holds both");
}
