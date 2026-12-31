//! The handler over the in-memory store (D117's development mode): define
//! and publish, the instance requests, a behavior's operations, a list's
//! filters, sorts and pages, unique fields and relations as a table answers
//! them, and a publish with no compatibility rule that refuses the rows it
//! no longer describes unless it discards them.

mod common;

use common::{admin, object, Host};
use serde_json::{json, Map, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::filter::Sort;
use superschematic_rules_handler::values::uuid_of;
use superschematic_rules_handler::{
    serve, Context, DueDeadline, Handler, MemoryStore, QueuedChange, QueuedEvent, Request, Store,
    StoreAnswer, StoreRead, StoreWrite, Unit, MAX_ATTEMPTS,
};

const HOUR: i64 = 3_600_000;

fn order() -> Value {
    json!({
        "kind": "General",
        "name": "Order",
        "types": {"Order": {
            "name": "Order",
            "behaviors": [{"name": "Workflow", "field": "status", "config": {
                "states": ["draft", "paid", "shipped"],
                "transitions": [{"from": "draft", "to": "paid"}, {"from": "paid", "to": "shipped", "permission": "orders.ship"}]
            }}],
            "fields": [
                {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 40},
                {"name": "quantity", "typeRef": {"name": "Generic.Int64"}, "validateMin": 1},
                {"name": "placedAt", "typeRef": {"name": "Temporal.DateTime"}},
                {"name": "reference", "typeRef": {"name": "string"}, "unique": true}
            ]
        }}
    })
}

fn transition(id: &str, to: &str) -> Request {
    Request::Operation {
        type_name: "Order".into(),
        id: id.into(),
        use_id: "status".into(),
        operation: "transition".into(),
        params: json!({"to": to}),
        preconditions: Map::new(),
        expected_version: None,
    }
}

#[test]
fn a_type_is_defined_published_and_its_rows_written_read_listed_and_deleted() {
    let mut host = Host::new();
    let defined = host.ok(&Request::Define { document: order() });
    assert_eq!(defined, json!({"type": "Order", "defined": true}));
    // A draft serves nothing until it is published.
    assert_eq!(
        host.create("Order", json!({"title": "Desk"}))
            .unwrap_err()
            .code,
        Code::NotFound
    );
    let published = host.ok(&Request::Publish {
        type_name: "Order".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert_eq!(
        published,
        json!({"type": "Order", "version": 1, "rewritten": 0, "discarded": []})
    );

    let created = host
        .create(
            "Order",
            json!({"title": "Desk", "quantity": 2, "placedAt": "2026-02-01T01:00:00+01:00"}),
        )
        .expect("created");
    let id = created["id"].as_str().expect("an id").to_owned();
    assert!(id.len() <= 22, "the key is a UUID's base62 form: {id}");
    assert_eq!(created["status"], "draft");
    assert_eq!(created["statusEnteredAt"], "1970-01-01T00:16:40.000Z");
    assert_eq!(created["placedAt"], "2026-02-01T00:00:00.000Z");
    assert_eq!(created["_version"], 1);

    let updated = host
        .update("Order", &id, json!({"quantity": 3, "placedAt": null}))
        .expect("updated");
    assert_eq!(updated["quantity"], 3);
    assert!(updated.get("placedAt").is_none(), "a null clears a field");
    assert_eq!(updated["_version"], 2);
    assert_eq!(host.get("Order", &id).expect("read"), updated);

    let moved = host.ok(&transition(&id, "paid"));
    assert_eq!(moved["from"], "draft");
    assert_eq!(moved["to"], "paid");
    assert_eq!(host.get("Order", &id).expect("read")["status"], "paid");

    host.create("Order", json!({"title": "Chair"}))
        .expect("created");
    assert_eq!(
        host.list("Order", json!({"status": {"eq": "paid"}})),
        ["Desk"]
    );

    let deleted = host.ok(&Request::Delete {
        type_name: "Order".into(),
        id: id.clone(),
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(deleted, json!({"deleted": [{"type": "Order", "id": id}]}));
    assert_eq!(host.get("Order", &id).unwrap_err().code, Code::NotFound);
    assert_eq!(host.list("Order", Value::Null), ["Chair"]);
}

#[test]
fn describe_gives_the_type_as_development_mode_runs_it() {
    let mut host = Host::new();
    host.publish(order());
    let described = host.ok(&Request::Describe {
        type_name: "Order".into(),
    });
    assert_eq!(described["mode"], "development");
    assert_eq!(described["version"], 1);
    assert_eq!(
        described["key"],
        json!({"name": "id", "type": "Identity.UUID", "auto": true})
    );
    let owned: Vec<&str> = described["owned"]
        .as_array()
        .expect("owned")
        .iter()
        .map(|owned| owned["name"].as_str().unwrap_or_default())
        .collect();
    assert_eq!(owned, ["status", "statusEnteredAt"]);
    assert_eq!(described["uses"][0]["operations"][0]["name"], "transition");
    assert_eq!(
        described["fields"][0]["filter"],
        json!(["eq", "ne", "in", "notIn", "ilike", "isNull"])
    );
    assert_eq!(described["uniques"], json!([["reference"]]));
}

#[test]
fn a_behavior_operation_runs_through_the_core_with_its_permissions() {
    let mut host = Host::new();
    host.publish(order());
    let id = host
        .create("Order", json!({"title": "Desk"}))
        .expect("created")["id"]
        .as_str()
        .expect("an id")
        .to_owned();
    let vetoed = host.refused(&transition(&id, "shipped"));
    assert_eq!(vetoed.code, Code::Vetoed);
    host.ok(&transition(&id, "paid"));
    let clerk = Caller::new("clerk", ["orders.read"]);
    let forbidden = host.as_(&clerk, &transition(&id, "shipped")).unwrap_err();
    assert_eq!(forbidden.code, Code::Forbidden);
    let shipper = Caller::new("sam", ["orders.ship"]);
    host.as_(&shipper, &transition(&id, "shipped"))
        .expect("shipped");
    assert_eq!(host.get("Order", &id).expect("read")["status"], "shipped");
    let unknown = host.refused(&Request::Operation {
        type_name: "Order".into(),
        id: id.clone(),
        use_id: "status".into(),
        operation: "teleport".into(),
        params: Value::Null,
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(unknown.code, Code::NotFound);
}

#[test]
fn a_write_is_held_to_its_fields_and_refuses_an_owned_one() {
    let mut host = Host::new();
    host.publish(order());
    let refused = host
        .create(
            "Order",
            json!({"quantity": 0, "status": "paid", "colour": "red", "placedAt": "soon"}),
        )
        .unwrap_err();
    assert_eq!(refused.code, Code::InvalidInstance);
    let rules: Vec<(String, String)> = refused.details.as_ref().expect("details")["issues"]
        .as_array()
        .expect("issues")
        .iter()
        .map(|issue| {
            (
                issue["path"].as_str().unwrap_or_default().to_owned(),
                issue["rule"].as_str().unwrap_or_default().to_owned(),
            )
        })
        .collect();
    assert_eq!(
        rules,
        [
            ("/status".to_owned(), "owned".to_owned()),
            ("/colour".to_owned(), "unknown_field".to_owned()),
            ("/title".to_owned(), "required".to_owned()),
            ("/quantity".to_owned(), "minimum".to_owned()),
            ("/placedAt".to_owned(), "format".to_owned()),
        ]
    );
    let id = host
        .create("Order", json!({"title": "Desk"}))
        .expect("created")["id"]
        .as_str()
        .expect("an id")
        .to_owned();
    let cleared = host
        .update("Order", &id, json!({"title": null}))
        .unwrap_err();
    assert_eq!(cleared.code, Code::InvalidInstance);
    let owned = host
        .update("Order", &id, json!({"statusEnteredAt": 5}))
        .unwrap_err();
    assert_eq!(owned.code, Code::InvalidInstance);
    assert_eq!(
        host.get("Order", &id).expect("read")["_version"],
        1,
        "nothing written"
    );
}

/// A key of version 7 begins with the time of the create that leaves it to the
/// host, in milliseconds, and the ids of one time differ.
#[test]
fn a_key_of_version_seven_begins_with_the_time() {
    let mut host = Host::new();
    host.now = 1_767_225_600_123;
    host.publish(json!({"kind": "General", "name": "Entry", "types": {"Entry": {"name": "Entry", "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true, "uuidVersion": 7},
        {"name": "text", "typeRef": {"name": "string"}}]}}}));
    let mut id = || {
        let made = host
            .create("Entry", json!({"text": "first"}))
            .expect("created");
        uuid_of(made["id"].as_str().expect("an id")).expect("a UUID")
    };
    let (first, second) = (id(), id());
    for id in [first, second] {
        assert_eq!(id >> 80, 1_767_225_600_123, "the time");
        assert_eq!((id >> 76) & 0xf, 7, "the version");
        assert_eq!((id >> 62) & 0x3, 2, "the variant");
    }
    assert_ne!(first, second);
}

/// An enum's value is held to its members by their wire values, and to the
/// ones a field's `validateIn` names, at a create, an update and a publish.
#[test]
fn a_field_that_holds_a_part_of_its_enum_refuses_the_other_members() {
    let notice = |part: Value| {
        json!({
            "kind": "General",
            "name": "Notice",
            "enums": {"Channel": {"name": "Channel", "values": [
                {"name": "Email", "serializedAs": "email"}, {"name": "Push", "serializedAs": "push"}, {"name": "Sms", "serializedAs": "sms"}]}},
            "types": {"Notice": {"name": "Notice", "fields": [
                {"name": "channel", "typeRef": {"name": "Channel"}, "required": true, "validateIn": part}]}}
        })
    };
    let mut host = Host::new();
    host.publish(notice(json!(["email", "push"])));
    let rule = |answer: Result<Value, Refusal>| {
        let refusal = answer.expect_err("refused");
        let issue = refusal.details.as_ref().expect("details")["issues"][0].clone();
        (issue["rule"].clone(), issue["message"].clone())
    };
    assert_eq!(
        rule(host.create("Notice", json!({"channel": "sms"}))),
        (json!("in"), json!("channel must be one of email, push"))
    );
    assert_eq!(
        rule(host.create("Notice", json!({"channel": "Email"}))).0,
        "enum"
    );
    let made = host
        .create("Notice", json!({"channel": "push"}))
        .expect("created");
    let id = made["id"].as_str().expect("an id").to_owned();
    assert_eq!(
        rule(host.update("Notice", &id, json!({"channel": "sms"}))).0,
        "in"
    );
    host.ok(&Request::Define {
        document: notice(json!(["email"])),
    });
    let kept = host
        .run(&Request::Publish {
            type_name: "Notice".into(),
            discard: false,
            renames: Vec::new(),
        })
        .expect_err("a row holds a member that the new part leaves out");
    assert!(kept.message.contains("Notice"), "{}", kept.message);
}

#[test]
fn a_unique_field_refuses_a_second_holder_as_a_unique_index_does() {
    let mut host = Host::new();
    let mut document = order();
    document["types"]["Order"]["indexes"] =
        json!([{"keys": ["title", "quantity"], "unique": true}]);
    host.publish(document);
    let first = host
        .create("Order", json!({"title": "Desk", "reference": "r1"}))
        .expect("created");
    let taken = host
        .create("Order", json!({"title": "Lamp", "reference": "r1"}))
        .unwrap_err();
    assert_eq!(taken.code, Code::Conflict);
    assert_eq!(
        taken.details.as_ref().expect("details")["holder"],
        first["id"]
    );
    // A field with no value holds no unique key, as NULLs are distinct.
    host.create("Order", json!({"title": "Lamp"}))
        .expect("created");
    host.create("Order", json!({"title": "Lamp"}))
        .expect("a second with no quantity");
    host.create("Order", json!({"title": "Lamp", "quantity": 2}))
        .expect("created");
    let pair = host
        .create("Order", json!({"title": "Lamp", "quantity": 2}))
        .unwrap_err();
    assert_eq!(pair.code, Code::Conflict);
    let id = first["id"].as_str().expect("an id");
    host.update("Order", id, json!({"reference": "r1"}))
        .expect("its own value is no conflict");
    let lamp = host
        .create("Order", json!({"title": "Shade", "reference": "r2"}))
        .expect("created");
    let moved = host
        .update(
            "Order",
            lamp["id"].as_str().expect("an id"),
            json!({"reference": "r1"}),
        )
        .unwrap_err();
    assert_eq!(moved.code, Code::Conflict);
}

fn project() -> Value {
    json!({"name": "Project", "fields": [
        {"name": "id", "typeRef": {"name": "string"}, "key": true},
        {"name": "name", "typeRef": {"name": "string"}, "required": true}
    ]})
}

fn task(on_delete: &str) -> Value {
    json!({"name": "Task", "fields": [
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "points", "typeRef": {"name": "Generic.Int64"}},
        {"name": "project", "typeRef": {"name": "Project"}, "relation": {"type": "Project", "onDelete": on_delete}}
    ]})
}

#[test]
fn a_relation_refuses_an_id_no_row_has_and_its_targets_delete_cascades() {
    let mut host = Host::new();
    // A relation to a type with no published version is refused at publish.
    host.ok(&Request::Define { document: task("") });
    let unpublished = host.refused(&Request::Publish {
        type_name: "Task".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert_eq!(unpublished.code, Code::InvalidSchema);
    host.publish(project());
    host.publish(task(""));
    host.create("Project", json!({"id": "p1", "name": "Launch"}))
        .expect("created");
    let dangling = host
        .create("Task", json!({"title": "Write", "projectId": "p9"}))
        .unwrap_err();
    assert_eq!(dangling.code, Code::InvalidInstance);
    assert!(
        dangling
            .message
            .contains("Project p9, which does not exist"),
        "{}",
        dangling.message
    );
    let write = host
        .create("Task", json!({"title": "Write", "projectId": "p1"}))
        .expect("created");
    host.create("Task", json!({"title": "Loose"}))
        .expect("a relation may hold none");
    let deleted = host.ok(&Request::Delete {
        type_name: "Project".into(),
        id: "p1".into(),
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(
        deleted,
        json!({"deleted": [{"type": "Project", "id": "p1"}, {"type": "Task", "id": write["id"]}]})
    );
    assert_eq!(host.list("Task", Value::Null), ["Loose"]);
}

#[test]
fn a_relation_that_sets_null_or_restricts_answers_its_targets_delete_so() {
    let mut host = Host::new();
    host.publish(project());
    host.publish(task("SET NULL"));
    host.create("Project", json!({"id": "p1", "name": "Launch"}))
        .expect("created");
    let write = host
        .create("Task", json!({"title": "Write", "projectId": "p1"}))
        .expect("created");
    host.ok(&Request::Delete {
        type_name: "Project".into(),
        id: "p1".into(),
        preconditions: Map::new(),
        expected_version: None,
    });
    let kept = host
        .get("Task", write["id"].as_str().expect("an id"))
        .expect("kept");
    assert!(kept.get("projectId").is_none());
    assert_eq!(kept["_version"], 2, "a SET NULL is an update");

    host.publish(task("RESTRICT"));
    host.create("Project", json!({"id": "p2", "name": "Ship"}))
        .expect("created");
    host.create("Task", json!({"title": "Pack", "projectId": "p2"}))
        .expect("created");
    let restricted = host.refused(&Request::Delete {
        type_name: "Project".into(),
        id: "p2".into(),
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(restricted.code, Code::Conflict);
    assert!(host.get("Project", "p2").is_ok(), "nothing deleted");
}

/// A plain ID that a foreign key holds is held to its target as a relation is,
/// under the field's own name: a list filters it by its value and through no
/// path, and a create stamps the one named createdBy with its caller.
#[test]
fn a_plain_id_is_held_to_the_row_it_names() {
    let link = |on_delete: &str| json!({"type": "Project", "onDelete": on_delete});
    let note = json!({"name": "Note", "fields": [
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "about", "typeRef": {"name": "string"}, "relation": link("SET NULL")},
        {"name": "createdBy", "typeRef": {"name": "string"}, "required": true, "relation": link("NO ACTION")}
    ]});
    let mut host = Host::new();
    host.publish(project());
    host.publish(note);
    let unknown = host.create("Note", json!({"title": "Plan"})).unwrap_err();
    assert!(
        unknown
            .message
            .contains("createdBy points at Project admin, which does not exist"),
        "{}",
        unknown.message
    );
    for id in ["admin", "p1"] {
        host.create("Project", json!({"id": id, "name": id}))
            .expect("created");
    }
    let dangling = host
        .create("Note", json!({"title": "Plan", "about": "p9"}))
        .unwrap_err();
    let issues = &dangling.details.as_ref().expect("the issues")["issues"];
    assert_eq!(
        (&issues[0]["path"], &issues[0]["rule"]),
        (&json!("/about"), &json!("relation"))
    );

    let plan = host
        .create("Note", json!({"title": "Plan", "about": "p1"}))
        .expect("created");
    assert_eq!(
        (&plan["about"], &plan["createdBy"]),
        (&json!("p1"), &json!("admin"))
    );
    assert_eq!(host.list("Note", json!({"about": {"eq": "p1"}})), ["Plan"]);
    let through = host.refused(&Request::List {
        type_name: "Note".into(),
        filter: json!({"about": {"name": {"eq": "p1"}}}),
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    });
    assert!(through.message.contains("name"), "{}", through.message);

    let mut delete = |id: &str| {
        host.run(&Request::Delete {
            type_name: "Project".into(),
            id: id.into(),
            preconditions: Map::new(),
            expected_version: None,
        })
    };
    let restricted = delete("admin").unwrap_err();
    assert_eq!(restricted.code, Code::Conflict);
    delete("p1").expect("the note lets go of it");
    let kept = host
        .get("Note", plan["id"].as_str().expect("an id"))
        .expect("kept");
    assert!(kept.get("about").is_none());
    assert_eq!(kept["createdBy"], "admin");
}

#[test]
fn a_list_filters_sorts_and_pages_as_a_tables_orm_does() {
    let mut host = Host::new();
    host.publish(project());
    host.publish(task(""));
    host.create("Project", json!({"id": "p1", "name": "Alpha"}))
        .expect("created");
    host.create("Project", json!({"id": "p2", "name": "Beta"}))
        .expect("created");
    for (title, points, project) in [
        ("a", Some(3), "p1"),
        ("b", None, "p2"),
        ("c", Some(1), "p1"),
        ("d", Some(3), "p2"),
        ("e", Some(8), "p2"),
    ] {
        let mut data = json!({"title": title, "projectId": project});
        if let Some(points) = points {
            data["points"] = json!(points);
        }
        host.create("Task", data).expect("created");
    }
    assert_eq!(
        host.list(
            "Task",
            json!({"project": {"name": {"eq": "Beta"}}, "points": {"lt": 8}})
        ),
        ["d"]
    );
    assert_eq!(
        host.list("Task", json!({"points": {"ne": 3}})).len(),
        3,
        "ne keeps no value"
    );
    let page = |host: &mut Host, cursor: Option<String>| {
        host.ok(&Request::List {
            type_name: "Task".into(),
            filter: Value::Null,
            sort: vec![Sort {
                field: "points".into(),
                desc: true,
            }],
            limit: Some(2),
            cursor,
            deleted: false,
        })
    };
    let first = page(&mut host, None);
    let titles = |page: &Value| -> Vec<String> {
        page["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|item| item["title"].as_str().unwrap_or_default().to_owned())
            .collect()
    };
    let mut seen = titles(&first);
    let mut next = first["next"].as_str().map(str::to_owned);
    while let Some(cursor) = next {
        let more = page(&mut host, Some(cursor));
        seen.extend(titles(&more));
        next = more["next"].as_str().map(str::to_owned);
    }
    // Points descending, no value last, ties by key (in the first term's
    // direction).
    assert_eq!(&seen[0], "e");
    assert_eq!(seen.len(), 5);
    assert_eq!(&seen[3], "c");
    assert_eq!(&seen[4], "b");
    let wrong = host.refused(&Request::List {
        type_name: "Task".into(),
        filter: json!({"title": {"gt": "a"}}),
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    });
    assert_eq!(wrong.code, Code::InvalidArgument);
}

/// Development mode deletes a row for good, whatever the type declares
/// (#1360): it lists no deleted row, restores none and offers no tool that
/// would. A type that declares no `deletedAt` has no deleted rows to ask of.
#[test]
fn development_mode_keeps_no_deleted_row() {
    let mut host = Host::new();
    host.publish(json!({"name": "Page", "kind": "DB", "types": {"Page": {"name": "Page", "role": "DBTable", "fields": [
        {"name": "title", "typeRef": {"name": "string"}},
        {"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}}
    ]}}}));
    host.publish(note(
        json!([{"name": "title", "typeRef": {"name": "string"}}]),
    ));
    let page = host
        .create("Page", json!({"title": "Plan"}))
        .expect("created");
    let id = page["id"].as_str().expect("an id").to_owned();
    host.ok(&Request::Delete {
        type_name: "Page".into(),
        id: id.clone(),
        preconditions: Map::new(),
        expected_version: None,
    });
    let deleted = |type_name: &str| Request::List {
        type_name: type_name.into(),
        filter: Value::Null,
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: true,
    };
    assert_eq!(host.ok(&deleted("Page"))["items"], json!([]));
    assert_eq!(host.refused(&deleted("Note")).code, Code::InvalidArgument);
    let gone = host.refused(&Request::Restore {
        type_name: "Page".into(),
        id,
        patch: Map::new(),
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(gone.code, Code::NotFound);
    let tools = host.ok(&Request::Tools).to_string();
    assert!(tools.contains("page_delete") && !tools.contains("restore_deleted"));
}

fn note(fields: Value) -> Value {
    json!({"name": "Note", "fields": fields})
}

#[test]
fn a_publish_renames_retypes_removes_and_tightens_with_no_compatibility_rule() {
    let mut host = Host::new();
    host.publish(note(json!([
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "size", "typeRef": {"name": "Generic.Int64"}},
        {"name": "body", "typeRef": {"name": "string"}}
    ])));
    let short = host
        .create("Note", json!({"title": "Hi", "size": 1, "body": "x"}))
        .expect("created");
    let long = host
        .create("Note", json!({"title": "A long title", "body": "y"}))
        .expect("created");

    // A removal and a rename: body's values go with it, and the rows are
    // rewritten at their versions.
    let renamed = host.publish(note(json!([
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "size", "typeRef": {"name": "Generic.Int64"}},
        {"name": "text", "typeRef": {"name": "string"}}
    ])));
    assert_eq!(renamed["version"], 2);
    assert_eq!(renamed["rewritten"], 2);
    let read = host
        .get("Note", short["id"].as_str().expect("an id"))
        .expect("read");
    assert_eq!(
        read,
        json!({"id": short["id"], "title": "Hi", "size": 1, "_version": 1})
    );

    // A retype the rows satisfy publishes; a tightening they do not is
    // refused, listing each row with what it fails, and changes nothing.
    host.publish(note(json!([
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "size", "typeRef": {"name": "number"}}
    ])));
    host.ok(&Request::Define { document: note(json!([
        {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 5},
        {"name": "size", "typeRef": {"name": "string"}},
        {"name": "rank", "typeRef": {"name": "Generic.Int64"}, "required": true}
    ])) });
    let refused = host.refused(&Request::Publish {
        type_name: "Note".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert_eq!(refused.code, Code::Conflict);
    assert_eq!(refused.class, "StoredRowsError");
    let details = refused.details.as_ref().expect("details");
    assert_eq!(details["version"], 4);
    let rows = details["rows"].as_array().expect("rows");
    assert_eq!(rows.len(), 2);
    let rules = |row: &Value| -> Vec<String> {
        row["issues"]
            .as_array()
            .expect("issues")
            .iter()
            .map(|issue| {
                format!(
                    "{} {}",
                    issue["path"].as_str().unwrap_or_default(),
                    issue["rule"].as_str().unwrap_or_default()
                )
            })
            .collect()
    };
    let of = |id: &Value| rows.iter().find(|row| row["id"] == *id).expect("listed");
    assert_eq!(rules(of(&short["id"])), ["/size type", "/rank required"]);
    assert_eq!(
        rules(of(&long["id"])),
        ["/title maxLength", "/rank required"]
    );
    assert_eq!(
        host.ok(&Request::Describe {
            type_name: "Note".into()
        })["version"],
        3,
        "nothing published"
    );

    // Discarded, they go, in the publish's transaction.
    let discarded = host.ok(&Request::Publish {
        type_name: "Note".into(),
        discard: true,
        renames: Vec::new(),
    });
    assert_eq!(discarded["version"], 4);
    assert_eq!(discarded["discarded"].as_array().map(Vec::len), Some(2));
    assert_eq!(host.list("Note", Value::Null).len(), 0);
    host.create("Note", json!({"title": "Ok", "size": "s", "rank": 1}))
        .expect("the new version serves");
}

#[test]
fn a_publish_that_adds_a_unique_field_fails_the_later_holders() {
    let mut host = Host::new();
    let fields =
        |unique: bool| json!([{"name": "title", "typeRef": {"name": "string"}, "unique": unique}]);
    host.publish(note(fields(false)));
    let a = host
        .create("Note", json!({"title": "same"}))
        .expect("created");
    let b = host
        .create("Note", json!({"title": "same"}))
        .expect("created");
    host.create("Note", json!({"title": "other"}))
        .expect("created");
    host.ok(&Request::Define {
        document: note(fields(true)),
    });
    let refused = host.refused(&Request::Publish {
        type_name: "Note".into(),
        discard: false,
        renames: Vec::new(),
    });
    let rows = refused.details.as_ref().expect("details")["rows"]
        .as_array()
        .cloned()
        .expect("rows");
    assert_eq!(rows.len(), 1);
    let (first, later) = if a["id"].as_str() < b["id"].as_str() {
        (&a, &b)
    } else {
        (&b, &a)
    };
    assert_eq!(rows[0]["id"], later["id"]);
    host.ok(&Request::Publish {
        type_name: "Note".into(),
        discard: true,
        renames: Vec::new(),
    });
    assert!(host
        .get("Note", first["id"].as_str().expect("an id"))
        .is_ok());
    assert_eq!(
        host.get("Note", later["id"].as_str().expect("an id"))
            .unwrap_err()
            .code,
        Code::NotFound
    );
}

fn ticket(behaviors: Value) -> Value {
    json!({"name": "Ticket", "behaviors": behaviors, "fields": [{"name": "title", "typeRef": {"name": "string"}}]})
}

fn ticket_flow() -> Value {
    json!({"name": "Workflow", "field": "status", "config": {
        "states": ["open", "closed"], "transitions": [{"from": "open", "to": "closed"}]
    }})
}

#[test]
fn a_publish_that_adds_a_use_fails_rows_without_its_value_and_removing_one_drops_its_state() {
    let mut host = Host::new();
    host.publish(ticket(json!([])));
    host.create("Ticket", json!({"title": "old"}))
        .expect("created");
    host.ok(&Request::Define {
        document: ticket(json!([ticket_flow()])),
    });
    let refused = host.refused(&Request::Publish {
        type_name: "Ticket".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert!(
        refused.message.contains("status is Workflow's value"),
        "{}",
        refused.message
    );
    host.ok(&Request::Publish {
        type_name: "Ticket".into(),
        discard: true,
        renames: Vec::new(),
    });

    // Timers on the type arms a deadline per row; removing it drops the
    // sub-table rows and the deadline with the use.
    host.publish(ticket(json!([
        ticket_flow(),
        {"name": "Timers", "config": {"deadlines": {"respond": {"start": {"create": true}, "afterMs": HOUR, "then": {"transition": "closed"}}}}}
    ])));
    let created = host
        .create("Ticket", json!({"title": "new"}))
        .expect("created");
    let id = created["id"].as_str().expect("an id").to_owned();
    assert_eq!(host.store.armed("Ticket", &id).len(), 1);
    assert_eq!(
        host.store
            .sub_rows("Ticket", &id, "Timers", "deadlines")
            .len(),
        1
    );
    host.publish(ticket(json!([ticket_flow()])));
    assert!(host.store.armed("Ticket", &id).is_empty());
    assert!(host
        .store
        .sub_rows("Ticket", &id, "Timers", "deadlines")
        .is_empty());
    assert_eq!(host.get("Ticket", &id).expect("kept")["status"], "open");
}

#[test]
fn a_rename_the_publish_names_keeps_its_values() {
    let mut host = Host::new();
    host.publish(note(json!([
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "body", "typeRef": {"name": "string"}}
    ])));
    let first = host
        .create("Note", json!({"title": "Hi", "body": "x"}))
        .expect("created");
    let second = host
        .create("Note", json!({"title": "Yo"}))
        .expect("created");
    let renamed = note(json!([
        {"name": "summary", "typeRef": {"name": "string"}, "required": true},
        {"name": "body", "typeRef": {"name": "string"}}
    ]));
    host.ok(&Request::Define {
        document: renamed.clone(),
    });
    let publish = |renames: &[&str]| Request::Publish {
        type_name: "Note".into(),
        discard: false,
        renames: renames.iter().map(|rename| (*rename).to_owned()).collect(),
    };

    // Unnamed, the rename is a removal and an addition, and the required
    // summary fails each row.
    let refused = host.refused(&publish(&[]));
    assert_eq!(refused.class, "StoredRowsError");

    // A rename it cannot be is refused before any row is read, as the
    // planner refuses a column's.
    for (rename, reason) in [
        ("title=summary", "want Note.old=Note.new"),
        ("Task.title=Task.summary", "want Note.old=Note.new"),
        ("Note=Memo", "want Note.old=Note.new"),
        ("Note.subject=Note.summary", "no field Note.subject"),
        (
            "Note.title=Note.heading",
            "the new version has no field Note.heading",
        ),
        ("Note.body=Note.summary", "still has a field Note.body"),
        ("Note.title=Note.body", "already has a field Note.body"),
    ] {
        let refused = host.refused(&publish(&[rename]));
        assert_eq!(refused.code, Code::InvalidArgument, "{rename}");
        assert!(
            refused.message.contains(reason),
            "{rename}: {}",
            refused.message
        );
    }
    let twice = host.refused(&publish(&[
        "Note.title=Note.summary",
        "Note.title=Note.summary",
    ]));
    assert!(twice.message.contains("renamed twice"), "{}", twice.message);

    // Named, the values move to the new field, held to it.
    let published = host.ok(&publish(&["Note.title=Note.summary"]));
    assert_eq!(published["version"], 2);
    assert_eq!(published["rewritten"], 2);
    let id = |row: &Value| row["id"].as_str().expect("an id").to_owned();
    assert_eq!(
        host.get("Note", &id(&first)).expect("kept"),
        json!({"id": first["id"], "summary": "Hi", "body": "x", "_version": 1})
    );
    assert_eq!(
        host.get("Note", &id(&second)).expect("kept")["summary"],
        "Yo"
    );

    // A type's first publish has no field to rename.
    host.ok(&Request::Define {
        document: json!({"name": "Memo", "fields": [{"name": "title", "typeRef": {"name": "string"}}]}),
    });
    let first_publish = host.refused(&Request::Publish {
        type_name: "Memo".into(),
        discard: false,
        renames: vec!["Memo.name=Memo.title".into()],
    });
    assert!(
        first_publish.message.contains("no published version"),
        "{}",
        first_publish.message
    );
}

fn invoice(behaviors: Value) -> Value {
    json!({"name": "Invoice", "behaviors": behaviors, "fields": [{"name": "title", "typeRef": {"name": "string"}}]})
}

fn numbered() -> Value {
    json!([{"name": "Numbering", "field": "number", "config": {"format": "INV-{seq:3}"}}])
}

#[test]
fn numbering_counts_in_the_layouts_shared_table_and_a_delete_leaves_a_gap() {
    let mut host = Host::new();
    host.publish(invoice(numbered()));
    let described = host.ok(&Request::Describe {
        type_name: "Invoice".into(),
    });
    assert_eq!(described["uses"][0]["tables"][0]["name"], "counts");
    assert_eq!(described["uses"][0]["tables"][0]["scope"], "schema");
    let number = |host: &mut Host, title: &str| -> (String, Value) {
        let created = host
            .create("Invoice", json!({"title": title}))
            .expect("created");
        (
            created["id"].as_str().expect("an id").to_owned(),
            created["number"].clone(),
        )
    };
    assert_eq!(number(&mut host, "a").1, "INV-001");
    let (second, label) = number(&mut host, "b");
    assert_eq!(label, "INV-002");
    // The count is the type's as a whole: one row of the shared table, its
    // version moved by each write of it.
    let count = host
        .store
        .shared_row("Invoice", "number", "counts", "*")
        .expect("the count is held")
        .clone();
    assert_eq!((count.values["last"].clone(), count.version), (json!(2), 2));
    host.ok(&Request::Delete {
        type_name: "Invoice".into(),
        id: second,
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(number(&mut host, "c").1, "INV-003", "a delete leaves a gap");

    // A publish that removes the use drops its counts with its state, so a
    // use added again counts from 1.
    host.publish(invoice(json!([])));
    assert!(host
        .store
        .shared_row("Invoice", "number", "counts", "*")
        .is_none());
    host.publish(invoice(numbered()));
    assert_eq!(number(&mut host, "d").1, "INV-001");
}

fn policy() -> Value {
    json!({"name": "Policy",
    "behaviors": [{"name": "Revisions", "config": {"review": {"permission": "policies.review"}}}],
    "fields": [
        {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 10},
        {"name": "body", "typeRef": {"name": "string"}},
        {"name": "code", "typeRef": {"name": "string"}, "unique": true}
    ]})
}

fn revisions(id: &str, operation: &str, params: Value) -> Request {
    Request::Operation {
        type_name: "Policy".into(),
        id: id.into(),
        use_id: "Revisions".into(),
        operation: operation.into(),
        params,
        preconditions: Map::new(),
        expected_version: None,
    }
}

#[test]
fn an_approval_writes_the_rows_own_fields_held_to_its_type() {
    let mut host = Host::new();
    host.publish(policy());
    let created = host
        .create("Policy", json!({"title": "Travel", "body": "Any class."}))
        .expect("created");
    let id = created["id"].as_str().expect("an id").to_owned();
    let reviewer = Caller::new("rita", ["policies"]);
    host.ok(&revisions(
        &id,
        "propose",
        json!({"patch": {"body": "Economy only."}}),
    ));
    let approved = host
        .as_(
            &reviewer,
            &revisions(&id, "approve", json!({"proposal": 1})),
        )
        .expect("approved");
    assert_eq!(approved["state"], "approved");
    // The operation's write of the row's own fields is the row's, and the
    // revision it made is kept beside the first.
    let row = host.get("Policy", &id).expect("read");
    assert_eq!(row["body"], "Economy only.");
    assert_eq!(row["title"], "Travel");
    assert_eq!(row["_version"], 3);
    assert_eq!(
        host.store
            .sub_rows("Policy", &id, "Revisions", "revisions")
            .len(),
        2
    );

    // A patch the core takes but the type refuses (too long a title, a
    // field it lacks, a unique code another row holds) is kept as a
    // proposal, and its approval is refused as a table's columns and its
    // unique index refuse the write, changing nothing.
    host.create("Policy", json!({"title": "Leave", "code": "P2"}))
        .expect("created");
    for (n, (patch, code)) in [
        (json!({"title": "A title past ten"}), Code::InvalidInstance),
        (json!({"subtitle": "none"}), Code::InvalidInstance),
        (json!({"code": "P2"}), Code::Conflict),
    ]
    .into_iter()
    .enumerate()
    {
        host.ok(&revisions(&id, "propose", json!({ "patch": patch })));
        let refused = host
            .as_(
                &reviewer,
                &revisions(&id, "approve", json!({"proposal": n + 2})),
            )
            .unwrap_err();
        assert_eq!(refused.code, code, "{}", refused.message);
    }
    let kept = host.get("Policy", &id).expect("read");
    assert_eq!(kept["title"], "Travel");
    assert!(kept.get("code").is_none());
    assert_eq!(kept["_version"], row["_version"].as_i64().unwrap() + 3);
}

#[test]
fn a_deadline_falls_due_through_the_runner() {
    let mut host = Host::new();
    host.publish(ticket(json!([
        ticket_flow(),
        {"name": "Timers", "config": {"deadlines": {"respond": {"start": {"create": true}, "afterMs": HOUR, "then": {"transition": "closed"}}}}}
    ])));
    let id = host
        .create("Ticket", json!({"title": "t"}))
        .expect("created")["id"]
        .as_str()
        .expect("an id")
        .to_owned();
    // The create's write is heard (Timers hears its row's writes): the
    // runner runs it as a change command first, which changes nothing.
    let ran = host.run_due();
    assert!(ran.iter().all(|ran| ran.outcome.is_ok()), "{ran:?}");
    assert!(ran
        .iter()
        .all(|ran| matches!(ran.request, Request::Change { .. })));
    assert_eq!(host.get("Ticket", &id).expect("read")["status"], "open");
    host.now += HOUR;
    let stale = host.refused(&Request::Deadline {
        type_name: "Ticket".into(),
        id: id.clone(),
        use_id: "Timers".into(),
        name: "respond".into(),
        at: host.now,
        payload: json!({"previous": true}),
    });
    assert_eq!(stale.code, Code::NotFound);
    let ran = host.run_due();
    assert!(
        ran.iter()
            .any(|ran| matches!(ran.request, Request::Deadline { .. }) && ran.outcome.is_ok()),
        "{ran:?}"
    );
    assert_eq!(host.get("Ticket", &id).expect("read")["status"], "closed");
    assert!(host.store.armed("Ticket", &id).is_empty());
    assert!(host.run_due().is_empty(), "nothing is left to run");
}

fn reactions_project() -> Value {
    json!({"name": "Project",
        "behaviors": [{"name": "Workflow", "field": "status", "config": {
            "states": ["planned", "active", "done"],
            "transitions": [{"from": "planned", "to": "active"}, {"from": "active", "to": "done"}]
        }}],
        "fields": [{"name": "id", "typeRef": {"name": "string"}, "key": true}, {"name": "name", "typeRef": {"name": "string"}}]})
}

fn reactions_task() -> Value {
    json!({"name": "Task",
        "behaviors": [
            {"name": "Reactions", "config": {"rules": [{"when": {"enters": "doing"}, "then": {"link": "project", "transition": "active"}}]}},
            {"name": "Workflow", "field": "status", "config": {
                "states": ["todo", "doing", "done"],
                "transitions": [{"from": "todo", "to": "doing"}, {"from": "doing", "to": "done"}]
            }}
        ],
        "fields": [{"name": "title", "typeRef": {"name": "string"}}, {"name": "project", "typeRef": {"name": "Project"}, "relation": {"type": "Project"}}]})
}

#[test]
fn reactions_hear_a_write_through_the_change_queue() {
    let mut host = Host::new();
    host.publish(reactions_project());
    host.publish(reactions_task());
    host.create("Project", json!({"id": "p1", "name": "Launch"}))
        .expect("created");
    let id = host
        .create("Task", json!({"title": "Write", "projectId": "p1"}))
        .expect("created")["id"]
        .as_str()
        .expect("an id")
        .to_owned();
    host.run_due();
    host.ok(&Request::Operation {
        type_name: "Task".into(),
        id,
        use_id: "status".into(),
        operation: "transition".into(),
        params: json!({"to": "doing"}),
        preconditions: Map::new(),
        expected_version: None,
    });
    assert_eq!(
        host.get("Project", "p1").expect("read")["status"],
        "planned",
        "heard after the commit"
    );
    let ran = host.run_due();
    assert!(ran.iter().all(|ran| ran.outcome.is_ok()), "{ran:?}");
    assert_eq!(host.get("Project", "p1").expect("read")["status"], "active");
}

#[test]
fn a_define_is_held_to_the_cores_check_of_its_configs() {
    let mut host = Host::new();
    let refused = host.refused(&Request::Define {
        document: ticket(json!([{"name": "Workflow", "field": "status", "config": {"states": ["open"], "initial": "lost"}}])),
    });
    assert_eq!(refused.code, Code::InvalidSchema);
    let unknown = host.refused(&Request::Define {
        document: ticket(json!([{"name": "Branches"}])),
    });
    assert_eq!(unknown.code, Code::InvalidSchema, "{}", unknown.message);
    let none = host.refused(&Request::Publish {
        type_name: "Ticket".into(),
        discard: false,
        renames: Vec::new(),
    });
    assert_eq!(none.code, Code::NotFound);
}

#[test]
fn a_request_and_its_unit_read_and_write_json() {
    let request: Request = serde_json::from_value(json!({
        "kind": "create", "type": "Order", "data": {"title": "Desk"}
    }))
    .expect("a create reads");
    assert_eq!(
        request,
        Request::Create {
            type_name: "Order".into(),
            data: object(json!({"title": "Desk"})),
            params: Map::new()
        }
    );
    let list: Request = serde_json::from_value(json!({
        "kind": "list", "type": "Order", "filter": {"status": {"eq": "paid"}}, "sort": [{"field": "title", "desc": true}], "limit": 5
    }))
    .expect("a list reads");
    assert!(matches!(list, Request::List { limit: Some(5), .. }));
    let _ = admin();
}

fn blueprint_team() -> Value {
    json!({
        "name": "Team",
        "fields": [
            {"name": "id", "typeRef": {"name": "string"}, "key": true},
            {"name": "name", "typeRef": {"name": "string"}, "required": true}
        ]
    })
}

fn blueprint_task() -> Value {
    json!({
        "name": "Step",
        "behaviors": [
            {"name": "Workflow", "field": "status", "config": {
                "states": ["todo", "done"],
                "transitions": [{"from": "todo", "to": "done"}]
            }},
            {"name": "Constants", "config": {"fields": ["stepKey"]}},
            {"name": "Dependencies", "config": {"schemas": ["Step"]}}
        ],
        "fields": [
            {"name": "stepKey", "typeRef": {"name": "string"}, "required": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 20},
            {"name": "priority", "typeRef": {"name": "Generic.Int64"}, "default": 1, "validateMin": 1},
            {"name": "code", "typeRef": {"name": "string"}, "unique": true},
            {"name": "dueAt", "typeRef": {"name": "Temporal.DateTime"}},
            {"name": "run", "typeRef": {"name": "Run"}, "relation": {"type": "Run"}},
            {"name": "team", "typeRef": {"name": "Team"}, "relation": {"type": "Team"}}
        ]
    })
}

fn blueprint_run(steps: Value) -> Value {
    json!({
        "name": "Run",
        "behaviors": [
            {"name": "Blueprint", "config": {
                "schema": "Step",
                "parentLink": "run",
                "keyField": "stepKey",
                "steps": steps
            }}
        ],
        "fields": [
            {"name": "name", "typeRef": {"name": "string"}, "required": true}
        ]
    })
}

#[test]
fn blueprint_stamps_children_with_defaults_and_normalizes_their_own_fields() {
    let mut host = Host::new();
    host.publish(blueprint_team());
    host.publish(blueprint_run(json!({
        "build": {"data": {"title": "Build", "dueAt": "2026-02-01T01:00:00+01:00", "teamId": "eng"}},
        "ship": {"after": ["build"], "data": {"title": "Ship", "priority": 2.0}}
    })));
    host.publish(blueprint_task());
    host.create("Team", json!({"id": "eng", "name": "Engineering"}))
        .expect("team");
    let run = host
        .create("Run", json!({"name": "Release 1"}))
        .expect("run created");
    let run_id = run["id"].as_str().expect("run id").to_owned();
    let listed = host.ok(&Request::List {
        type_name: "Step".into(),
        filter: json!({"runId": {"eq": run_id}}),
        sort: vec![Sort {
            field: "stepKey".into(),
            desc: false,
        }],
        limit: None,
        cursor: None,
        deleted: false,
    });
    let items = listed["items"].as_array().expect("items");
    assert_eq!(items.len(), 2);
    assert_eq!(items[0]["stepKey"], "build");
    assert_eq!(items[0]["priority"], 1, "child default is filled");
    assert_eq!(items[0]["dueAt"], "2026-02-01T00:00:00.000Z");
    assert_eq!(items[0]["teamId"], "eng");
    assert_eq!(items[1]["stepKey"], "ship");
    assert_eq!(items[1]["priority"], 2, "whole float normalized to int");
    assert_eq!(items[1]["dependenciesBlocked"], true);
}

#[test]
fn blueprint_refuses_invalid_child_own_fields_and_writes_nothing() {
    // Missing required field `title`, violated `validateMin` on `priority`,
    // and invalid `dueAt` format.
    let mut host = Host::new();
    host.publish(blueprint_team());
    host.publish(blueprint_run(json!({
        "bad": {"data": {"priority": 0, "dueAt": "not-a-date"}}
    })));
    host.publish(blueprint_task());
    let refused = host.create("Run", json!({"name": "Bad Run"})).unwrap_err();
    assert_eq!(refused.code, Code::InvalidInstance);
    let rules: Vec<(String, String)> = refused.details.as_ref().expect("details")["issues"]
        .as_array()
        .expect("issues")
        .iter()
        .map(|issue| {
            (
                issue["path"].as_str().unwrap_or_default().to_owned(),
                issue["rule"].as_str().unwrap_or_default().to_owned(),
            )
        })
        .collect();
    assert_eq!(
        rules,
        [
            ("/title".to_owned(), "required".to_owned()),
            ("/priority".to_owned(), "minimum".to_owned()),
            ("/dueAt".to_owned(), "format".to_owned()),
        ]
    );
    assert!(
        host.list("Run", Value::Null).is_empty(),
        "parent not written"
    );
    assert!(
        host.list("Step", Value::Null).is_empty(),
        "child not written"
    );
}

#[test]
fn blueprint_refuses_missing_child_relation_target() {
    let mut host = Host::new();
    host.publish(blueprint_team());
    host.publish(blueprint_run(json!({
        "s1": {"data": {"title": "First", "teamId": "ghost"}}
    })));
    host.publish(blueprint_task());
    let refused = host
        .create("Run", json!({"name": "Broken Link"}))
        .unwrap_err();
    assert_eq!(refused.code, Code::InvalidInstance);
    let issues = refused.details.as_ref().expect("details")["issues"]
        .as_array()
        .expect("issues");
    assert_eq!(issues.len(), 1);
    assert_eq!(issues[0]["path"], "/teamId");
    assert_eq!(issues[0]["rule"], "relation");
    assert!(host.list("Run", Value::Null).is_empty());
    assert!(host.list("Step", Value::Null).is_empty());
}

#[test]
fn blueprint_refuses_child_unique_conflicts_against_store_and_siblings() {
    // Conflict between two children stamped by the same Blueprint create.
    let mut host = Host::new();
    host.publish(blueprint_team());
    host.publish(blueprint_run(json!({
        "a": {"data": {"title": "A", "code": "dup"}},
        "b": {"data": {"title": "B", "code": "dup"}}
    })));
    host.publish(blueprint_task());
    let sibling_conflict = host
        .create("Run", json!({"name": "Duplicate Siblings"}))
        .unwrap_err();
    assert_eq!(sibling_conflict.code, Code::Conflict);
    assert!(host.list("Run", Value::Null).is_empty());
    assert!(host.list("Step", Value::Null).is_empty());

    // Conflict against an existing child row already in the store.
    let mut host = Host::new();
    host.publish(blueprint_team());
    host.publish(blueprint_run(json!({
        "only": {"data": {"title": "Unique", "code": "taken"}}
    })));
    host.publish(blueprint_task());
    host.create("Run", json!({"name": "First Run"}))
        .expect("first run succeeds");
    let store_conflict = host
        .create("Run", json!({"name": "Second Run"}))
        .unwrap_err();
    assert_eq!(store_conflict.code, Code::Conflict);
    assert_eq!(host.list("Run", Value::Null).len(), 1);
    assert_eq!(host.list("Step", Value::Null).len(), 1);
}

/// A company named through Aliased (D147), whose name a create gives.
fn company() -> Value {
    json!({"name": "Company", "behaviors": [{"name": "Aliased", "field": "name"}], "fields": [
        {"name": "city", "typeRef": {"name": "string"}}
    ]})
}

#[test]
fn a_create_gives_an_aliased_name_and_an_update_cannot() {
    let mut host = Host::new();
    host.publish(company());
    let acme = host
        .create("Company", json!({"name": "Acme", "city": "Oslo"}))
        .expect("a create gives the name");
    assert_eq!(acme["name"], "Acme");
    assert_eq!(acme["city"], "Oslo");
    let id = acme["id"].as_str().expect("an id").to_owned();
    assert_eq!(host.get("Company", &id).expect("read")["name"], "Acme");

    // The name is held to its kind at the create, as an own field is.
    let wrong = host.create("Company", json!({"name": 7})).unwrap_err();
    assert_eq!(wrong.code, Code::InvalidInstance, "{}", wrong.message);

    // A name another row holds, in its normalized form, is taken.
    let taken = host.create("Company", json!({"name": "acme"})).unwrap_err();
    assert!(taken.message.contains("name"), "{}", taken.message);

    // An update changes the name through rename alone.
    let refused = host
        .update("Company", &id, json!({"name": "Other"}))
        .unwrap_err();
    assert_eq!(refused.code, Code::InvalidInstance, "{}", refused.message);
    assert_eq!(host.get("Company", &id).expect("read")["name"], "Acme");
}

/// Development mode keeps no table beside a type's rows, so it takes no
/// type that asks for one, and says which decorator does.
#[test]
fn development_mode_takes_no_search_references_or_files() {
    let mut host = Host::new();
    for (member, value, decorator) in [
        ("searchable", json!({"title": "title"}), "@searchable"),
        ("rowReferences", json!({}), "@references"),
        (
            "attachments",
            json!({"released": "Released"}),
            "@attachments",
        ),
    ] {
        let mut document = json!({"name": "Page", "fields": [
            {"name": "id", "typeRef": {"name": "Identity.UUID"}, "key": true},
            {"name": "title", "typeRef": {"name": "string"}}
        ]});
        document[member] = value;
        let refused = host.refused(&Request::Define { document });
        assert_eq!(refused.code, Code::InvalidSchema, "{refused:?}");
        assert!(refused.message.contains(decorator), "{refused:?}");
        assert!(refused.message.contains("runtime mode"), "{refused:?}");
    }
}

/// Development mode holds no row to an audience, so it takes no type that
/// declares one, and answers nothing about rows while one an earlier
/// release published is live.
#[test]
fn development_mode_takes_no_audience() {
    let page = |audience: bool| {
        let mut document = json!({"name": "Page", "fields": [
            {"name": "id", "typeRef": {"name": "Identity.UUID"}, "key": true},
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}
        ]});
        if audience {
            document["audience"] = json!({"owner": "owner", "default": "private"});
        }
        document
    };
    let mut host = Host::new();
    let refused = host.refused(&Request::Define {
        document: page(true),
    });
    assert_eq!(refused.code, Code::InvalidSchema, "{refused:?}");
    assert!(refused.message.contains("runtime mode"), "{refused:?}");

    // A draft kept before is not published either.
    let write = |host: &mut Host, write: StoreWrite| {
        host.store.begin().expect("a transaction");
        host.store
            .apply(&Unit::of(vec![write]))
            .expect("the write applies");
        host.store.commit().expect("it commits");
    };
    write(
        &mut host,
        StoreWrite::PutDraft {
            type_name: "Page".into(),
            document: page(true),
        },
    );
    let publish = Request::Publish {
        type_name: "Page".into(),
        discard: false,
        renames: Vec::new(),
    };
    assert_eq!(host.refused(&publish).code, Code::InvalidSchema);

    host.publish(order());
    host.create("Order", json!({"title": "Desk"}))
        .expect("an order");
    write(
        &mut host,
        StoreWrite::PutVersion {
            type_name: "Page".into(),
            version: 1,
            document: page(true),
        },
    );
    let id = "00000000-0000-4000-8000-000000000001";
    for request in [
        json!({"kind": "get", "type": "Page", "id": id}),
        json!({"kind": "list", "type": "Page"}),
        json!({"kind": "create", "type": "Page", "data": {"owner": id}}),
        json!({"kind": "aggregate", "type": "Page", "measures": [{"name": "n", "op": "count"}]}),
        json!({"kind": "list", "type": "Order"}),
    ] {
        let request: Request = serde_json::from_value(request).expect("a request");
        let refused = host.refused(&request);
        assert_eq!(refused.code, Code::Conflict, "{request:?}: {refused:?}");
        assert!(refused.message.contains("Page"), "{refused:?}");
    }

    // A version without it serves again.
    host.publish(page(false));
    host.create("Page", json!({"id": id, "owner": id}))
        .expect("a page");
    assert_eq!(host.list("Order", Value::Null).len(), 1);
}

/// A store whose types stop standing while a request runs, as many times as
/// it is told.
struct Overtaken<'a> {
    store: &'a mut MemoryStore,
    times: usize,
    began: usize,
}

impl Store for Overtaken<'_> {
    fn due(&mut self, now: i64) -> Result<Vec<DueDeadline>, Refusal> {
        self.store.due(now)
    }

    fn queued(&mut self) -> Result<Vec<QueuedChange>, Refusal> {
        self.store.queued()
    }

    fn events(&mut self, after: i64) -> Result<Vec<QueuedEvent>, Refusal> {
        self.store.events(after)
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        self.began += 1;
        self.store.begin()
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        self.store.commit()
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        self.store.rollback()
    }

    fn read(&mut self, read: &StoreRead) -> Result<StoreAnswer, Refusal> {
        self.store.read(read)
    }

    fn apply(&mut self, unit: &Unit) -> Result<bool, Refusal> {
        self.store.apply(unit)
    }

    fn stands(&mut self) -> Result<bool, Refusal> {
        Ok(self.began > self.times)
    }
}

/// A request that read its types before another service's deploy changed
/// what their rows mean, and its rows after (#1325), runs again with what it
/// wrote undone, a read among them and one refused for it.
#[test]
fn a_request_whose_types_no_longer_stand_runs_again() {
    let mut host = Host::new();
    host.publish(order());
    let made = host
        .create("Order", json!({"title": "Desk"}))
        .expect("an order");
    let id = made["id"].as_str().expect("an id").to_owned();
    let mut ask = |request: Value, times: usize| {
        let request: Request = serde_json::from_value(request).expect("a request");
        let mut store = Overtaken {
            store: &mut host.store,
            times,
            began: 0,
        };
        let handler = Handler::new(&host.core, &host.declarations);
        let context = Context::new(admin(), host.now, "r".to_owned(), 7);
        let answer = serve(&handler, &mut store, &request, &context);
        (answer, store.began)
    };
    let list = || json!({"kind": "list", "type": "Order"});
    let create = || json!({"kind": "create", "type": "Order", "data": {"title": "Lamp"}});
    let count =
        |answer: Result<Value, Refusal>| answer.expect("a list")["items"].as_array().map(Vec::len);
    let get = json!({"kind": "get", "type": "Order", "id": id});
    assert_eq!(ask(get.clone(), 0).1, 1);
    let (answer, began) = ask(get, 2);
    assert_eq!(
        (answer.expect("the row")["title"].clone(), began),
        (json!("Desk"), 3)
    );

    let (_, began) = ask(create(), 1);
    assert_eq!(began, 2);
    assert_eq!(count(ask(list(), 0).0), Some(2));
    let refused = json!({"kind": "get", "type": "Order", "id": "none"});
    let (answer, began) = ask(refused, 1);
    let code = answer.expect_err("no row").code;
    assert_eq!((code, began), (Code::NotFound, 2));

    let (answer, began) = ask(create(), usize::MAX);
    assert_eq!(
        (answer.expect_err("busy").code, began),
        (Code::Busy, MAX_ATTEMPTS)
    );
    assert_eq!(count(ask(list(), 0).0), Some(2));
}
