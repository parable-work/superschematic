//! The HTTP routes, batch items and MCP tools make the same row request.
mod common;

use common::{object, Host};
use serde_json::{json, Value};
use superschematic_rules::Code;
use superschematic_rules_handler::http::{route, HttpRequest, Routed, JSON, MERGE_PATCH};
use superschematic_rules_handler::{serve, tools, Context, Handler, Reading, Request};

fn call(kind: &str) -> Value {
    let mut call = json!({"kind": kind, "type": "Task"});
    if kind == "operation" {
        call["use"] = json!("a.status");
        call["operation"] = json!("transition");
    }
    call
}

fn batch(item: Value) -> Request {
    let got = tools::request_of(&json!({"kind": "batch"}), &object(json!({"items": [item]})))
        .expect("batch");
    let Request::Batch { mut items, .. } = got else {
        panic!("not a batch")
    };
    items.remove(0)
}

#[test]
fn the_same_guards_reach_the_handler_from_every_surface() {
    let guards = json!({"Lease": {"token": 17}});
    for (kind, method, suffix, body) in [
        (
            "update",
            "PATCH",
            "",
            Some(json!({"title": "new", "preconditions": null, "expectedVersion": 21})),
        ),
        ("delete", "DELETE", "", None),
        ("restore", "POST", "/restore", None),
        (
            "operation",
            "POST",
            "/operations/a.status.transition",
            Some(json!({"to": "done", "expectedVersion": 21})),
        ),
    ] {
        let mut args = json!({"id": "t1", "expectedVersion": 3, "preconditions": guards});
        if let Some(body) = &body {
            let name = if kind == "operation" {
                "params"
            } else {
                "patch"
            };
            args[name] = body.clone();
        }
        let single = tools::request_of(&call(kind), &object(args.clone())).expect("row tool");
        let mut item = call(kind);
        item.as_object_mut().unwrap().extend(object(args));
        assert_eq!(batch(item), single, "{kind}");
        let routed = route(
            &HttpRequest {
                method: method.into(),
                path: format!("/namespaces/default/schemas/Task/instances/t1{suffix}"),
                query: String::new(),
                headers: vec![
                    (
                        "content-type".into(),
                        if method == "PATCH" { MERGE_PATCH } else { JSON }.into(),
                    ),
                    ("If-Match".into(), "\"3\"".into()),
                    ("Preconditions".into(), guards.to_string()),
                ],
                body: body.map(|v| v.to_string().into_bytes()),
            },
            "q",
        );
        let Routed::Handle { request, .. } = routed else {
            panic!("route {kind}")
        };
        assert_eq!(*request, single, "{kind}");
        let row = serde_json::to_value(single).unwrap();
        assert_eq!(row["preconditions"], guards, "{kind}");
        assert_eq!(row["expectedVersion"], 3, "{kind}");
        if kind == "operation" {
            assert_eq!(row["use"], "a.status");
            assert_eq!(row["params"]["expectedVersion"], 21);
        }
        if kind == "update" {
            assert_eq!(row["patch"]["expectedVersion"], 21);
        }
    }
}

#[test]
fn create_takes_a_separate_key_only_in_http_and_a_batch() {
    let post = |body: Value| {
        route(
            &HttpRequest {
                method: "POST".into(),
                path: "/namespaces/default/schemas/Task/instances".into(),
                query: String::new(),
                headers: vec![("content-type".into(), JSON.into())],
                body: Some(body.to_string().into_bytes()),
            },
            "q",
        )
    };
    let args = json!({"data": {"id": "t1"}, "behaviors": {"Workflow": {"state": "todo"}}});
    let single = tools::request_of(&call("create"), &object(args.clone())).unwrap();
    for (id, data) in [("t1", json!({})), ("other", json!({"id": "t1"}))] {
        let body = json!({"id": id, "data": data, "behaviors": args["behaviors"]});
        let Routed::Handle { request, .. } = post(body.clone()) else {
            panic!("create")
        };
        assert_eq!(*request, single);
        let mut item = call("create");
        item.as_object_mut().unwrap().extend(object(body.clone()));
        assert_eq!(batch(item), single);
        assert!(tools::request_of(&call("create"), &object(body)).is_err());
    }
    let Routed::Answer(problem) = post(json!({"data": {}, "type": "Other"})) else {
        panic!("the HTTP path already names Task");
    };
    assert_eq!(problem.status, 400);
    assert_eq!(
        problem.json()["detail"],
        r#"A create body has only "id", "data" and "behaviors", not "type""#
    );
}

#[test]
fn a_stale_tool_cannot_change_the_row() {
    let mut host = Host::new();
    host.publish(
        json!({"name": "Task", "fields": [{"name": "title", "typeRef": {"name": "string"}}]}),
    );
    host.create("Task", json!({"id": "t1", "title": "old"}))
        .unwrap();
    let entry = host.ok(&Request::Tools);
    let update = tools::offered(entry.as_array().unwrap(), "task_update").unwrap();
    let edit = |version| {
        tools::request_of(
            &update["call"],
            &object(json!({
                "id": "t1", "patch": {"title": "new"}, "expectedVersion": version,
            })),
        )
        .unwrap()
    };
    assert_eq!(host.refused(&edit(9)).status, 412);
    assert_eq!(host.get("Task", "t1").unwrap()["title"], "old");
    assert_eq!(host.ok(&edit(1))["title"], "new");
}

#[test]
fn the_tool_schemas_publish_the_members_for_each_kind() {
    let mut host = Host::new();
    host.publish(json!({"name": "Task", "fields": [
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}},
        {"name": "rank", "typeRef": {"name": "number"}}
    ], "behaviors": [{"name": "Comments"}, {"name": "Pool", "config": {"order": "rank"}}]}));
    // Runtime mode offers restore for a table that keeps its deleted rows.
    let handler = Handler::new(&host.core, &host.declarations).with_reading(Reading::Queries);
    let context = Context::new(common::admin(), host.now, "tools", 1);
    let listed = serve(&handler, &mut host.store, &Request::Tools, &context).expect("tools");
    let schema =
        |name| &tools::offered(listed.as_array().unwrap(), name).unwrap()["tool"]["inputSchema"];
    let item = &schema("batch")["properties"]["items"]["items"];
    assert_eq!(item["properties"]["use"]["type"], "string");
    assert_eq!(item["properties"]["preconditions"]["type"], "object");
    let choices = item["oneOf"].as_array().unwrap();
    assert_eq!(choices.len(), 6);
    for choice in choices {
        let props = &choice["properties"];
        let kind = props["kind"]["const"].as_str().unwrap();
        let guarded = matches!(kind, "update" | "delete" | "restore" | "operation");
        assert_eq!(props.get("use").is_some(), kind == "operation", "{kind}");
        assert_eq!(props.get("expectedVersion").is_some(), guarded, "{kind}");
        assert_eq!(props.get("preconditions").is_some(), guarded, "{kind}");
        assert_eq!(choice["additionalProperties"], false);
    }
    for name in [
        "task_update",
        "task_delete",
        "task_restore_deleted",
        "task_post",
    ] {
        let props = &schema(name)["properties"];
        assert_eq!(props["expectedVersion"]["type"], "integer", "{name}");
        assert_eq!(props["preconditions"]["type"], "object", "{name}");
        assert!(props.get("use").is_none() && props.get("operation").is_none());
    }
    assert_eq!(schema("task_update")["required"], json!(["id", "patch"]));
    assert_eq!(schema("task_restore_deleted")["required"], json!(["id"]));
    assert_eq!(
        schema("task_update")["properties"]["patch"]["properties"]["title"]["type"],
        "string"
    );
    for name in ["task_create", "task_pick", "task_get"] {
        let props = &schema(name)["properties"];
        assert!(
            props.get("expectedVersion").is_none() && props.get("preconditions").is_none(),
            "{name}"
        );
    }
}

#[test]
fn guards_and_fixed_targets_are_checked_before_dispatch() {
    for (kind, args, message) in [
        (
            "update",
            json!({"id": "a", "patch": {}, "expectedVersion": 1.5}),
            "expectedVersion is a whole number",
        ),
        (
            "delete",
            json!({"id": "a", "expectedVersion": "2"}),
            "expectedVersion is a whole number",
        ),
        (
            "restore",
            json!({"id": "a", "preconditions": []}),
            "preconditions is an object",
        ),
        (
            "create",
            json!({"data": {}, "preconditions": {}}),
            "a create has no \"preconditions\"",
        ),
        (
            "operation",
            json!({"id": "a", "use": "other"}),
            "an operation has no \"use\"",
        ),
        (
            "operation",
            json!({"id": "a", "operation": "other"}),
            "an operation has no \"operation\"",
        ),
        (
            "delete",
            json!({"id": "a", "type": "Other"}),
            "a delete has no \"type\"",
        ),
        ("update", json!({"id": "a"}), "patch is required"),
        ("create", json!({}), "data is required"),
    ] {
        let error = tools::request_of(&call(kind), &object(args)).expect_err(kind);
        assert_eq!(error.code, Code::InvalidArgument);
        assert_eq!(error.message, message);
    }
}
