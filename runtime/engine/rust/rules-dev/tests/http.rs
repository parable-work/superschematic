//! The routes over HTTP with no transport under them (D58's paths, D117):
//! each request through `Dev::http` as the engine's host would hand it
//! over, answered with the envelope or a problem, a list's bracket filters
//! typed by their fields, an operation named by its name alone, the event
//! queue as a page, and the tools MCP lists.

use serde_json::{json, Map, Value};
use superschematic_rules::Caller;
use superschematic_rules_dev::{Dev, Served};
use superschematic_rules_handler::http::{HttpRequest, HttpResponse, JSON, MERGE_PATCH};
use superschematic_rules_handler::{Policy, Store, StoreWrite, Unit};

const PREFIX: &str = "/namespaces/default";

fn dev() -> Dev {
    Dev::memory()
        .expect("SQLite opens")
        .with_clock(|| 1_767_225_600_000)
}

fn call(
    dev: &mut Dev,
    caller: Option<&Caller>,
    method: &str,
    path: &str,
    body: Option<(&str, Value)>,
) -> HttpResponse {
    call_with_headers(dev, caller, method, path, body, &[])
}

fn call_with_headers(
    dev: &mut Dev,
    caller: Option<&Caller>,
    method: &str,
    path: &str,
    body: Option<(&str, Value)>,
    extra: &[(&str, &str)],
) -> HttpResponse {
    let (path, query) = path.split_once('?').unwrap_or((path, ""));
    let mut headers: Vec<(String, String)> = extra
        .iter()
        .map(|(k, v)| ((*k).to_owned(), (*v).to_owned()))
        .collect();
    let body = body.map(|(media, value)| {
        headers.push(("Content-Type".to_owned(), media.to_owned()));
        serde_json::to_vec(&value).expect("JSON")
    });
    let request = HttpRequest {
        method: method.into(),
        path: format!("{PREFIX}{path}"),
        query: query.into(),
        headers,
        body,
    };
    match dev.http(caller, &request, "req-1") {
        Served::Response(response) => response,
        other => panic!("{method} {path} served {other:?}"),
    }
}

fn alice() -> Caller {
    Caller::new("alice", ["Task"])
}

fn task() -> Value {
    json!({"name": "Task",
        "fields": [
            {"name": "title", "typeRef": {"name": "string"}, "required": true},
            {"name": "estimate", "typeRef": {"name": "number"}},
            {"name": "urgent", "typeRef": {"name": "boolean"}}
        ],
        "behaviors": [{"name": "Workflow", "field": "status", "config": {
            "states": ["todo", "doing", "done"],
            "transitions": [{"from": "todo", "to": "doing"}, {"from": "doing", "to": "done"}]}}]})
}

fn published(dev: &mut Dev) {
    let me = alice();
    let defined = call(dev, Some(&me), "POST", "/schemas", Some((JSON, task())));
    assert_eq!(defined.status, 200, "{:?}", defined.json());
    let published = call(dev, Some(&me), "POST", "/schemas/Task/publish", None);
    assert_eq!(published.status, 200, "{:?}", published.json());
}

#[test]
fn a_publish_body_names_the_renames_it_means() {
    let mut dev = dev();
    let me = alice();
    published(&mut dev);
    let created = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t1", "data": {"title": "Desk"}}))),
    );
    assert_eq!(created.status, 201, "{:?}", created.json());
    let mut renamed = task();
    renamed["fields"][0]["name"] = json!("summary");
    let defined = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas",
        Some((JSON, renamed)),
    );
    assert_eq!(defined.status, 200, "{:?}", defined.json());
    let wrong = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/publish",
        Some((JSON, json!({"renames": "Task.title=Task.summary"}))),
    );
    assert_eq!(wrong.status, 400, "{:?}", wrong.json());
    let published = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/publish",
        Some((JSON, json!({"renames": ["Task.title=Task.summary"]}))),
    );
    assert_eq!(published.status, 200, "{:?}", published.json());
    let read = call(
        &mut dev,
        Some(&me),
        "GET",
        "/schemas/Task/instances/t1",
        None,
    );
    assert_eq!(read.json()["data"]["summary"], "Desk", "{:?}", read.json());
}

#[test]
fn a_row_is_written_read_listed_and_deleted_over_the_engines_paths() {
    let mut dev = dev();
    let me = alice();
    published(&mut dev);
    let created = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances",
        Some((
            JSON,
            json!({"id": "t1", "data": {"title": "Desk", "estimate": 3}}),
        )),
    );
    assert_eq!(created.status, 201, "{:?}", created.json());
    assert_eq!(created.header("etag"), Some("\"1\""));
    assert_eq!(
        created.header("location"),
        Some("/namespaces/default/schemas/Task/instances/t1")
    );
    assert_eq!(created.json()["data"]["status"], "todo");
    assert_eq!(created.json()["meta"]["requestId"], "req-1");
    for (id, estimate, urgent) in [("t2", 5, true), ("t3", 8, false)] {
        call(
            &mut dev,
            Some(&me),
            "POST",
            "/schemas/Task/instances",
            Some((
                JSON,
                json!({"id": id, "data": {"title": id, "estimate": estimate, "urgent": urgent}}),
            )),
        );
    }
    let got = call(
        &mut dev,
        Some(&me),
        "GET",
        "/schemas/Task/instances/t1",
        None,
    );
    assert_eq!(got.json()["data"]["title"], "Desk");

    lists(&mut dev, &me);

    // An update is a merge patch, and needs its media type.
    let wrong = call(
        &mut dev,
        Some(&me),
        "PATCH",
        "/schemas/Task/instances/t1",
        Some((JSON, json!({"title": "Lamp"}))),
    );
    assert_eq!(wrong.status, 415);
    assert_eq!(wrong.header("accept-patch"), Some(MERGE_PATCH));
    let updated = call(
        &mut dev,
        Some(&me),
        "PATCH",
        "/schemas/Task/instances/t1",
        Some((MERGE_PATCH, json!({"title": "Lamp"}))),
    );
    assert_eq!(updated.header("etag"), Some("\"2\""));

    // An operation is named by its name, which the one use that declares
    // it answers, or as <use>.<operation>.
    let moved = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances/t1/operations/transition",
        Some((JSON, json!({"to": "doing"}))),
    );
    assert_eq!(moved.status, 200, "{:?}", moved.json());
    let moved = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances/t1/operations/status.transition",
        Some((JSON, json!({"to": "done"}))),
    );
    assert_eq!(moved.status, 200, "{:?}", moved.json());
    let none = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances/t1/operations/fly",
        None,
    );
    assert_eq!(none.status, 404);

    let deleted = call(
        &mut dev,
        Some(&me),
        "DELETE",
        "/schemas/Task/instances/t1",
        None,
    );
    assert_eq!(deleted.status, 200);
    let gone = call(
        &mut dev,
        Some(&me),
        "GET",
        "/schemas/Task/instances/t1",
        None,
    );
    assert_eq!(gone.status, 404);
    assert_eq!(gone.json()["title"], "Not Found");

    // The types, a live version's record and its describe.
    let types = call(&mut dev, Some(&me), "GET", "/schemas", None);
    assert_eq!(
        types.json()["data"],
        json!([{"namespace": "default", "name": "Task", "liveVersion": 1}])
    );
    let schema = call(&mut dev, Some(&me), "GET", "/schemas/Task", None);
    assert_eq!(schema.json()["data"]["version"], 1);
    assert_eq!(schema.json()["data"]["document"]["name"], "Task");
    let described = call(&mut dev, Some(&me), "GET", "/schemas/Task/describe", None);
    assert_eq!(described.json()["data"]["mode"], "development");
}

// lists holds a list to the bracket filters, typed by their fields, and a
// sort.
fn lists(dev: &mut Dev, me: &Caller) {
    let listed = call(
        dev,
        Some(me),
        "GET",
        "/schemas/Task/instances?filter[estimate][gte]=4&filter[status]=todo&sort=-estimate",
        None,
    );
    assert_eq!(ids_of(&listed, "id"), ["t3", "t2"], "{:?}", listed.json());
    let urgent = call(
        dev,
        Some(me),
        "GET",
        "/schemas/Task/instances?filter[urgent]=true&filter[title][in]=t1,%20t2",
        None,
    );
    assert_eq!(urgent.json()["data"]["items"][0]["id"], "t2");
    assert_eq!(
        urgent.json()["data"]["items"].as_array().map(Vec::len),
        Some(1)
    );
    let refused = call(
        dev,
        Some(me),
        "GET",
        "/schemas/Task/instances?filter[estimate]=many",
        None,
    );
    assert_eq!(refused.status, 400);
    assert_eq!(refused.json()["code"], "invalid_argument");
}

#[test]
fn a_request_with_no_caller_is_401_and_the_policy_answers_403() {
    let mut dev = dev().with_policy(Policy::Permission);
    let unauthorized = call(&mut dev, None, "GET", "/schemas", None);
    assert_eq!(unauthorized.status, 401);
    assert_eq!(unauthorized.json()["code"], "unauthorized");
    let reader = Caller::new("reader", ["Task.read"]);
    let refused = call(
        &mut dev,
        Some(&reader),
        "POST",
        "/schemas",
        Some((JSON, task())),
    );
    assert_eq!(refused.status, 403);
    assert_eq!(
        refused.json()["detail"],
        "reader may not define Task in namespace default"
    );
    let other = call(
        &mut dev,
        Some(&reader),
        "GET",
        "/../../namespaces/east/schemas",
        None,
    );
    assert_eq!(other.status, 404);
}

fn event(dev: &mut Dev, type_name: &str, id: &str, kind: &str) {
    let store = dev.store();
    store.begin().expect("begun");
    let applied = store
        .apply(&Unit {
            signals: Vec::new(),
            fresh: Vec::new(),
            writes: vec![StoreWrite::Event {
                type_name: type_name.into(),
                id: id.into(),
                use_id: "Schedules".into(),
                kind: kind.into(),
                at: 1_767_225_600_000,
                payload: json!({"name": "nudge"}),
            }],
        })
        .expect("the event applies");
    assert!(applied);
    store.commit().expect("committed");
}

#[test]
fn the_event_queue_reads_as_a_page_from_a_cursor_kept_by_type() {
    let mut dev = dev().with_policy(
        Policy::from_json(&json!({"rules": [
            {"subject": "alice", "allow": true},
            {"action": "read", "schema": "Task", "allow": true}
        ]}))
        .expect("the policy reads"),
    );
    let me = alice();
    published(&mut dev);
    event(&mut dev, "Task", "t1", "run");
    event(&mut dev, "Secret", "s1", "run");
    event(&mut dev, "Task", "t2", "skip");
    let page = call(&mut dev, Some(&me), "GET", "/events", None);
    assert_eq!(
        page.json()["data"]["events"].as_array().map(Vec::len),
        Some(3)
    );
    assert_eq!(page.json()["data"]["next"], 3);
    let after = call(
        &mut dev,
        Some(&me),
        "GET",
        "/events?after=1&kind=skip",
        None,
    );
    let events = after.json()["data"]["events"].clone();
    assert_eq!(events.as_array().map(Vec::len), Some(1));
    assert_eq!(events[0]["instanceId"], "t2");
    assert_eq!(events[0]["schema"], "Task");
    assert_eq!(events[0]["at"], "2026-01-01T00:00:00.000Z");
    let head = call(&mut dev, Some(&me), "GET", "/events?after=head", None);
    assert_eq!(head.json()["data"]["events"], json!([]));
    assert_eq!(head.json()["data"]["next"], 3);

    // Another caller reads only the types it may read, and is refused a
    // read of one it may not.
    let bob = Caller::new("bob", Vec::<String>::new());
    let kept = call(&mut dev, Some(&bob), "GET", "/events", None);
    assert_eq!(ids_of(&kept, "schema"), ["Task", "Task"]);
    let refused = call(&mut dev, Some(&bob), "GET", "/events?schema=Secret", None);
    assert_eq!(refused.status, 403);
    let bad = call(&mut dev, Some(&bob), "GET", "/events?after=soon", None);
    assert_eq!(bad.status, 400);

    // A stream is the transport's to serve.
    let request = HttpRequest {
        method: "GET".into(),
        path: format!("{PREFIX}/events"),
        query: String::new(),
        headers: vec![("Accept".into(), "text/event-stream".into())],
        body: None,
    };
    assert!(matches!(
        dev.http(Some(&me), &request, "req-2"),
        Served::Stream { .. }
    ));
}

#[test]
fn the_tools_are_made_from_the_live_types_and_called_by_their_handles() {
    let mut dev = dev().with_policy(Policy::Permission);
    let me = Caller::new("alice", ["Task", "Note", "schemas"]);
    published(&mut dev);
    let note = json!({
        "name": "Note",
        "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}],
        "behaviors": [{"name": "Comments"}]
    });
    assert_eq!(
        call(&mut dev, Some(&me), "POST", "/schemas", Some((JSON, note))).status,
        200
    );
    assert_eq!(
        call(&mut dev, Some(&me), "POST", "/schemas/Note/publish", None).status,
        200
    );
    let tools = dev.tools(&me).expect("the tools");
    let annotations_of = |entries: &[Value], name: &str| -> Value {
        entries
            .iter()
            .find(|entry| entry["tool"]["name"] == name)
            .unwrap_or_else(|| panic!("tool {name} missing"))["tool"]["annotations"]
            .clone()
    };
    let read_only =
        json!({"readOnlyHint": true, "destructiveHint": false, "idempotentHint": false});
    let write = json!({"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false});
    for name in [
        "list_schemas",
        "describe_schema",
        "task_get",
        "task_list",
        "note_list_messages",
    ] {
        assert_eq!(annotations_of(&tools, name), read_only, "{name}");
    }
    for name in [
        "define_schema",
        "publish_schema",
        "task_create",
        "task_update",
        "task_delete",
        "task_transition",
        "note_post",
        "note_mark_read",
    ] {
        assert_eq!(annotations_of(&tools, name), write, "{name}");
    }
    let created = dev
        .call_tool(
            &me,
            "task_create",
            &object(json!({"data": {"id": "t1", "title": "Desk"}})),
        )
        .expect("called")
        .expect("a tool")
        .expect("created");
    assert_eq!(created["status"], "todo");
    let moved = dev
        .call_tool(
            &me,
            "task_transition",
            &object(json!({"id": "t1", "params": {"to": "doing"}})),
        )
        .expect("called")
        .expect("a tool")
        .expect("moved");
    assert_eq!(moved["to"], "doing");
    assert!(dev
        .call_tool(&me, "task_fly", &Map::new())
        .expect("called")
        .is_none());
    // A caller the policy refuses writes is offered no tool that writes,
    // except one whose behavior asks read (D77: markRead), whose D123
    // annotations still mark it as a write.
    let reader = Caller::new("reader", ["Task.read", "Note.read"]);
    let offered = dev.tools(&reader).expect("the tools");
    let names: Vec<&str> = offered
        .iter()
        .filter_map(|tool| tool["tool"]["name"].as_str())
        .collect();
    assert!(
        names.contains(&"task_get")
            && names.contains(&"note_list_messages")
            && names.contains(&"note_mark_read")
            && !names.contains(&"task_create")
            && !names.contains(&"note_post"),
        "{names:?}"
    );
    assert_eq!(annotations_of(&offered, "task_get"), read_only);
    assert_eq!(annotations_of(&offered, "note_list_messages"), read_only);
    assert_eq!(annotations_of(&offered, "note_mark_read"), write);
}

/// The in-app inbox is the notifier's (D153, #713): Comments' inbox, the
/// core's one operation of a namespace as a whole, is retired, so the
/// route answers that the core runs no such operation, while the
/// conversation it read stays the type's.
#[test]
fn the_inbox_is_the_notifiers_and_no_operation_of_the_core() {
    let mut dev = dev();
    let admin = Caller::new("admin", Vec::<String>::new());
    let document = json!({"name": "Review",
        "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}],
        "behaviors": [{"name": "Comments"}]});
    assert_eq!(
        call(
            &mut dev,
            Some(&admin),
            "POST",
            "/schemas",
            Some((JSON, document))
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut dev,
            Some(&admin),
            "POST",
            "/schemas/Review/publish",
            None
        )
        .status,
        200
    );
    let created = call(
        &mut dev,
        Some(&admin),
        "POST",
        "/schemas/Review/instances",
        Some((JSON, json!({"id": "x1", "data": {"title": "Plan"}}))),
    );
    assert_eq!(created.status, 201, "{:?}", created.json());
    let alice = Caller::new("alice", Vec::<String>::new());
    let posted = call(
        &mut dev,
        Some(&alice),
        "POST",
        "/schemas/Review/instances/x1/operations/post",
        Some((JSON, json!({"body": "Look, carol.", "mentions": ["carol"]}))),
    );
    assert_eq!(posted.status, 200, "{:?}", posted.json());
    let carol = Caller::new("carol", Vec::<String>::new());
    let inbox = call(
        &mut dev,
        Some(&carol),
        "POST",
        "/behaviors/Comments/operations/inbox",
        Some((JSON, json!({}))),
    );
    assert!(
        inbox.status >= 400 && inbox.status < 500,
        "{} {:?}",
        inbox.status,
        inbox.json()
    );
}

struct TestNamespaceComments;

impl superschematic_rules::Behavior for TestNamespaceComments {
    type Config = Value;

    fn declaration(&self) -> superschematic_rules::Declaration {
        superschematic_rules::Declaration::new("Comments")
            .sub_table(superschematic_rules::TableDecl::new(
                "messages",
                "id",
                ["id", "body"],
            ))
            .beside_operation("post")
            .operation("listMessages", false)
            .namespace_operation("inbox", false)
            .namespace_operation("searchMessages", false)
            .namespace_operation("claimDeliveries", true)
    }

    fn parse_config(
        &self,
        config: &Value,
        _target: &superschematic_rules::ConfigTarget<'_>,
    ) -> Result<Value, superschematic_rules::ConfigError> {
        Ok(config.clone())
    }

    fn operation(
        &self,
        cx: &superschematic_rules::Cx<'_, Value>,
        name: &str,
        params: &Value,
    ) -> superschematic_rules::Hook<Value> {
        match name {
            "post" => {
                let id = params
                    .get("id")
                    .and_then(Value::as_str)
                    .unwrap_or("m1")
                    .to_owned();
                let body = params
                    .get("body")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_owned();
                let mut values = serde_json::Map::new();
                values.insert("body".into(), Value::String(body));
                cx.insert_row("messages", &id, values)?;
                Ok(json!({"id": id}))
            }
            "listMessages" => {
                let rows = cx.sub_rows("messages")?;
                let items: Vec<Value> = rows
                    .into_iter()
                    .map(|row| json!({"id": row.key, "body": row.values.get("body")}))
                    .collect();
                Ok(json!({"items": items}))
            }
            other => Err(cx.defect(format!("unknown operation {other}"))),
        }
    }

    fn namespace(
        &self,
        cx: &superschematic_rules::NamespaceCx<'_>,
        name: &str,
        _params: &Value,
    ) -> superschematic_rules::Hook<Value> {
        let mut items = Vec::new();
        for (spec, used) in cx.uses()? {
            let page = cx.read_rows(&spec.name, &serde_json::Map::new(), &[], None)?;
            for row in &page.rows {
                for msg in cx.sub_rows(&spec.name, &row.key, used.id(), "messages")? {
                    items.push(json!({
                        "schema": spec.name,
                        "instanceId": row.key,
                        "messageId": msg.key,
                        "body": msg.values.get("body"),
                    }));
                }
            }
        }
        match name {
            "inbox" | "searchMessages" => Ok(json!({"items": items})),
            "claimDeliveries" => Ok(json!({"claimed": items})),
            other => Err(cx.defect(format!("unknown namespace operation {other}"))),
        }
    }
}

#[test]
fn http_namespace_operations_respect_per_operation_list_messages_refusal() {
    let mut core = superschematic_rules::Core::new();
    core.push(TestNamespaceComments);
    let decl_text = json!({
        "name": "Comments",
        "tables": [{"name": "messages", "key": "id", "fields": [{"name": "body", "type": "string"}]}],
        "operations": [
            {"name": "post", "writes": true},
            {"name": "listMessages", "writes": false}
        ]
    })
    .to_string();
    let declarations = superschematic_rules_handler::Declarations::from_files([decl_text.as_str()])
        .expect("declarations");
    let store = superschematic_rules_dev::SqliteStore::memory(&declarations).expect("sqlite store");
    let policy = Policy::from_json(&json!({"rules": [
        {"subject": "admin", "allow": true},
        {"subject": "admin", "behavior": true, "allow": true},
        {"behavior": "Comments", "allow": true},
        {"action": "read", "schema": "Ticket", "operation": "listMessages", "allow": false},
        {"action": "read", "allow": true}
    ]}))
    .expect("policy");
    let mut dev = Dev::over(core, declarations, store)
        .with_clock(|| 1_700_000_000_000)
        .with_policy(policy);

    let admin = Caller::new("admin", Vec::<String>::new());
    let reader = Caller::new("reader", Vec::<String>::new());

    for schema in ["Ticket", "Note"] {
        let doc = json!({
            "name": schema,
            "fields": [{"name": "title", "typeRef": {"name": "string"}}],
            "behaviors": [{"name": "Comments"}]
        });
        assert_eq!(
            call(
                &mut dev,
                Some(&admin),
                "POST",
                "/schemas",
                Some((JSON, doc))
            )
            .status,
            200
        );
        assert_eq!(
            call(
                &mut dev,
                Some(&admin),
                "POST",
                &format!("/schemas/{schema}/publish"),
                None
            )
            .status,
            200
        );
        let id = format!("{}1", schema.to_lowercase());
        assert_eq!(
            call(
                &mut dev,
                Some(&admin),
                "POST",
                &format!("/schemas/{schema}/instances"),
                Some((JSON, json!({"id": id, "data": {"title": schema}}))),
            )
            .status,
            201
        );
        assert_eq!(
            call(
                &mut dev,
                Some(&admin),
                "POST",
                &format!("/schemas/{schema}/instances/{id}/operations/post"),
                Some((
                    JSON,
                    json!({"id": "m1", "body": format!("msg on {schema}")})
                )),
            )
            .status,
            200
        );
    }

    // Reader can GET Ticket, but Ticket's messages are hidden from inbox, searchMessages, claimDeliveries.
    assert_eq!(
        call(
            &mut dev,
            Some(&reader),
            "GET",
            "/schemas/Ticket/instances/ticket1",
            None
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut dev,
            Some(&reader),
            "POST",
            "/schemas/Ticket/instances/ticket1/operations/listMessages",
            Some((JSON, json!({}))),
        )
        .status,
        403
    );

    for (op, field) in [
        ("inbox", "items"),
        ("searchMessages", "items"),
        ("claimDeliveries", "claimed"),
    ] {
        let resp = call(
            &mut dev,
            Some(&reader),
            "POST",
            &format!("/behaviors/Comments/operations/{op}"),
            Some((JSON, json!({}))),
        );
        assert_eq!(resp.status, 200, "{op}: {:?}", resp.json());
        let body = resp.json();
        let schemas: Vec<&str> = body["data"][field]
            .as_array()
            .unwrap_or_else(|| panic!("{op}: {body}"))
            .iter()
            .filter_map(|item| item["schema"].as_str())
            .collect();
        assert_eq!(schemas, vec!["Note"], "{op}: {body}");
    }
}

// ids_of is a member of each item of a page (`items`) or of the event
// queue's (`events`).
fn ids_of(response: &HttpResponse, member: &str) -> Vec<String> {
    let data = &response.json()["data"];
    let items = data
        .get("items")
        .or_else(|| data.get("events"))
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    items
        .iter()
        .filter_map(|item| item[member].as_str().map(str::to_owned))
        .collect()
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().expect("an object")
}

#[test]
fn if_match_refuses_stale_versions_with_412_before_writes() {
    let mut dev = dev();
    let me = alice();
    published(&mut dev);

    let created = call(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t1", "data": {"title": "Desk"}}))),
    );
    assert_eq!(created.status, 201);
    assert_eq!(created.header("etag"), Some("\"1\""));

    // Stale If-Match on PATCH -> 412 and row untouched.
    let stale_patch = call_with_headers(
        &mut dev,
        Some(&me),
        "PATCH",
        "/schemas/Task/instances/t1",
        Some((MERGE_PATCH, json!({"title": "Chair"}))),
        &[("If-Match", "\"99\"")],
    );
    assert_eq!(stale_patch.status, 412, "{:?}", stale_patch.json());
    assert_eq!(stale_patch.json()["code"], "precondition_failed");
    assert_eq!(
        call(
            &mut dev,
            Some(&me),
            "GET",
            "/schemas/Task/instances/t1",
            None
        )
        .json()["data"]["title"],
        "Desk"
    );

    // Matching If-Match on PATCH -> 200 and version advances to 2.
    let ok_patch = call_with_headers(
        &mut dev,
        Some(&me),
        "PATCH",
        "/schemas/Task/instances/t1",
        Some((MERGE_PATCH, json!({"title": "Lamp"}))),
        &[("If-Match", "\"1\"")],
    );
    assert_eq!(ok_patch.status, 200, "{:?}", ok_patch.json());
    assert_eq!(ok_patch.header("etag"), Some("\"2\""));

    // Stale If-Match on POST operation -> 412 and workflow unchanged.
    let stale_op = call_with_headers(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances/t1/operations/transition",
        Some((JSON, json!({"to": "doing"}))),
        &[("If-Match", "\"1\"")],
    );
    assert_eq!(stale_op.status, 412, "{:?}", stale_op.json());
    assert_eq!(stale_op.json()["code"], "precondition_failed");
    assert_eq!(
        call(
            &mut dev,
            Some(&me),
            "GET",
            "/schemas/Task/instances/t1",
            None
        )
        .json()["data"]["status"],
        "todo"
    );

    // Matching If-Match on POST operation -> 200 and version advances to 3.
    let ok_op = call_with_headers(
        &mut dev,
        Some(&me),
        "POST",
        "/schemas/Task/instances/t1/operations/transition",
        Some((JSON, json!({"to": "doing"}))),
        &[("If-Match", "\"2\"")],
    );
    assert_eq!(ok_op.status, 200, "{:?}", ok_op.json());

    // Stale If-Match on DELETE -> 412 and row remains live.
    let stale_del = call_with_headers(
        &mut dev,
        Some(&me),
        "DELETE",
        "/schemas/Task/instances/t1",
        None,
        &[("If-Match", "\"2\"")],
    );
    assert_eq!(stale_del.status, 412, "{:?}", stale_del.json());
    assert_eq!(
        call(
            &mut dev,
            Some(&me),
            "GET",
            "/schemas/Task/instances/t1",
            None
        )
        .status,
        200
    );

    // Wildcard If-Match: * succeeds; weak and malformed headers are 400.
    let wild = call_with_headers(
        &mut dev,
        Some(&me),
        "PATCH",
        "/schemas/Task/instances/t1",
        Some((MERGE_PATCH, json!({"title": "Shelf"}))),
        &[("If-Match", "*")],
    );
    assert_eq!(wild.status, 200, "{:?}", wild.json());
    assert_eq!(wild.header("etag"), Some("\"4\""));

    // Weak and non-numeric quoted ETags fail strong comparison with 412;
    // malformed unquoted headers fail with 400.
    for mismatch in ["W/\"4\"", "\"abc\""] {
        let refused = call_with_headers(
            &mut dev,
            Some(&me),
            "PATCH",
            "/schemas/Task/instances/t1",
            Some((MERGE_PATCH, json!({"title": "Bad"}))),
            &[("If-Match", mismatch)],
        );
        assert_eq!(refused.status, 412, "{mismatch}: {:?}", refused.json());
        assert_eq!(refused.json()["code"], "precondition_failed");
    }
    for bad in ["not-an-etag", ""] {
        let refused = call_with_headers(
            &mut dev,
            Some(&me),
            "PATCH",
            "/schemas/Task/instances/t1",
            Some((MERGE_PATCH, json!({"title": "Bad"}))),
            &[("If-Match", bad)],
        );
        assert_eq!(refused.status, 400, "{bad}: {:?}", refused.json());
        assert_eq!(refused.json()["code"], "bad_request");
    }

    // Matching If-Match on DELETE removes the row.
    let ok_del = call_with_headers(
        &mut dev,
        Some(&me),
        "DELETE",
        "/schemas/Task/instances/t1",
        None,
        &[("If-Match", "\"4\"")],
    );
    assert_eq!(ok_del.status, 200, "{:?}", ok_del.json());
    assert_eq!(
        call(
            &mut dev,
            Some(&me),
            "GET",
            "/schemas/Task/instances/t1",
            None
        )
        .status,
        404
    );
}

#[test]
fn acting_for_header_propagates_to_policy_and_validates_delegation() {
    // Policy::Permission requires actFor when Acting-For is set.
    let mut perm_dev = dev().with_policy(Policy::Permission);
    let admin = Caller::new("admin", ["Task"]);
    assert_eq!(
        call(
            &mut perm_dev,
            Some(&admin),
            "POST",
            "/schemas",
            Some((JSON, task()))
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut perm_dev,
            Some(&admin),
            "POST",
            "/schemas/Task/publish",
            None
        )
        .status,
        200
    );
    let plain_agent = Caller::new("agent", ["Task.read", "Task.write"]);
    let acting_agent = Caller::new("agent", ["Task.read", "Task.write", "actFor"]);

    let denied = call_with_headers(
        &mut perm_dev,
        Some(&plain_agent),
        "POST",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t1", "data": {"title": "Desk"}}))),
        &[("Acting-For", "bob")],
    );
    assert_eq!(denied.status, 403, "{:?}", denied.json());

    let allowed = call_with_headers(
        &mut perm_dev,
        Some(&acting_agent),
        "POST",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t1", "data": {"title": "Desk"}}))),
        &[("Acting-For", "bob")],
    );
    assert_eq!(allowed.status, 201, "{:?}", allowed.json());

    // Self-delegation and blank Acting-For are rejected with 400.
    let self_act = call_with_headers(
        &mut perm_dev,
        Some(&acting_agent),
        "GET",
        "/schemas/Task/instances/t1",
        None,
        &[("Acting-For", "agent")],
    );
    assert_eq!(self_act.status, 400, "{:?}", self_act.json());
    let blank = call_with_headers(
        &mut perm_dev,
        Some(&acting_agent),
        "GET",
        "/schemas/Task/instances/t1",
        None,
        &[("Acting-For", "   ")],
    );
    assert_eq!(blank.status, 400, "{:?}", blank.json());

    // Policy::Rules matches actingFor explicitly and never lets a rule without
    // actingFor grant a delegated allow.
    let policy = Policy::from_json(&json!({"rules": [
        {"subject": "admin", "allow": true},
        {"subject": "agent", "actingFor": "bob", "action": "write", "schema": "Task", "allow": true},
        {"subject": "agent", "action": "write", "schema": "Task", "allow": true}
    ]}))
    .expect("policy");
    let mut rules_dev = dev().with_policy(policy);
    assert_eq!(
        call(
            &mut rules_dev,
            Some(&admin),
            "POST",
            "/schemas",
            Some((JSON, task()))
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut rules_dev,
            Some(&admin),
            "POST",
            "/schemas/Task/publish",
            None
        )
        .status,
        200
    );
    assert_eq!(
        call_with_headers(
            &mut rules_dev,
            Some(&plain_agent),
            "POST",
            "/schemas/Task/instances",
            Some((JSON, json!({"id": "t1", "data": {"title": "Direct"}}))),
            &[],
        )
        .status,
        201
    );
    assert_eq!(
        call_with_headers(
            &mut rules_dev,
            Some(&plain_agent),
            "POST",
            "/schemas/Task/instances",
            Some((JSON, json!({"id": "t2", "data": {"title": "For Bob"}}))),
            &[("Acting-For", "bob")],
        )
        .status,
        201
    );
    let for_carol = call_with_headers(
        &mut rules_dev,
        Some(&plain_agent),
        "POST",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t3", "data": {"title": "For Carol"}}))),
        &[("Acting-For", "carol")],
    );
    assert_eq!(for_carol.status, 403, "{:?}", for_carol.json());
}

#[test]
fn cross_type_reads_enforce_policy_and_deadlines_run_under_system_principal() {
    use std::sync::{
        atomic::{AtomicI64, Ordering},
        Arc,
    };

    let blocker = json!({
        "name": "Blocker",
        "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}],
        "behaviors": [{"name": "Workflow", "field": "status", "config": {
            "states": ["open", "done"],
            "transitions": [{"from": "open", "to": "done"}]
        }}]
    });
    let item = json!({
        "name": "Item",
        "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}],
        "behaviors": [
            {"name": "Workflow", "field": "status", "config": {
                "states": ["open", "closed"],
                "transitions": [{"from": "open", "to": "closed"}]
            }},
            {"name": "Dependencies", "config": {
                "schemas": ["Blocker"],
                "gatedStates": ["closed"]
            }},
            {"name": "Timers", "config": {
                "deadlines": {
                    "expire": {"start": {"create": true}, "afterMs": 60_000, "then": {"transition": "closed"}}
                }
            }}
        ]
    });

    // Policy allows alice everything, bob only Item (NOT reading Blocker), and
    // system to run background writes.
    let allow_system = Policy::from_json(&json!({"rules": [
        {"subject": "alice", "allow": true},
        {"subject": "system", "allow": true},
        {"subject": "bob", "schema": "Item", "allow": true}
    ]}))
    .expect("policy");
    let now = Arc::new(AtomicI64::new(1_000_000));
    let clock = Arc::clone(&now);
    let mut host = Dev::memory()
        .expect("sqlite")
        .with_clock(move || clock.load(Ordering::SeqCst))
        .with_policy(allow_system);
    let admin = Caller::new("alice", Vec::<String>::new());
    let bob = Caller::new("bob", Vec::<String>::new());

    for (name, doc) in [("Blocker", blocker.clone()), ("Item", item.clone())] {
        assert_eq!(
            call(
                &mut host,
                Some(&admin),
                "POST",
                "/schemas",
                Some((JSON, doc))
            )
            .status,
            200
        );
        assert_eq!(
            call(
                &mut host,
                Some(&admin),
                "POST",
                &format!("/schemas/{name}/publish"),
                None
            )
            .status,
            200
        );
    }
    assert_eq!(
        call(
            &mut host,
            Some(&admin),
            "POST",
            "/schemas/Blocker/instances",
            Some((JSON, json!({"id": "b1", "data": {"title": "Gate"}}))),
        )
        .status,
        201
    );
    assert_eq!(
        call(
            &mut host,
            Some(&admin),
            "POST",
            "/schemas/Item/instances",
            Some((JSON, json!({"id": "i1", "data": {"title": "Work"}}))),
        )
        .status,
        201
    );
    assert_eq!(
        call(
            &mut host,
            Some(&admin),
            "POST",
            "/schemas/Item/instances/i1/operations/addBlocker",
            Some((JSON, json!({"schema": "Blocker", "id": "b1"}))),
        )
        .status,
        200
    );

    // Bob may read/write Item, but cannot read Blocker -> Dependencies' cross-type
    // read fails with 403 naming Blocker.
    let refused = call(
        &mut host,
        Some(&bob),
        "POST",
        "/schemas/Item/instances/i1/operations/listBlockers",
        Some((JSON, json!({}))),
    );
    assert_eq!(refused.status, 403, "{:?}", refused.json());
    assert!(
        refused.json()["detail"]
            .as_str()
            .unwrap_or("")
            .contains("Blocker"),
        "{:?}",
        refused.json()
    );

    // An unblocked item's deadline fires under the `system` principal when due.
    assert_eq!(
        call(
            &mut host,
            Some(&admin),
            "POST",
            "/schemas/Item/instances",
            Some((JSON, json!({"id": "i2", "data": {"title": "Timed"}}))),
        )
        .status,
        201
    );
    now.fetch_add(60_000, Ordering::SeqCst);
    let results = host.run_due().expect("run_due");
    assert!(!results.is_empty());
    assert!(results.iter().all(|r| r.outcome.is_ok()), "{results:?}");
    assert_eq!(
        call(
            &mut host,
            Some(&admin),
            "GET",
            "/schemas/Item/instances/i2",
            None
        )
        .json()["data"]["status"],
        "closed"
    );

    // When policy denies `system`, the deadline write is refused and Item stays open.
    let deny_system = Policy::from_json(&json!({"rules": [
        {"subject": "alice", "allow": true},
        {"subject": "system", "allow": false}
    ]}))
    .expect("policy");
    let now2 = Arc::new(AtomicI64::new(2_000_000));
    let clock2 = Arc::clone(&now2);
    let mut denied_host = Dev::memory()
        .expect("sqlite")
        .with_clock(move || clock2.load(Ordering::SeqCst))
        .with_policy(deny_system);
    assert_eq!(
        call(
            &mut denied_host,
            Some(&admin),
            "POST",
            "/schemas",
            Some((JSON, blocker))
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut denied_host,
            Some(&admin),
            "POST",
            "/schemas/Blocker/publish",
            None
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut denied_host,
            Some(&admin),
            "POST",
            "/schemas",
            Some((JSON, item))
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut denied_host,
            Some(&admin),
            "POST",
            "/schemas/Item/publish",
            None
        )
        .status,
        200
    );
    assert_eq!(
        call(
            &mut denied_host,
            Some(&admin),
            "POST",
            "/schemas/Item/instances",
            Some((
                JSON,
                json!({"id": "i3", "data": {"title": "BlockedSystem"}})
            )),
        )
        .status,
        201
    );
    now2.fetch_add(60_000, Ordering::SeqCst);
    let outcomes = denied_host.run_due().expect("run_due");
    assert!(
        outcomes
            .iter()
            .any(|r| r.outcome.as_ref().is_err_and(|e| e.status == 403)),
        "expected system deadline refusal: {outcomes:?}"
    );
    assert_eq!(
        call(
            &mut denied_host,
            Some(&admin),
            "GET",
            "/schemas/Item/instances/i3",
            None
        )
        .json()["data"]["status"],
        "open"
    );
}

fn call_ns(
    dev: &mut Dev,
    caller: Option<&Caller>,
    method: &str,
    ns: &str,
    path: &str,
    body: Option<(&str, Value)>,
) -> HttpResponse {
    let (path, query) = path.split_once('?').unwrap_or((path, ""));
    let mut headers = Vec::new();
    let body = body.map(|(media, value)| {
        headers.push(("Content-Type".to_owned(), media.to_owned()));
        serde_json::to_vec(&value).expect("JSON")
    });
    let request = HttpRequest {
        method: method.into(),
        path: format!("/namespaces/{ns}{path}"),
        query: query.into(),
        headers,
        body,
    };
    match dev.http(caller, &request, "req-ns") {
        Served::Response(response) => response,
        other => panic!("{method} /namespaces/{ns}{path} served {other:?}"),
    }
}

fn assert_dev_namespace_events_and_invalid(
    host: &mut Dev,
    admin: &Caller,
    user_a: &Caller,
    user_b: &Caller,
) {
    // Events are strictly isolated by namespace.
    {
        let store = host.store();
        store.set_namespace("tenant-a");
        store.begin().expect("begin");
        assert!(store
            .apply(&Unit::of(vec![StoreWrite::Event {
                type_name: "Task".into(),
                id: "t1".into(),
                use_id: "Schedules".into(),
                kind: "run".into(),
                at: 1_767_225_600_000,
                payload: json!({"tenant": "a"}),
            }]))
            .expect("apply"));
        store.commit().expect("commit");
    }
    let events_a = call_ns(host, Some(user_a), "GET", "tenant-a", "/events", None);
    assert_eq!(events_a.status, 200);
    assert_eq!(
        events_a.json()["data"]["events"].as_array().map(Vec::len),
        Some(1)
    );
    assert_eq!(
        events_a.json()["data"]["events"][0]["namespace"],
        "tenant-a"
    );
    let events_b = call_ns(host, Some(user_b), "GET", "tenant-b", "/events", None);
    assert_eq!(events_b.status, 200);
    assert_eq!(events_b.json()["data"]["events"], json!([]));

    // Invalid namespaces are rejected cleanly with 400.
    for bad in ["..", ".", "a..b", "bad%20ns"] {
        let resp = call_ns(host, Some(admin), "GET", bad, "/schemas", None);
        assert_eq!(resp.status, 400, "bad namespace {bad:?}: {:?}", resp.json());
        assert_eq!(resp.json()["code"], "bad_request");
    }
}

#[test]
fn dev_http_isolates_multiple_namespaces_over_sqlite_and_rejects_invalid() {
    let policy = Policy::from_json(&json!({"rules": [
        {"subject": "admin", "allow": true},
        {"namespace": "tenant-a", "subject": "user-a", "allow": true},
        {"namespace": "tenant-b", "subject": "user-b", "allow": true}
    ]}))
    .expect("policy");
    let mut host = dev().with_policy(policy);
    let admin = Caller::new("admin", Vec::<String>::new());
    let user_a = Caller::new("user-a", Vec::<String>::new());
    let user_b = Caller::new("user-b", Vec::<String>::new());

    // Publish Task in tenant-a and default, not yet in tenant-b.
    for ns in ["default", "tenant-a"] {
        assert_eq!(
            call_ns(
                &mut host,
                Some(&admin),
                "POST",
                ns,
                "/schemas",
                Some((JSON, task()))
            )
            .status,
            200
        );
        assert_eq!(
            call_ns(
                &mut host,
                Some(&admin),
                "POST",
                ns,
                "/schemas/Task/publish",
                None
            )
            .status,
            200
        );
    }

    // Create rows in tenant-a and default with the same id.
    let created_a = call_ns(
        &mut host,
        Some(&user_a),
        "POST",
        "tenant-a",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t1", "data": {"title": "Alpha"}}))),
    );
    assert_eq!(created_a.status, 201);
    assert_eq!(
        created_a.header("location"),
        Some("/namespaces/tenant-a/schemas/Task/instances/t1")
    );
    let created_default = call_ns(
        &mut host,
        Some(&admin),
        "POST",
        "default",
        "/schemas/Task/instances",
        Some((JSON, json!({"id": "t1", "data": {"title": "Default"}}))),
    );
    assert_eq!(created_default.status, 201);

    // Schema listings and GET /schemas/Task emit the active namespace and stay isolated.
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_a),
            "GET",
            "tenant-a",
            "/schemas",
            None
        )
        .json()["data"],
        json!([{"namespace": "tenant-a", "name": "Task", "liveVersion": 1}])
    );
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_a),
            "GET",
            "tenant-a",
            "/schemas/Task",
            None
        )
        .json()["data"]["namespace"],
        "tenant-a"
    );
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_b),
            "GET",
            "tenant-b",
            "/schemas",
            None
        )
        .json()["data"],
        json!([])
    );

    // Policy isolates user-a to tenant-a and cites tenant-b on denial.
    let denied = call_ns(
        &mut host,
        Some(&user_a),
        "GET",
        "tenant-b",
        "/schemas/Task/instances",
        None,
    );
    assert_eq!(denied.status, 403);
    assert_eq!(
        denied.json()["detail"],
        "user-a may not read Task in namespace tenant-b"
    );

    // Publish Task in tenant-b and verify row isolation.
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_b),
            "POST",
            "tenant-b",
            "/schemas",
            Some((JSON, task()))
        )
        .status,
        200
    );
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_b),
            "POST",
            "tenant-b",
            "/schemas/Task/publish",
            None
        )
        .status,
        200
    );
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_b),
            "GET",
            "tenant-b",
            "/schemas/Task/instances",
            None
        )
        .json()["data"]["items"],
        json!([])
    );
    assert_eq!(
        call_ns(
            &mut host,
            Some(&user_a),
            "GET",
            "tenant-a",
            "/schemas/Task/instances/t1",
            None
        )
        .json()["data"]["title"],
        "Alpha"
    );
    assert_eq!(
        call_ns(
            &mut host,
            Some(&admin),
            "GET",
            "default",
            "/schemas/Task/instances/t1",
            None
        )
        .json()["data"]["title"],
        "Default"
    );

    assert_dev_namespace_events_and_invalid(&mut host, &admin, &user_a, &user_b);
}
