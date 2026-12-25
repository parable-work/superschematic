//! Concurrent-safe list deltas (`list_ops`) on `Action::Update` (#814):
//! disjoint add/remove with order-preserving deduplication, `max` ceiling,
//! conflict with `patch`, validation/guard/after-change hooks, preconditions,
//! and idempotent no-op suppression.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};

use superschematic_rules::{
    Action, Answer, Answers, Behavior, Caller, Change, ChangeSet, Code, Command, ConfigError,
    ConfigTarget, Core, Cx, Declaration, GuardRequest, Hook, ListOp, Outcome, ReadRequest, Refusal,
    Row, RowWrite, SchemaIssue, Step, TypeSpec, UseSpec, ValidationIssue, ValidationRequest, Veto,
    View,
};

const NOW: i64 = 1_000_000;

struct Toy {
    veto_all: bool,
    veto_tag: Option<String>,
    forbid_title: Option<String>,
    require_token: Option<i64>,
}

struct ToyBehavior;

impl Behavior for ToyBehavior {
    type Config = Toy;

    fn declaration(&self) -> Declaration {
        Declaration::new("Toy")
            .value("state")
            .event("update")
            .veto("locked")
            .veto("bad_tag")
            .veto("stale_token")
            .preconditions()
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Toy, ConfigError> {
        Ok(Toy {
            veto_all: raw.get("vetoAll").and_then(Value::as_bool).unwrap_or(false),
            veto_tag: raw
                .get("vetoTag")
                .and_then(Value::as_str)
                .map(str::to_owned),
            forbid_title: raw
                .get("forbidTitle")
                .and_then(Value::as_str)
                .map(str::to_owned),
            require_token: raw.get("requireToken").and_then(Value::as_i64),
        })
    }

    fn check_precondition(&self, _config: &Toy, entry: &Value) -> Vec<SchemaIssue> {
        let Some(obj) = entry.as_object() else {
            return vec![SchemaIssue::new("", "must be object")];
        };
        match obj.get("token") {
            Some(v) if v.is_i64() => Vec::new(),
            _ => vec![SchemaIssue::new("/token", "must be integer")],
        }
    }

    fn validate(
        &self,
        view: &View<'_, Toy>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let mut issues = Vec::new();
        if let ValidationRequest::Update { after, .. } = request {
            if let Some(bad) = &view.config().forbid_title {
                if after.get("title").and_then(Value::as_str) == Some(bad.as_str()) {
                    issues.push(ValidationIssue::new("title", "forbidden", "bad title"));
                }
            }
            if let Some(tags) = after.get("tags").and_then(Value::as_array) {
                if tags.iter().any(|t| t.as_str() == Some("invalid")) {
                    issues.push(ValidationIssue::new("tags", "forbidden", "invalid tag"));
                }
            }
        }
        Ok(issues)
    }

    fn guard(&self, view: &View<'_, Toy>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        if let Some(want) = view.config().require_token {
            let got = view
                .precondition()
                .and_then(|p| p.get("token"))
                .and_then(Value::as_i64);
            if got != Some(want) {
                return Ok(Some(Veto::new("stale token").with_code("stale_token")));
            }
        }
        if view.config().veto_all {
            return Ok(Some(Veto::new("row is locked").with_code("locked")));
        }
        if let GuardRequest::Update { after, .. } = request {
            if let Some(bad) = &view.config().veto_tag {
                if after
                    .get("tags")
                    .and_then(Value::as_array)
                    .is_some_and(|tags| tags.iter().any(|t| t.as_str() == Some(bad.as_str())))
                {
                    return Ok(Some(
                        Veto::new(format!("tag {bad} is vetoed")).with_code("bad_tag"),
                    ));
                }
            }
        }
        Ok(None)
    }

    fn after_change(&self, cx: &Cx<'_, Toy>, change: &Change<'_>) -> Hook<()> {
        if let Change::Update { patch, before } = change {
            cx.emit(
                "update",
                json!({
                    "patch": Value::Object((*patch).clone()),
                    "before": Value::Object((*before).clone()),
                    "after": Value::Object(cx.own()),
                }),
            )?;
        }
        Ok(())
    }
}

fn object(value: Value) -> Map<String, Value> {
    match value {
        Value::Object(map) => map,
        other => panic!("expected object, got {other}"),
    }
}

fn drive(core: &Core, spec: &TypeSpec, command: &Command, row: Option<Row>) -> Outcome {
    let mut answers = Answers::new();
    for _ in 0..16 {
        match core.run(spec, command, &answers) {
            Step::Read(requests) => {
                for request in requests {
                    match &request {
                        ReadRequest::Row { key, .. } if key == "o1" => {
                            answers.answer(request, Answer::Row(row.clone()));
                        }
                        ReadRequest::Row { .. } => {
                            answers.answer(request, Answer::Row(None));
                        }
                        other => panic!("unexpected read: {other:?}"),
                    }
                }
            }
            Step::Lock(keys) => {
                for key in keys {
                    answers.hold(key);
                }
            }
            Step::Done(outcome) => return outcome,
        }
    }
    panic!("run did not settle");
}

fn changed(outcome: Outcome) -> ChangeSet {
    match outcome {
        Outcome::Changed(changes) => *changes,
        Outcome::Refused(refusal) => panic!("expected change, got refusal: {refusal:?}"),
    }
}

fn refused(outcome: Outcome) -> Refusal {
    match outcome {
        Outcome::Refused(refusal) => refusal,
        Outcome::Changed(changes) => panic!("expected refusal, got change: {changes:?}"),
    }
}

fn row_with(own: Value, version: i64) -> Row {
    Row {
        own: object(own),
        owned: BTreeMap::new(),
        version,
    }
}

fn update_cmd(
    key: &str,
    patch: Value,
    list_ops: BTreeMap<String, ListOp>,
    preconditions: Value,
) -> Command {
    Command::new(
        Caller::new("alice", ["write"]),
        NOW,
        Action::Update {
            key: key.to_owned(),
            patch: object(patch),
            list_ops,
        },
    )
    .with_preconditions(object(preconditions))
}

fn core() -> Core {
    Core::new().with(ToyBehavior)
}

fn spec(config: Value) -> TypeSpec {
    TypeSpec::new("Order").with(UseSpec::on_type("Toy", config))
}

#[test]
fn add_and_remove_resolve_against_live_row_preserving_order_and_deduplicating() {
    let core = core();
    let spec = spec(json!({}));

    // Absent field starts as empty list.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["a".into(), "b".into(), "a".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"title": "Desk"}), 3)),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 3,
            own: object(json!({"tags": ["a", "b"]})),
            owned: BTreeMap::new(),
        }]
    );
    assert_eq!(cs.events.len(), 1);
    assert_eq!(cs.events[0].payload["patch"], json!({"tags": ["a", "b"]}));
    assert_eq!(
        cs.events[0].payload["after"],
        json!({"title": "Desk", "tags": ["a", "b"]})
    );

    // Null field also starts as empty list.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["x".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"title": "Desk", "tags": null}), 4)),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 4,
            own: object(json!({"tags": ["x"]})),
            owned: BTreeMap::new(),
        }]
    );

    // Disjoint remove & add: add wins when same id is in both, existing order preserved,
    // duplicates in add ignored, already-present ids not appended again.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["b".into(), "d".into(), "d".into(), "a".into()],
            remove: vec!["a".into(), "c".into()],
            max: None,
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": ["a", "b", "c"]}), 5)),
    ));
    // "a" is in both add and remove -> add wins, stays in place; "c" removed; "b" already present; "d" appended once.
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 5,
            own: object(json!({"tags": ["a", "b", "d"]})),
            owned: BTreeMap::new(),
        }]
    );
}

#[test]
fn max_ceiling_enforces_limit_but_allows_idempotent_noop_and_removals() {
    let core = core();
    let spec = spec(json!({}));

    // Adding beyond max is refused with 422 InvalidInstance and exact message.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["c".into()],
            remove: Vec::new(),
            max: Some(2),
        },
    );
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": ["a", "b"]}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));
    assert_eq!(r.message, "tags holds at most 2 entries");

    // Adding an id ALREADY in the list when at max is an idempotent no-op, NOT an error.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["a".into()],
            remove: Vec::new(),
            max: Some(2),
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": ["a", "b"]}), 1)),
    ));
    assert!(cs.rows.is_empty());
    assert!(cs.events.is_empty());

    // Removing from an already-oversized list is allowed even if still over max.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: Vec::new(),
            remove: vec!["d".into()],
            max: Some(2),
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": ["a", "b", "c", "d"]}), 1)),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 1,
            own: object(json!({"tags": ["a", "b", "c"]})),
            owned: BTreeMap::new(),
        }]
    );

    // Removing one and adding one keeps len <= max and succeeds.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["c".into()],
            remove: vec!["a".into()],
            max: Some(2),
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": ["a", "b"]}), 1)),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 1,
            own: object(json!({"tags": ["b", "c"]})),
            owned: BTreeMap::new(),
        }]
    );

    // max: Some(0) refuses adding a new entry.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["a".into()],
            remove: Vec::new(),
            max: Some(0),
        },
    );
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": []}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));
    assert_eq!(r.message, "tags holds at most 0 entries");
}

#[test]
fn idempotent_noop_skips_write_and_after_change_but_still_runs_guards_and_preconditions() {
    let core = core();

    // No-op on absent field with remove -> empty ChangeSet, no after_change event.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: Vec::new(),
            remove: vec!["missing".into()],
            max: None,
        },
    );
    let cs = changed(drive(
        &core,
        &spec(json!({})),
        &update_cmd("o1", json!({}), ops.clone(), json!({})),
        Some(row_with(json!({"title": "Desk"}), 7)),
    ));
    assert!(cs.rows.is_empty());
    assert!(cs.events.is_empty());

    // Guard veto still refuses an idempotent no-op.
    let r = refused(drive(
        &core,
        &spec(json!({"vetoAll": true})),
        &update_cmd("o1", json!({}), ops.clone(), json!({})),
        Some(row_with(json!({"title": "Desk"}), 7)),
    ));
    assert_eq!((r.code, r.status), (Code::Vetoed, 409));

    // Preconditions are still checked and enforced by guards on a no-op.
    let r = refused(drive(
        &core,
        &spec(json!({"requireToken": 5})),
        &update_cmd("o1", json!({}), ops.clone(), json!({"Toy": {"token": 4}})),
        Some(row_with(json!({"title": "Desk"}), 7)),
    ));
    assert_eq!((r.code, r.status), (Code::Vetoed, 409));

    let cs = changed(drive(
        &core,
        &spec(json!({"requireToken": 5})),
        &update_cmd("o1", json!({}), ops.clone(), json!({"Toy": {"token": 5}})),
        Some(row_with(json!({"title": "Desk"}), 7)),
    ));
    assert!(cs.rows.is_empty());
    assert!(cs.events.is_empty());

    // Missing row is still 404 even for a no-op list_op.
    let r = refused(drive(
        &core,
        &spec(json!({})),
        &update_cmd("missing", json!({}), ops, json!({})),
        None,
    ));
    assert_eq!((r.code, r.status), (Code::NotFound, 404));
}

#[test]
fn combined_patch_and_list_ops_and_multi_field_list_ops() {
    let core = core();
    let spec = spec(json!({}));

    // Disjoint patch + changing list_op + unchanged list_op -> only patch and changed list appear in RowWrite::Update.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["a".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    ops.insert(
        "watchers".into(),
        ListOp {
            add: vec!["u2".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({"title": "Oak"}), ops, json!({})),
        Some(row_with(
            json!({"title": "Desk", "tags": ["a"], "watchers": ["u1"]}),
            2,
        )),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 2,
            own: object(json!({"title": "Oak", "watchers": ["u1", "u2"]})),
            owned: BTreeMap::new(),
        }]
    );
    assert_eq!(cs.events.len(), 1);

    // Non-empty patch with all-noop list_ops still writes the patch.
    let mut noop = BTreeMap::new();
    noop.insert(
        "tags".into(),
        ListOp {
            add: vec!["a".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({"title": "Pine"}), noop, json!({})),
        Some(row_with(json!({"title": "Desk", "tags": ["a"]}), 2)),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 2,
            own: object(json!({"title": "Pine"})),
            owned: BTreeMap::new(),
        }]
    );
}

#[test]
fn conflicts_invalid_values_anchored_fields_and_hooks_refuse_appropriately() {
    let core = core();
    let spec = spec(json!({"vetoTag": "banned", "forbidTitle": "bad"}));

    // Same field in both patch and list_ops -> 422 InvalidInstance.
    let mut ops = BTreeMap::new();
    ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["a".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({"tags": ["x"]}), ops.clone(), json!({})),
        Some(row_with(json!({"tags": []}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));

    // Existing non-array value -> 422 InvalidInstance.
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops.clone(), json!({})),
        Some(row_with(json!({"tags": "not-an-array"}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));

    // Existing array containing non-string -> 422 InvalidInstance.
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), ops, json!({})),
        Some(row_with(json!({"tags": ["ok", 42]}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));

    // Validation sees the resolved list value and refuses invalid tags.
    let mut invalid_ops = BTreeMap::new();
    invalid_ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["invalid".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), invalid_ops, json!({})),
        Some(row_with(json!({"tags": ["ok"]}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));

    // Guard sees the resolved list value and can veto it.
    let mut veto_ops = BTreeMap::new();
    veto_ops.insert(
        "tags".into(),
        ListOp {
            add: vec!["banned".into()],
            remove: Vec::new(),
            max: None,
        },
    );
    let r = refused(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), veto_ops, json!({})),
        Some(row_with(json!({"tags": ["ok"]}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::Vetoed, 409));

    // Field-anchored behavior field targeted by list_ops (even as a no-op) is refused as owned.
    let anchored_spec = TypeSpec::new("Order").with(UseSpec::on_field("state", "Toy", json!({})));
    let mut anchored_ops = BTreeMap::new();
    anchored_ops.insert(
        "state".into(),
        ListOp {
            add: Vec::new(),
            remove: vec!["x".into()],
            max: None,
        },
    );
    let r = refused(drive(
        &core,
        &anchored_spec,
        &update_cmd("o1", json!({}), anchored_ops, json!({})),
        Some(row_with(json!({"title": "Desk"}), 1)),
    ));
    assert_eq!((r.code, r.status), (Code::InvalidInstance, 422));
    assert!(r.message.contains("state is behavior Toy's field"));
}

#[test]
fn empty_list_ops_keeps_existing_empty_patch_update_behavior() {
    let core = core();
    let spec = spec(json!({}));

    let cs = changed(drive(
        &core,
        &spec,
        &update_cmd("o1", json!({}), BTreeMap::new(), json!({})),
        Some(row_with(json!({"title": "Desk"}), 2)),
    ));
    assert_eq!(
        cs.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 2,
            own: Map::new(),
            owned: BTreeMap::new(),
        }]
    );
    assert_eq!(cs.events.len(), 1);
}
