//! Evidence through the actual Workflow transition and the core's host loop.

mod support;
mod tables;

use serde_json::{json, Value};
use superschematic_rules::{
    Action, Answer, Caller, Command, FieldSpec, LockKey, Outcome, ReadRequest, Refusal, Source,
    TypeSpec, UseSpec,
};
use superschematic_rules_behaviors::core;
use support::{caller, changed, define, object, refused, result};
use tables::{Host, Tables};

fn config() -> Value {
    json!({"schemas": ["Source"], "gatedStates": ["published"], "reviewPermission": "docs.review"})
}

fn decision(config: Value) -> TypeSpec {
    TypeSpec::new("Decision")
        .with(UseSpec::on_type("Evidence", config))
        .with(UseSpec::on_field(
            "status",
            "Workflow",
            json!({
                "states": ["draft", "published"],
                "transitions": [{"from": "draft", "to": "published"}]
            }),
        ))
}

fn reviewer() -> Caller {
    caller("reviewer", &["docs.review"])
}

fn setup() -> Host {
    let source = TypeSpec::new("Source")
        .with_field(FieldSpec::new("title", "string"))
        .with(UseSpec::on_type("Evidence", None));
    let mut host = Host::new(core(), [decision(config()), source]);
    changed(host.create("Source", &reviewer(), 1, "s", json!({"title": "Draft"})));
    changed(host.create("Decision", &reviewer(), 2, "d", json!({})));
    host
}

fn pin(host: &Host, id: &str) -> Value {
    json!({
        "schema": "Source", "id": id,
        "origin": host.owned("Source", id, "Evidence", "origin"),
        "version": host.row("Source", id).version
    })
}

fn review(host: &mut Host, operation: &str, params: Value) -> Outcome {
    host.invoke(
        "Decision",
        &reviewer(),
        3,
        "d",
        "Evidence",
        operation,
        params,
    )
}

fn publish(host: &mut Host) -> Outcome {
    host.invoke(
        "Decision",
        &caller("publisher", &[]),
        5,
        "d",
        "status",
        "transition",
        json!({"to": "published"}),
    )
}

fn needs_review(outcome: Outcome) -> Value {
    let error = refused(outcome);
    assert_eq!(error["details"]["vetoCode"], "review_required");
    assert!(error["details"].get("vetoDetails").is_none());
    error
}

#[test]
fn a_new_version_requires_a_new_review_and_keeps_the_previous_one() {
    let mut host = setup();
    let first = pin(&host, "s");
    needs_review(publish(&mut host));
    needs_review(review(&mut host, "revalidate", first.clone()));
    assert_eq!(
        result(review(&mut host, "cite", first.clone())),
        json!({"review": 1})
    );
    needs_review(review(&mut host, "cite", first.clone()));
    assert_eq!(
        result(review(&mut host, "listStale", json!({}))),
        json!({"items": [], "needsReview": false})
    );
    changed(host.update("Source", &reviewer(), 4, "s", json!({"title": "Edited"})));
    let second = pin(&host, "s");
    assert_eq!(second["version"], 2);
    assert_eq!(second["origin"], first["origin"]);
    let version = host.row("Decision", "d").version;
    needs_review(publish(&mut host));
    needs_review(review(&mut host, "revalidate", first));
    assert_eq!(host.row("Decision", "d").version, version);
    assert_eq!(
        result(review(&mut host, "listStale", json!({}))),
        json!({"items": [second], "needsReview": true})
    );
    assert_eq!(
        result(review(&mut host, "revalidate", second)),
        json!({"review": 2})
    );
    let history = host.tables.table("Decision", "d", "Evidence", "reviews");
    assert_eq!(history.len(), 2);
    assert_eq!(history[0].value("sourceVersion"), Some(&json!(1)));
    assert_eq!(history[1].value("sourceVersion"), Some(&json!(2)));
    assert_eq!(history[1].value("reviewedBy"), Some(&json!("reviewer")));
    changed(publish(&mut host));
    assert_eq!(host.owned("Decision", "d", "status", "status"), "published");
}

#[test]
fn reusing_an_id_and_version_cannot_revive_an_old_review() {
    let mut host = setup();
    let original = pin(&host, "s");
    changed(review(&mut host, "cite", original.clone()));
    changed(host.delete("Source", &reviewer(), 4, "s"));
    let missing = needs_review(publish(&mut host));
    assert_eq!(
        result(review(&mut host, "listStale", json!({}))),
        json!({"needsReview": true, "items": []})
    );
    changed(host.create("Source", &reviewer(), 5, "s", json!({})));
    let replacement = pin(&host, "s");
    assert_eq!(original["version"], replacement["version"]);
    assert_ne!(original["origin"], replacement["origin"]);
    assert_eq!(needs_review(publish(&mut host)), missing);
    needs_review(review(&mut host, "revalidate", original));
    changed(review(&mut host, "revalidate", replacement));
    changed(publish(&mut host));
}

#[test]
fn scopes_sources_and_requires_review_permission() {
    let mut host = setup();
    let source = pin(&host, "s");
    for op in ["cite", "revalidate", "listStale"] {
        let params = if op == "listStale" {
            json!({})
        } else {
            source.clone()
        };
        assert_eq!(
            refused(host.invoke(
                "Decision",
                &caller("reader", &[]),
                3,
                "d",
                "Evidence",
                op,
                params
            ))["code"],
            "forbidden"
        );
    }
    let mut other = source.clone();
    other["schema"] = json!("Unlisted");
    needs_review(review(&mut host, "cite", other));
    host.tables
        .specs
        .insert("Source".into(), TypeSpec::new("Source"));
    needs_review(review(&mut host, "cite", source));
    assert!(host
        .tables
        .table("Decision", "d", "Evidence", "reviews")
        .is_empty());
}

#[test]
fn rejects_incomplete_or_unreachable_gates() {
    for invalid in [
        json!({"schemas": ["Source"]}),
        json!({"schemas": [], "gatedStates": ["published"], "reviewPermission": "review"}),
        json!({"schemas": ["Decision"], "gatedStates": ["published"], "reviewPermission": "review"}),
        json!({"schemas": ["Source"], "gatedStates": ["draft"], "reviewPermission": "review"}),
        json!({"schemas": ["Source"], "gatedStates": ["other"], "reviewPermission": "review"}),
    ] {
        assert!(define(&core(), &decision(invalid)).is_err());
    }
    assert!(define(
        &core(),
        &TypeSpec::new("Missing").with(UseSpec::on_type("Evidence", config()))
    )
    .is_err());
}

// A concurrent edit commits just before the source lock is granted, or
// the host denies its caller-scoped read. A caller read before that lock
// would have cached a stale version and let the transition through.
struct Observer<'a> {
    tables: &'a mut Tables,
    locks: Vec<String>,
    edit: bool,
    hidden: bool,
}

impl Source for Observer<'_> {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        if let ReadRequest::Row {
            type_name,
            key,
            as_caller: true,
            ..
        } = request
        {
            assert!(self.locks.contains(&format!("Evidence/{type_name}/{key}")));
            if self.hidden {
                return Ok(Answer::Row(None));
            }
        }
        self.tables.answer(request)
    }

    fn lock(&mut self, key: &LockKey) -> Result<(), Refusal> {
        self.locks.push(key.as_str().to_owned());
        if self.edit && key.as_str() == "Evidence/Source/s" {
            self.tables
                .rows
                .get_mut(&("Source".into(), "s".into()))
                .unwrap()
                .version += 1;
        }
        Ok(())
    }
}

#[test]
fn a_concurrent_edit_and_a_hidden_source_give_the_same_generic_veto() {
    let mut host = setup();
    changed(host.create("Source", &reviewer(), 2, "a", json!({})));
    for id in ["s", "a"] {
        let params = pin(&host, id);
        changed(review(&mut host, "cite", params));
    }
    let source = host.spec("Source");
    let decision = host.spec("Decision");
    let mut observer = Observer {
        tables: &mut host.tables,
        locks: Vec::new(),
        edit: false,
        hidden: false,
    };
    let run = |watch: &mut Observer, spec: &TypeSpec, action| {
        watch.locks.clear();
        host.core.drive(
            spec,
            &Command::new(reviewer(), 5, action).with_request("preview"),
            watch,
        )
    };
    for action in [
        Action::Update {
            key: "s".into(),
            patch: object(json!({"title": "edit"})),
            list_ops: Default::default(),
        },
        Action::Delete { key: "s".into() },
    ] {
        changed(run(&mut observer, &source, action));
        assert_eq!(observer.locks, ["Evidence/Source/s"]);
    }
    let publish = Action::Operation {
        key: "d".into(),
        use_id: "status".into(),
        operation: "transition".into(),
        params: json!({"to":"published"}),
    };
    observer.hidden = true;
    let hidden = needs_review(run(&mut observer, &decision, publish.clone()));
    assert!(!hidden.to_string().contains("Source"));
    let list = Action::Operation {
        key: "d".into(),
        use_id: "Evidence".into(),
        operation: "listStale".into(),
        params: json!({}),
    };
    assert_eq!(
        result(run(&mut observer, &decision, list)),
        json!({"needsReview": true, "items": []})
    );
    observer.hidden = false;
    observer.edit = true;
    assert_eq!(needs_review(run(&mut observer, &decision, publish)), hidden);
    assert_eq!(observer.locks, ["Evidence/Source/a", "Evidence/Source/s"]);
}

#[test]
fn named_states_gate_their_actual_category_and_refuse_a_misleading_to() {
    let mut decision =
        decision(config()).with_field(FieldSpec::relation("stageId", "string", "stage", "Stage"));
    decision.uses[1].config = Some(json!({
        "states": ["draft", "editing", "published"],
        "transitions": [{"from": "draft", "to": "editing"}, {"from": "editing", "to": "published"}],
        "named": {"field": "stage", "category": "category"}
    }));
    let stage = TypeSpec::new("Stage").with_field(FieldSpec::new("category", "string"));
    let mut host = Host::new(core(), [decision, stage]);
    for (id, category) in [("pending", "editing"), ("public", "published")] {
        changed(host.create("Stage", &reviewer(), 1, id, json!({"category": category})));
    }
    changed(host.create("Decision", &reviewer(), 2, "d", json!({})));
    let mut transition = |params| {
        host.invoke(
            "Decision",
            &reviewer(),
            3,
            "d",
            "status",
            "transition",
            params,
        )
    };
    changed(transition(json!({"state": "pending"})));
    needs_review(transition(json!({"state": "public"})));
    // Evidence is listed first. Workflow's own parameter check and settle
    // still run before either guard, so bad input stays a caller error.
    for invalid in [
        json!({}),
        json!({"state": 17}),
        json!({"state": "missing"}),
        json!({"state": "public", "to": "editing"}),
    ] {
        let bad = refused(transition(invalid));
        assert_eq!(bad["code"], "invalid_argument");
        assert_eq!(bad["class"], "OperationParamsError");
        assert_eq!(bad["details"]["use"], "status");
    }
    assert_eq!(host.owned("Decision", "d", "status", "status"), "editing");
}

#[test]
fn a_review_needs_a_subject_and_accepts_integral_json_versions() {
    let mut host = setup();
    let mut first = pin(&host, "s");
    first["version"] = json!(1.0);
    let denied = host.invoke(
        "Decision",
        &caller("", &["docs.review"]),
        3,
        "d",
        "Evidence",
        "cite",
        first.clone(),
    );
    assert_eq!(refused(denied)["code"], "forbidden");
    assert_eq!(
        result(review(&mut host, "cite", first)),
        json!({"review":1})
    );
    changed(publish(&mut host));
}
