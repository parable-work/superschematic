//! The access policy as data (D58's form, D117): the handler asks it
//! before define, publish and each instance request, and before a
//! behavior's operation, `write` or `read` as the operation's declaration
//! says, naming it; beside it the behaviors' own permissions still hold.

mod common;

use common::{object, Host};
use serde_json::{json, Map, Value};
use superschematic_rules::{Caller, Code, Core};
use superschematic_rules_handler::{
    serve, Context, Declarations, Handler, MemoryStore, Policy, Request,
};

struct Guarded {
    core: Core,
    declarations: Declarations,
    policy: Policy,
    store: MemoryStore,
    n: u64,
}

impl Guarded {
    fn new(policy: Value) -> Self {
        Guarded {
            core: superschematic_rules_behaviors::core(),
            declarations: Declarations::ported(),
            policy: Policy::from_json(&policy).expect("the policy reads"),
            store: MemoryStore::new(),
            n: 0,
        }
    }

    fn as_(
        &mut self,
        caller: &Caller,
        request: &Request,
    ) -> Result<Value, superschematic_rules::Refusal> {
        self.n += 1;
        let context = Context::new(
            caller.clone(),
            1_000_000,
            format!("r{}", self.n),
            u128::from(self.n) << 64 | 0x4000_8000_0000_0000,
        );
        let handler = Handler::new(&self.core, &self.declarations).with_policy(&self.policy);
        serve(&handler, &mut self.store, request, &context)
    }
}

fn task() -> Value {
    json!({"name": "Task",
    "fields": [{"name": "title", "typeRef": {"name": "string"}}],
    "behaviors": [
        {"name": "Workflow", "field": "status", "config": {"states": ["todo", "done"], "transitions": [{"from": "todo", "to": "done"}]}},
        {"name": "Dependencies", "config": {"schemas": ["Task"]}}
    ]})
}

fn operation(id: &str, use_id: &str, name: &str, params: Value) -> Request {
    Request::Operation {
        type_name: "Task".into(),
        id: id.into(),
        use_id: use_id.into(),
        operation: name.into(),
        params,
        preconditions: Map::new(),
        expected_version: None,
    }
}

#[test]
fn each_request_asks_the_policy_before_anything_is_read() {
    let mut host = Guarded::new(json!({"rules": [
        {"subject": "mallory", "allow": false},
        {"action": ["define", "publish"], "require": "schemas.{action}"},
        {"action": "write", "operation": "transition", "require": "{schema}.move"},
        {"action": "read", "allow": true},
        {"action": "write", "require": "{schema}.write"}
    ]}));
    let owner = Caller::new("owner", ["schemas", "Task.write", "Task.move"]);
    let reader = Caller::new("reader", Vec::<String>::new());
    let mover = Caller::new("mover", ["Task.move"]);
    let mallory = Caller::new("mallory", ["schemas", "Task"]);

    let refused = host
        .as_(&reader, &Request::Define { document: task() })
        .unwrap_err();
    assert_eq!(refused.code, Code::Forbidden);
    assert_eq!(
        refused.message,
        "reader may not define Task in namespace default"
    );
    host.as_(&owner, &Request::Define { document: task() })
        .expect("defined");
    let publish = Request::Publish {
        type_name: "Task".into(),
        discard: false,
        renames: Vec::new(),
    };
    assert_eq!(
        host.as_(&reader, &publish).unwrap_err().code,
        Code::Forbidden
    );
    host.as_(&owner, &publish).expect("published");

    let create = |id: &str| Request::Create {
        type_name: "Task".into(),
        data: object(json!({"id": id, "title": id})),
        params: Map::new(),
    };
    assert_eq!(
        host.as_(&reader, &create("t1")).unwrap_err().message,
        "reader may not write Task in namespace default"
    );
    host.as_(&owner, &create("t1")).expect("t1");
    host.as_(&owner, &create("t2")).expect("t2");
    // A read of a row that does not exist, and of a type that does not,
    // is refused alike to a caller who may not read it.
    for request in [
        Request::Get {
            type_name: "Task".into(),
            id: "missing".into(),
        },
        Request::Get {
            type_name: "Unknown".into(),
            id: "t1".into(),
        },
    ] {
        assert_eq!(
            host.as_(&mallory, &request).unwrap_err().code,
            Code::Forbidden
        );
    }
    assert_eq!(
        host.as_(
            &reader,
            &Request::Get {
                type_name: "Unknown".into(),
                id: "t1".into()
            }
        )
        .unwrap_err()
        .code,
        Code::NotFound
    );

    // An operation that writes asks write and names itself; one that only
    // reads asks read.
    let transition = operation("t1", "status", "transition", json!({"to": "done"}));
    assert_eq!(
        host.as_(&reader, &transition).unwrap_err().message,
        "reader may not call transition (write) on Task in namespace default"
    );
    let block = operation("t1", "Dependencies", "addBlocker", json!({"id": "t2"}));
    assert_eq!(
        host.as_(&mover, &block).unwrap_err().message,
        "mover may not call addBlocker (write) on Task in namespace default"
    );
    host.as_(&owner, &block).expect("blocked");
    let listed = host
        .as_(
            &reader,
            &operation("t1", "Dependencies", "listBlockers", json!({})),
        )
        .expect("a read anyone may make");
    assert_eq!(
        listed["items"].as_array().map(Vec::len),
        Some(1),
        "{listed}"
    );
    let moved = host.as_(&mover, &transition);
    // The policy admitted it; the behaviors' own rules still decide.
    assert_ne!(
        moved.as_ref().err().map(|refusal| refusal.code),
        Some(Code::Forbidden)
    );

    // The runner's requests ask nothing, and a caller needs a subject.
    let nobody = Caller::new("", Vec::<String>::new());
    assert_eq!(
        host.as_(&nobody, &create("t3")).unwrap_err().code,
        Code::InvalidArgument
    );
    let mut standing = Caller::standing_in("service:worker");
    standing.permissions.push("Task.write".into());
    assert_eq!(
        host.as_(&standing, &create("t3")).unwrap_err().code,
        Code::InvalidArgument
    );
}

#[test]
fn the_permission_shorthand_asks_for_the_types_action() {
    let mut host = Guarded::new(json!("permission"));
    let owner = Caller::new("owner", ["Task"]);
    host.as_(&owner, &Request::Define { document: task() })
        .expect("defined");
    host.as_(
        &owner,
        &Request::Publish {
            type_name: "Task".into(),
            discard: false,
            renames: Vec::new(),
        },
    )
    .expect("published");
    let reader = Caller::new("reader", ["Task.read"]);
    let list = Request::List {
        type_name: "Task".into(),
        filter: Value::Null,
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    };
    host.as_(&reader, &list).expect("listed");
    let describe = Request::Describe {
        type_name: "Task".into(),
    };
    host.as_(&reader, &describe).expect("described");
    let delete = Request::Delete {
        type_name: "Task".into(),
        id: "t1".into(),
        preconditions: Map::new(),
        expected_version: None,
    };
    assert_eq!(
        host.as_(&reader, &delete).unwrap_err().code,
        Code::Forbidden
    );
    // A handler with no policy allows every caller everything.
    let mut open = Host::new();
    open.publish(task());
}

struct NamespaceComments;

impl superschematic_rules::Behavior for NamespaceComments {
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
                let mut values = Map::new();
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
        params: &Value,
    ) -> superschematic_rules::Hook<Value> {
        let query = params
            .get("query")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let mut items = Vec::new();
        for (spec, used) in cx.uses()? {
            let page = cx.read_rows(&spec.name, &Map::new(), &[], None)?;
            for row in &page.rows {
                for msg in cx.sub_rows(&spec.name, &row.key, used.id(), "messages")? {
                    let body = msg
                        .values
                        .get("body")
                        .and_then(Value::as_str)
                        .unwrap_or_default();
                    if name == "searchMessages" && !body.contains(query) {
                        continue;
                    }
                    items.push(json!({
                        "schema": spec.name,
                        "instanceId": row.key,
                        "messageId": msg.key,
                        "body": body,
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

struct CustomNotes;

impl superschematic_rules::Behavior for CustomNotes {
    type Config = Value;

    fn declaration(&self) -> superschematic_rules::Declaration {
        superschematic_rules::Declaration::new("Notes")
            .operation("readNotes", false)
            .namespace_operation("searchAll", false)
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
        _cx: &superschematic_rules::Cx<'_, Value>,
        _name: &str,
        _params: &Value,
    ) -> superschematic_rules::Hook<Value> {
        Ok(json!({"items": []}))
    }

    fn namespace(
        &self,
        cx: &superschematic_rules::NamespaceCx<'_>,
        _name: &str,
        _params: &Value,
    ) -> superschematic_rules::Hook<Value> {
        let schemas: Vec<&str> = cx.composing()?.iter().map(|s| s.name.as_str()).collect();
        Ok(json!({"schemas": schemas}))
    }
}

fn comments_namespace_host(policy: Value) -> Guarded {
    let mut core = Core::new();
    core.push(NamespaceComments);
    core.push(CustomNotes);
    let comments_decl = json!({
        "name": "Comments",
        "tables": [{"name": "messages", "key": "id", "fields": [{"name": "body", "type": "string"}]}],
        "operations": [
            {"name": "post", "writes": true},
            {"name": "listMessages", "writes": false}
        ]
    })
    .to_string();
    let notes_decl = json!({
        "name": "Notes",
        "operations": [
            {"name": "readNotes", "writes": false}
        ]
    })
    .to_string();
    let declarations =
        Declarations::from_files([comments_decl.as_str(), notes_decl.as_str()]).expect("decl");
    Guarded {
        core,
        declarations,
        policy: Policy::from_json(&policy).expect("policy reads"),
        store: MemoryStore::new(),
        n: 0,
    }
}

fn seed_ticket_and_note(host: &mut Guarded, admin: &Caller) {
    for schema in ["Ticket", "Note"] {
        let doc = json!({
            "name": schema,
            "fields": [{"name": "title", "typeRef": {"name": "string"}}],
            "behaviors": [{"name": "Comments"}, {"name": "Notes"}]
        });
        host.as_(admin, &Request::Define { document: doc })
            .expect("define");
        host.as_(
            admin,
            &Request::Publish {
                type_name: schema.into(),
                discard: false,
                renames: Vec::new(),
            },
        )
        .expect("publish");
        let id = format!("{}1", schema.to_lowercase());
        host.as_(
            admin,
            &Request::Create {
                type_name: schema.into(),
                data: object(json!({"id": id, "title": format!("{schema} item")})),
                params: Map::new(),
            },
        )
        .expect("create");
        host.as_(
            admin,
            &Request::Operation {
                type_name: schema.into(),
                id,
                use_id: "Comments".into(),
                operation: "post".into(),
                params: json!({"id": "m1", "body": format!("hello from {schema}")}),
                preconditions: Map::new(),
                expected_version: None,
            },
        )
        .expect("post");
    }
}

fn schemas_in(value: &Value, key: &str) -> Vec<String> {
    value[key]
        .as_array()
        .expect("array")
        .iter()
        .filter_map(|item| item["schema"].as_str().map(str::to_owned))
        .collect()
}

#[test]
fn refusing_list_messages_hides_schema_from_comments_namespace_operations() {
    let policy = json!({"rules": [
        {"subject": "admin", "allow": true},
        {"subject": "admin", "behavior": true, "allow": true},
        {"behavior": "Comments", "allow": true},
        {"behavior": "Notes", "allow": true},
        {"action": "read", "schema": "Ticket", "operation": "listMessages", "allow": false},
        {"action": "read", "schema": "Ticket", "operation": "readNotes", "allow": false},
        {"action": "read", "allow": true}
    ]});
    let mut host = comments_namespace_host(policy);
    let admin = Caller::new("admin", Vec::<String>::new());
    let reader = Caller::new("reader", Vec::<String>::new());
    seed_ticket_and_note(&mut host, &admin);

    // Reader can still read Ticket rows themselves.
    let ticket = host
        .as_(
            &reader,
            &Request::Get {
                type_name: "Ticket".into(),
                id: "ticket1".into(),
            },
        )
        .expect("reader can read Ticket row");
    assert_eq!(ticket["title"], "Ticket item");

    // Direct listMessages on Ticket is refused, while Note is allowed.
    assert_eq!(
        host.as_(
            &reader,
            &Request::Operation {
                type_name: "Ticket".into(),
                id: "ticket1".into(),
                use_id: "Comments".into(),
                operation: "listMessages".into(),
                params: json!({}),
                preconditions: Map::new(),
                expected_version: None,
            },
        )
        .unwrap_err()
        .code,
        Code::Forbidden
    );
    assert_eq!(
        host.as_(
            &reader,
            &Request::Operation {
                type_name: "Note".into(),
                id: "note1".into(),
                use_id: "Comments".into(),
                operation: "listMessages".into(),
                params: json!({}),
                preconditions: Map::new(),
                expected_version: None,
            },
        )
        .expect("Note listMessages")["items"]
            .as_array()
            .map(Vec::len),
        Some(1)
    );

    // Ticket is hidden from inbox, searchMessages, and claimDeliveries; Note stays visible.
    let inbox = host
        .as_(
            &reader,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "inbox".into(),
                params: json!({}),
            },
        )
        .expect("inbox");
    assert_eq!(schemas_in(&inbox, "items"), vec!["Note"]);

    let search = host
        .as_(
            &reader,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "searchMessages".into(),
                params: json!({"query": "hello"}),
            },
        )
        .expect("searchMessages");
    assert_eq!(schemas_in(&search, "items"), vec!["Note"]);

    let claimed = host
        .as_(
            &reader,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "claimDeliveries".into(),
                params: json!({}),
            },
        )
        .expect("claimDeliveries");
    assert_eq!(schemas_in(&claimed, "claimed"), vec!["Note"]);

    // Generic non-Comments behavior also checks its declared per-schema read op (readNotes).
    let notes = host
        .as_(
            &reader,
            &Request::NamespaceOperation {
                behavior: "Notes".into(),
                operation: "searchAll".into(),
                params: json!({}),
            },
        )
        .expect("Notes.searchAll");
    assert_eq!(notes["schemas"], json!(["Note"]));

    // Admin with no refusal still sees both Note and Ticket.
    let admin_inbox = host
        .as_(
            &admin,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "inbox".into(),
                params: json!({}),
            },
        )
        .expect("admin inbox");
    assert_eq!(schemas_in(&admin_inbox, "items"), vec!["Note", "Ticket"]);
}

#[test]
fn allowing_read_without_list_messages_refusal_keeps_schema_visible_and_per_namespace_op_refusal_works(
) {
    let policy = json!({"rules": [
        {"subject": "admin", "allow": true},
        {"subject": "admin", "behavior": true, "allow": true},
        {"behavior": "Comments", "allow": true},
        {"action": "read", "schema": "Ticket", "behavior": "Comments", "operation": "searchMessages", "allow": false},
        {"action": "read", "allow": true}
    ]});
    let mut host = comments_namespace_host(policy);
    let admin = Caller::new("admin", Vec::<String>::new());
    let reader = Caller::new("reader", Vec::<String>::new());
    seed_ticket_and_note(&mut host, &admin);

    // No refusal on listMessages or inbox: both Note and Ticket appear in inbox.
    let inbox = host
        .as_(
            &reader,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "inbox".into(),
                params: json!({}),
            },
        )
        .expect("inbox");
    assert_eq!(schemas_in(&inbox, "items"), vec!["Note", "Ticket"]);

    // searchMessages is refused on Ticket: only Note appears in searchMessages.
    let search = host
        .as_(
            &reader,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "searchMessages".into(),
                params: json!({"query": "hello"}),
            },
        )
        .expect("searchMessages");
    assert_eq!(schemas_in(&search, "items"), vec!["Note"]);
}

#[test]
fn permission_policy_filters_namespace_operations_by_schema_read_permission() {
    let mut host = comments_namespace_host(json!("permission"));
    let admin = Caller::new("admin", ["Ticket", "Note", "Comments.claimDeliveries"]);
    seed_ticket_and_note(&mut host, &admin);

    let note_only = Caller::new("note-only", ["Note.read", "Comments.claimDeliveries"]);
    let inbox = host
        .as_(
            &note_only,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "inbox".into(),
                params: json!({}),
            },
        )
        .expect("inbox");
    assert_eq!(schemas_in(&inbox, "items"), vec!["Note"]);

    let claimed = host
        .as_(
            &note_only,
            &Request::NamespaceOperation {
                behavior: "Comments".into(),
                operation: "claimDeliveries".into(),
                params: json!({}),
            },
        )
        .expect("claimDeliveries");
    assert_eq!(schemas_in(&claimed, "claimed"), vec!["Note"]);
}

#[test]
fn blueprint_child_create_checks_write_access_on_child_type() {
    let mut host = Guarded::new(json!("permission"));
    let admin = Caller::new("admin", ["Run", "Step"]);
    let step_doc = json!({
        "name": "Step",
        "behaviors": [
            {"name": "Constants", "config": {"fields": ["stepKey"]}}
        ],
        "fields": [
            {"name": "stepKey", "typeRef": {"name": "string"}, "required": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true},
            {"name": "run", "typeRef": {"name": "Run"}, "relation": {"type": "Run"}}
        ]
    });
    let run_doc = json!({
        "name": "Run",
        "behaviors": [
            {"name": "Blueprint", "config": {
                "schema": "Step",
                "parentLink": "run",
                "keyField": "stepKey",
                "steps": {"s1": {"data": {"title": "First"}}}
            }}
        ],
        "fields": [
            {"name": "name", "typeRef": {"name": "string"}, "required": true}
        ]
    });
    for (name, doc) in [("Run", run_doc), ("Step", step_doc)] {
        host.as_(&admin, &Request::Define { document: doc })
            .expect("define");
        host.as_(
            &admin,
            &Request::Publish {
                type_name: name.into(),
                discard: false,
                renames: Vec::new(),
            },
        )
        .expect("publish");
    }

    // Caller may write Run (and read Step), but may NOT write Step.
    let run_only = Caller::new("run-only", ["Run.write", "Run.read", "Step.read"]);
    let refused = host
        .as_(
            &run_only,
            &Request::Create {
                type_name: "Run".into(),
                data: object(json!({"name": "Blocked"})),
                params: Map::new(),
            },
        )
        .unwrap_err();
    assert_eq!(refused.code, Code::Forbidden);
    assert_eq!(
        refused.message,
        "run-only may not write Step in namespace default"
    );
    let runs = host
        .as_(
            &admin,
            &Request::List {
                type_name: "Run".into(),
                filter: Value::Null,
                sort: Vec::new(),
                limit: None,
                cursor: None,
                deleted: false,
            },
        )
        .expect("list runs");
    assert_eq!(runs["items"].as_array().map(Vec::len), Some(0));

    // Caller with both Run.write and Step.write succeeds.
    let writer = Caller::new("writer", ["Run.write", "Step.write"]);
    let created = host
        .as_(
            &writer,
            &Request::Create {
                type_name: "Run".into(),
                data: object(json!({"name": "Allowed"})),
                params: Map::new(),
            },
        )
        .expect("allowed");
    assert_eq!(created["name"], "Allowed");
    let steps = host
        .as_(
            &admin,
            &Request::List {
                type_name: "Step".into(),
                filter: Value::Null,
                sort: Vec::new(),
                limit: None,
                cursor: None,
                deleted: false,
            },
        )
        .expect("list steps");
    assert_eq!(steps["items"].as_array().map(Vec::len), Some(1));
}

/// A filter through a relation reads the relation's target, so it asks the
/// policy about that type as a read of it does.
#[test]
fn a_filter_through_a_relation_asks_about_the_type_it_reaches() {
    let mut host = Guarded::new(json!("permission"));
    let all = Caller::new("all", ["Folder", "Page"]);
    let folder =
        json!({"name": "Folder", "fields": [{"name": "name", "typeRef": {"name": "string"}}]});
    let page = json!({"name": "Page", "fields": [
        {"name": "title", "typeRef": {"name": "string"}},
        {"name": "folder", "typeRef": {"name": "Folder"}, "relation": {"type": "Folder"}}
    ]});
    for document in [folder, page] {
        let type_name = document["name"].as_str().expect("a name").to_owned();
        host.as_(&all, &Request::Define { document })
            .expect("defined");
        let publish = Request::Publish {
            type_name,
            discard: false,
            renames: Vec::new(),
        };
        host.as_(&all, &publish).expect("published");
    }
    let through = json!({"anyOf": [{"title": {"eq": "x"}}, {"folder": {"name": {"eq": "Plans"}}}]});
    for request in [
        json!({"kind": "list", "type": "Page", "filter": through}),
        json!({"kind": "aggregate", "type": "Page", "filter": through, "measures": [{"name": "n", "op": "count"}]}),
    ] {
        let request: Request = serde_json::from_value(request).expect("a request");
        let one = Caller::new("one", ["Page.read"]);
        let refused = host.as_(&one, &request).expect_err("Folder is not its");
        assert_eq!(refused.code, Code::Forbidden);
        assert!(
            refused.message.contains("one may not read Folder"),
            "{refused:?}"
        );
        let both = Caller::new("both", ["Page.read", "Folder.read"]);
        host.as_(&both, &request).expect("both types are its");
    }
}
