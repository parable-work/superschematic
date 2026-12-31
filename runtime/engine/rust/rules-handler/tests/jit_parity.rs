#![cfg(all(feature = "jit", not(target_arch = "wasm32")))]

use serde_json::{json, Map, Value};
use superschematic_rules::Caller;
use superschematic_rules_handler::{serve, Context, Declarations, Handler, MemoryStore, Request};

fn obj(v: Value) -> Map<String, Value> {
    v.as_object().cloned().expect("JSON object")
}

#[test]
fn handler_with_jit_matches_interpreter_across_crud_and_list_filters() {
    let core = superschematic_rules_behaviors::core();
    let declarations = Declarations::ported();
    let plain = Handler::new(&core, &declarations);
    let jit = Handler::new(&core, &declarations).with_jit();

    let mut plain_store = MemoryStore::new();
    let mut jit_store = MemoryStore::new();

    let order_doc = json!({
        "name": "Order",
        "enums": {"Tone": {"name": "Tone", "values": [{"name": "Calm", "serializedAs": "calm"}, {"name": "Loud", "serializedAs": "loud"}]}},
        "behaviors": [
            {
                "name": "Workflow",
                "field": "status",
                "config": {
                    "states": ["draft", "paid", "shipped"],
                    "transitions": [
                        {"from": "draft", "to": "paid"},
                        {"from": "paid", "to": "shipped"}
                    ]
                }
            }
        ],
        "fields": [
            {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 40},
            {"name": "amount", "typeRef": {"name": "Generic.Int64"}, "validateMin": 0},
            {"name": "score", "typeRef": {"name": "number"}},
            {"name": "vip", "typeRef": {"name": "boolean"}, "default": false},
            {"name": "dueAt", "typeRef": {"name": "Temporal.DateTime"}},
            {"name": "tone", "typeRef": {"name": "Tone"}, "validateIn": ["calm"]}
        ]
    });

    let requests = [
        Request::Define {
            document: order_doc,
        },
        Request::Publish {
            type_name: "Order".into(),
            discard: false,
            renames: Vec::new(),
        },
        Request::Create {
            type_name: "Order".into(),
            data: obj(
                json!({"id": "o1", "title": "Matcha Tin", "amount": 50, "score": 9.5, "vip": true, "dueAt": "2026-04-01T10:00:00Z"}),
            ),
            params: Map::new(),
        },
        Request::Create {
            type_name: "Order".into(),
            data: obj(
                json!({"id": "o2", "title": "Sencha Pack", "amount": 15, "score": 4.0, "dueAt": "2026-02-01T10:00:00Z"}),
            ),
            params: Map::new(),
        },
        Request::Create {
            type_name: "Order".into(),
            data: obj(
                json!({"id": "o3", "title": "Gyokuro Reserve", "amount": 120, "score": 10.0, "vip": true}),
            ),
            params: Map::new(),
        },
        // Invalid create: must refuse identically with exact validation issues
        Request::Create {
            type_name: "Order".into(),
            data: obj(json!({"amount": -5, "status": "paid", "unknown": 1, "tone": "loud"})),
            params: Map::new(),
        },
        // Transition o1 draft -> paid
        Request::Operation {
            type_name: "Order".into(),
            id: "o1".into(),
            use_id: "status".into(),
            operation: "transition".into(),
            params: json!({"to": "paid"}),
            preconditions: Map::new(),
            expected_version: None,
        },
        // Update o2 amount
        Request::Update {
            type_name: "Order".into(),
            id: "o2".into(),
            patch: obj(json!({"amount": 35})),
            preconditions: Map::new(),
            expected_version: None,
        },
        // Invalid patch clearing required title
        Request::Update {
            type_name: "Order".into(),
            id: "o2".into(),
            patch: obj(json!({"title": null})),
            preconditions: Map::new(),
            expected_version: None,
        },
        // List filters exercising Cranelift JIT predicates
        Request::List {
            type_name: "Order".into(),
            filter: json!({"amount": {"gte": 35}, "vip": {"eq": true}}),
            sort: Vec::new(),
            limit: None,
            cursor: None,
            deleted: false,
        },
        Request::List {
            type_name: "Order".into(),
            filter: json!({"anyOf": [{"status": {"eq": "paid"}}, {"amount": {"in": [35, 120]}}]}),
            sort: Vec::new(),
            limit: None,
            cursor: None,
            deleted: false,
        },
        Request::List {
            type_name: "Order".into(),
            filter: json!({"dueAt": {"isNull": true}}),
            sort: Vec::new(),
            limit: None,
            cursor: None,
            deleted: false,
        },
        Request::List {
            type_name: "Order".into(),
            filter: json!({"title": {"ilike": "matcha"}}),
            sort: Vec::new(),
            limit: None,
            cursor: None,
            deleted: false,
        },
        Request::List {
            type_name: "Order".into(),
            filter: json!({"amount": {"ne": 35}}),
            sort: Vec::new(),
            limit: None,
            cursor: None,
            deleted: false,
        },
    ];

    for (idx, req) in requests.iter().enumerate() {
        let ctx = Context::new(
            Caller::new("alice", ["orders"]),
            1_700_000_000_000 + (idx as i64) * 1_000,
            format!("req-{idx}"),
            100 + idx as u128,
        );
        let want = serve(&plain, &mut plain_store, req, &ctx);
        let got = serve(&jit, &mut jit_store, req, &ctx);
        assert_eq!(
            got, want,
            "JIT vs interpreter mismatch on request #{idx}: {req:?}"
        );
    }

    let cache = jit.jit_cache().expect("JIT cache attached");
    assert_eq!(cache.compiled_models(), 1, "Order model compiled once");
    assert_eq!(
        cache.compiled_filters(),
        5,
        "all 5 list filters compiled via Cranelift"
    );
}
