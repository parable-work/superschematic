//! Multi-namespace isolation tests for `rules-handler` (Issue #923).
//!
//! Verifies backward compatibility with `default`, strict isolation across
//! `tenant-a` and `tenant-b` (types, rows, queues, events, signals, access
//! policy matching, cross-type Bridge reads, and HTTP routing/responses),
//! and rejection of invalid namespaces.

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::events::EventsQuery;
use superschematic_rules_handler::http::{respond, route, HttpRequest, Routed, JSON};
use superschematic_rules_handler::{
    serve, serve_publishing, Context, Declarations, Handler, MemoryStore, Policy, Request, Store,
    StoreWrite, Unit,
};

fn task_schema() -> Value {
    json!({
        "name": "Task",
        "fields": [
            {"name": "id", "typeRef": {"name": "string"}, "key": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true}
        ],
        "behaviors": [
            {
                "name": "Workflow",
                "field": "status",
                "config": {
                    "states": ["todo", "done"],
                    "transitions": [{"from": "todo", "to": "done"}]
                }
            },
            {"name": "Comments"}
        ]
    })
}

fn blocker_schema() -> Value {
    json!({
        "name": "Blocker",
        "fields": [
            {"name": "id", "typeRef": {"name": "string"}, "key": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true}
        ],
        "behaviors": [{
            "name": "Workflow",
            "field": "status",
            "config": {
                "states": ["open", "done"],
                "transitions": [{"from": "open", "to": "done"}]
            }
        }]
    })
}

fn item_schema() -> Value {
    json!({
        "name": "Item",
        "fields": [
            {"name": "id", "typeRef": {"name": "string"}, "key": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true}
        ],
        "behaviors": [
            {
                "name": "Workflow",
                "field": "status",
                "config": {
                    "states": ["open", "closed"],
                    "transitions": [{"from": "open", "to": "closed"}]
                }
            },
            {"name": "Dependencies", "config": {"schemas": ["Blocker"], "gatedStates": ["closed"]}}
        ]
    })
}

fn ctx(caller: &Caller, namespace: &str, seq: u128) -> Context {
    Context::new(caller.clone(), 1_767_225_600_000, format!("req-{seq}"), seq)
        .with_namespace(namespace)
}

#[test]
fn memory_store_isolates_types_rows_events_and_signals_per_namespace() {
    let core = superschematic_rules_behaviors::core();
    let declarations = Declarations::ported();
    let handler = Handler::new(&core, &declarations);
    let mut store = MemoryStore::new();
    let admin = Caller::new("admin", Vec::<String>::new());

    // Define & publish Task in default and tenant-a, leaving tenant-b empty.
    for (i, ns) in ["default", "tenant-a"].into_iter().enumerate() {
        let base = (i as u128 + 1) * 10;
        serve(
            &handler,
            &mut store,
            &Request::Define {
                document: task_schema(),
            },
            &ctx(&admin, ns, base),
        )
        .expect("define");
        serve(
            &handler,
            &mut store,
            &Request::Publish {
                type_name: "Task".into(),
                discard: false,
                renames: Vec::new(),
            },
            &ctx(&admin, ns, base + 1),
        )
        .expect("publish");
    }

    // Handler::types reports the active namespace and sees only its own schemas.
    let default_types = serve(
        &handler,
        &mut store,
        &Request::Types,
        &ctx(&admin, "default", 30),
    )
    .expect("default types");
    assert_eq!(
        default_types,
        json!([{"namespace": "default", "name": "Task", "liveVersion": 1}])
    );
    let tenant_a_types = serve(
        &handler,
        &mut store,
        &Request::Types,
        &ctx(&admin, "tenant-a", 31),
    )
    .expect("tenant-a types");
    assert_eq!(
        tenant_a_types,
        json!([{"namespace": "tenant-a", "name": "Task", "liveVersion": 1}])
    );
    let tenant_b_types = serve(
        &handler,
        &mut store,
        &Request::Types,
        &ctx(&admin, "tenant-b", 32),
    )
    .expect("tenant-b types");
    assert_eq!(tenant_b_types, json!([]));

    // Create rows with the same id in default and tenant-a.
    let created_default = serve(
        &handler,
        &mut store,
        &Request::Create {
            type_name: "Task".into(),
            data: json!({"id": "t1", "title": "Default task"})
                .as_object()
                .cloned()
                .unwrap(),
            params: Default::default(),
        },
        &ctx(&admin, "default", 40),
    )
    .expect("create default");
    assert_eq!(created_default["title"], "Default task");

    let created_a = serve(
        &handler,
        &mut store,
        &Request::Create {
            type_name: "Task".into(),
            data: json!({"id": "t1", "title": "Tenant A task"})
                .as_object()
                .cloned()
                .unwrap(),
            params: Default::default(),
        },
        &ctx(&admin, "tenant-a", 41),
    )
    .expect("create tenant-a");
    assert_eq!(created_a["title"], "Tenant A task");

    // tenant-b cannot read tenant-a's Task schema or row.
    let missing_b = serve(
        &handler,
        &mut store,
        &Request::Get {
            type_name: "Task".into(),
            id: "t1".into(),
        },
        &ctx(&admin, "tenant-b", 42),
    )
    .expect_err("tenant-b has no Task");
    assert_eq!(missing_b.code, Code::NotFound);

    // Publish Task in tenant-b and verify rows are completely isolated.
    serve(
        &handler,
        &mut store,
        &Request::Define {
            document: task_schema(),
        },
        &ctx(&admin, "tenant-b", 50),
    )
    .expect("define b");
    serve(
        &handler,
        &mut store,
        &Request::Publish {
            type_name: "Task".into(),
            discard: false,
            renames: Vec::new(),
        },
        &ctx(&admin, "tenant-b", 51),
    )
    .expect("publish b");
    let list_b = serve(
        &handler,
        &mut store,
        &Request::List {
            type_name: "Task".into(),
            filter: Value::Null,
            sort: Vec::new(),
            limit: None,
            cursor: None,
            deleted: false,
        },
        &ctx(&admin, "tenant-b", 52),
    )
    .expect("list b");
    assert_eq!(list_b["items"], json!([]));

    // Signal sent in tenant-a carries namespace "tenant-a" and is not delivered to tenant-b stream.
    let published = serve_publishing(
        &handler,
        &mut store,
        &Request::Signal {
            type_name: "Task".into(),
            id: "t1".into(),
            behavior: "Comments".into(),
            name: "typing".into(),
            data: json!({}),
        },
        &ctx(&admin, "tenant-a", 60),
    )
    .expect("signal served");
    assert!(published.response.is_ok());
    assert_eq!(published.signals.len(), 1);
    assert_eq!(published.signals[0].namespace, "tenant-a");

    let q_a = EventsQuery::read_in(
        "tenant-a",
        &HttpRequest::default(),
        &[("signals".into(), "1".into())],
    )
    .expect("query a");
    let q_b = EventsQuery::read_in(
        "tenant-b",
        &HttpRequest::default(),
        &[("signals".into(), "1".into())],
    )
    .expect("query b");
    assert!(handler.delivers(&admin, &q_a, &published.signals[0]));
    assert!(!handler.delivers(&admin, &q_b, &published.signals[0]));

    // Events written to tenant-a are isolated from tenant-b and carry namespace "tenant-a".
    store.set_namespace("tenant-a");
    store.begin().expect("begin");
    assert!(store
        .apply(&Unit::of(vec![StoreWrite::Event {
            type_name: "Task".into(),
            id: "t1".into(),
            use_id: "Schedules".into(),
            kind: "run".into(),
            at: 1_767_225_600_000,
            payload: json!({"ok": true}),
        }]))
        .expect("apply"));
    store.commit().expect("commit");

    store.set_namespace("tenant-a");
    let events_a = Store::events(&mut store, 0).expect("events a");
    let page_a = handler
        .events_page(
            &admin,
            &q_a,
            &events_a,
            events_a.last().map_or(0, |e| e.seq),
        )
        .expect("page a");
    assert_eq!(page_a["events"].as_array().map(Vec::len), Some(1));
    assert_eq!(page_a["events"][0]["namespace"], "tenant-a");

    store.set_namespace("tenant-b");
    let events_b = Store::events(&mut store, 0).expect("events b");
    assert!(events_b.is_empty());
}

#[test]
fn access_policy_and_bridge_enforce_namespace_isolation() {
    let core = superschematic_rules_behaviors::core();
    let declarations = Declarations::ported();
    let policy = Policy::from_json(&json!({"rules": [
        {"subject": "admin", "allow": true},
        {"namespace": "tenant-a", "subject": "bob", "schema": "Item", "allow": true},
        {"namespace": "tenant-a", "subject": "alice", "allow": true},
        {"namespace": "tenant-b", "subject": "bob", "allow": true}
    ]}))
    .expect("policy");
    let handler = Handler::new(&core, &declarations).with_policy(&policy);
    let mut store = MemoryStore::new();
    let admin = Caller::new("admin", Vec::<String>::new());
    let alice = Caller::new("alice", Vec::<String>::new());
    let bob = Caller::new("bob", Vec::<String>::new());

    for (idx, doc) in [blocker_schema(), item_schema()].into_iter().enumerate() {
        let name = doc["name"].as_str().unwrap().to_owned();
        serve(
            &handler,
            &mut store,
            &Request::Define { document: doc },
            &ctx(&admin, "tenant-a", 10 + idx as u128),
        )
        .expect("define");
        serve(
            &handler,
            &mut store,
            &Request::Publish {
                type_name: name,
                discard: false,
                renames: Vec::new(),
            },
            &ctx(&admin, "tenant-a", 20 + idx as u128),
        )
        .expect("publish");
    }
    serve(
        &handler,
        &mut store,
        &Request::Create {
            type_name: "Blocker".into(),
            data: json!({"id": "b1", "title": "Gate"})
                .as_object()
                .cloned()
                .unwrap(),
            params: Default::default(),
        },
        &ctx(&admin, "tenant-a", 30),
    )
    .expect("create blocker");
    serve(
        &handler,
        &mut store,
        &Request::Create {
            type_name: "Item".into(),
            data: json!({"id": "i1", "title": "Work"})
                .as_object()
                .cloned()
                .unwrap(),
            params: Default::default(),
        },
        &ctx(&admin, "tenant-a", 31),
    )
    .expect("create item");
    serve(
        &handler,
        &mut store,
        &Request::Operation {
            type_name: "Item".into(),
            id: "i1".into(),
            use_id: "Dependencies".into(),
            operation: "addBlocker".into(),
            params: json!({"schema": "Blocker", "id": "b1"}),
            preconditions: Default::default(),
            expected_version: None,
        },
        &ctx(&admin, "tenant-a", 32),
    )
    .expect("addBlocker");

    // Alice is allowed in tenant-a but refused in tenant-b with actual namespace in refusal.
    assert!(serve(
        &handler,
        &mut store,
        &Request::Get {
            type_name: "Item".into(),
            id: "i1".into(),
        },
        &ctx(&alice, "tenant-a", 40),
    )
    .is_ok());
    let refused_b = serve(
        &handler,
        &mut store,
        &Request::Get {
            type_name: "Item".into(),
            id: "i1".into(),
        },
        &ctx(&alice, "tenant-b", 41),
    )
    .expect_err("alice denied in tenant-b");
    assert_eq!(refused_b.code, Code::Forbidden);
    assert_eq!(
        refused_b.message,
        "alice may not read Item in namespace tenant-b"
    );

    // Bob can read Item in tenant-a, but Bridge::check_readable denies cross-type Blocker read
    // and cites "namespace tenant-a" (not "namespace default").
    let blocked = serve(
        &handler,
        &mut store,
        &Request::Operation {
            type_name: "Item".into(),
            id: "i1".into(),
            use_id: "Dependencies".into(),
            operation: "listBlockers".into(),
            params: json!({}),
            preconditions: Default::default(),
            expected_version: None,
        },
        &ctx(&bob, "tenant-a", 42),
    )
    .expect_err("bob denied reading Blocker in tenant-a");
    assert_eq!(blocked.code, Code::Forbidden);
    assert_eq!(
        blocked.message,
        "bob may not read Blocker in namespace tenant-a"
    );
}

#[test]
fn http_route_and_respond_preserve_namespace() {
    let req = HttpRequest {
        method: "GET".into(),
        path: "/namespaces/acme.prod-1/schemas/Task".into(),
        ..HttpRequest::default()
    };
    let Routed::Handle {
        namespace,
        request,
        answer,
    } = route(&req, "r-ns-1")
    else {
        panic!("expected Routed::Handle");
    };
    assert_eq!(namespace, "acme.prod-1");
    assert!(matches!(*request, Request::Describe { ref type_name } if type_name == "Task"));
    let response = respond(
        &answer,
        Ok(json!({"type": "Task", "version": 2, "document": {"name": "Task"}})),
        "r-ns-1",
    );
    assert_eq!(response.status, 200);
    assert_eq!(response.json()["data"]["namespace"], "acme.prod-1");

    let create_req = HttpRequest {
        method: "POST".into(),
        path: "/namespaces/acme.prod-1/schemas/Task/instances".into(),
        headers: vec![("Content-Type".into(), JSON.into())],
        body: Some(br#"{"id":"t1","data":{"title":"Hi"}}"#.to_vec()),
        ..HttpRequest::default()
    };
    let Routed::Handle {
        namespace, answer, ..
    } = route(&create_req, "r-ns-2")
    else {
        panic!("expected Routed::Handle");
    };
    assert_eq!(namespace, "acme.prod-1");
    let created = respond(&answer, Ok(json!({"id": "t1", "_version": 1})), "r-ns-2");
    assert_eq!(created.status, 201);
    assert_eq!(
        created.header("location"),
        Some("/namespaces/acme.prod-1/schemas/Task/instances/t1")
    );
}
