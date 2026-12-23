//! Workflow's named states (#817), through the core's public API over the
//! shared host in memory: an Issue whose status is a Workflow bound to a
//! table of TeamStates, each a named state of one team whose category is
//! one of the Workflow's states. One case per row of the issue's decision
//! table: a transition to a named state moves the status to its category
//! and sets the relation in the same command; a move between two named
//! states of one category sets the relation alone and leaves the status
//! and when it was entered as they are; a transition that names to alone
//! takes the category's first named state by order, or none; an update
//! that names the relation is vetoed, and a create may name it; and a named
//! state of another team is refused.

#[path = "support/soft.rs"]
mod soft;
mod support;

use serde_json::{json, Value};
use soft::Soft;
use superschematic_rules::{FieldSpec, Row, TypeSpec, UseSpec};
use superschematic_rules_behaviors::core;
use support::*;

const LATER: i64 = START + 60_000;

// The issue's states: backlog, todo, in_progress, done, canceled; starting
// work needs issues.start.
fn issue_flow() -> Value {
    json!({
        "states": ["backlog", "todo", "in_progress", "done", "canceled"],
        "transitions": [
            {"from": "backlog", "to": "todo"},
            {"from": "todo", "to": "in_progress", "permission": "issues.start"},
            {"from": "in_progress", "to": "todo"},
            {"from": "in_progress", "to": "done"},
            {"from": "todo", "to": "canceled"},
            {"from": "backlog", "to": "canceled"}
        ],
        "named": {"field": "state", "category": "category", "within": "team", "order": "position"}
    })
}

fn team_state() -> TypeSpec {
    TypeSpec::new("TeamState")
        .with_field(FieldSpec::new("name", "string"))
        .with_field(FieldSpec::new("category", "string"))
        .with_field(FieldSpec::new("position", "Generic.Int64"))
        .with_field(FieldSpec::relation("teamId", "string", "team", "Team"))
}

fn issue(config: Value) -> TypeSpec {
    TypeSpec::new("Issue")
        .with(UseSpec::on_field("status", "Workflow", config))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::relation("teamId", "string", "team", "Team"))
        .with_field(FieldSpec::relation(
            "stateId",
            "string",
            "state",
            "TeamState",
        ))
}

// host keeps team t1's named states (one of backlog, two of todo, two of
// in_progress, one of done) and team t2's one of in_progress.
fn host_with(config: Value) -> Host {
    let mut host = Host::new(core(), issue(config));
    host.memory
        .specs
        .insert("TeamState".to_owned(), team_state());
    for (key, team, category, position) in [
        ("todo-later", "t1", "todo", 2),
        ("todo-first", "t1", "todo", 1),
        ("doing", "t1", "in_progress", 1),
        ("review", "t1", "in_progress", 2),
        ("shipped", "t1", "done", 1),
        ("t2-doing", "t2", "in_progress", 1),
        ("triage", "t1", "backlog", 1),
    ] {
        host.memory.others.insert(
            ("TeamState".to_owned(), key.to_owned()),
            Row {
                own: object(json!({
                    "name": key,
                    "teamId": team,
                    "category": category,
                    "position": position
                })),
                owned: Default::default(),
                version: 1,
            },
        );
    }
    host
}

fn host() -> Host {
    host_with(issue_flow())
}

fn starter() -> superschematic_rules::Caller {
    caller("alice", &["issues.start"])
}

fn transition(host: &mut Host, now: i64, params: Value) -> superschematic_rules::Outcome {
    host.invoke_at(&starter(), now, "i1", "status", "transition", params)
}

fn status(host: &Host) -> (Value, Value, Value) {
    let row = host.row("i1");
    (
        row.owned("status", "status")
            .cloned()
            .unwrap_or(Value::Null),
        row.owned("status", "enteredAt")
            .cloned()
            .unwrap_or(Value::Null),
        row.own.get("stateId").cloned().unwrap_or(Value::Null),
    )
}

fn created(host: &mut Host) {
    changed(host.create(
        &caller("alice", &[]),
        "i1",
        json!({"title": "Fix it", "teamId": "t1"}),
    ));
}

#[test]
fn a_transition_to_a_named_state_moves_to_its_category_and_sets_the_relation() {
    let mut host = host();
    created(&mut host);
    assert_eq!(status(&host), (json!("backlog"), json!(START), Value::Null));
    let moved = result(transition(&mut host, LATER, json!({"state": "todo-later"})));
    assert_eq!(
        moved,
        json!({"from": "backlog", "to": "todo", "state": "todo-later"})
    );
    assert_eq!(
        status(&host),
        (json!("todo"), json!(LATER), json!("todo-later"))
    );
    // The move meets every guard a move meets: in_progress needs
    // issues.start, which bob lacks.
    let refusal = refused(host.invoke_at(
        &caller("bob", &[]),
        LATER,
        "i1",
        "status",
        "transition",
        json!({"state": "doing"}),
    ));
    assert_eq!(refusal["code"], json!("forbidden"), "{refusal}");
    assert_eq!(
        status(&host),
        (json!("todo"), json!(LATER), json!("todo-later"))
    );
    // A to beside state is the state's category.
    let moved = result(transition(
        &mut host,
        LATER + 1,
        json!({"state": "doing", "to": "in_progress"}),
    ));
    assert_eq!(
        moved,
        json!({"from": "todo", "to": "in_progress", "state": "doing"})
    );
}

#[test]
fn a_move_between_two_named_states_of_one_category_sets_the_relation_alone() {
    let mut host = host();
    created(&mut host);
    changed(transition(&mut host, START, json!({"to": "todo"})));
    changed(transition(&mut host, LATER, json!({"state": "doing"})));
    assert_eq!(
        status(&host),
        (json!("in_progress"), json!(LATER), json!("doing"))
    );
    // bob holds no issues.start: the move is no transition, so it asks
    // for none, and status and enteredAt stay as they are.
    let moved = result(host.invoke_at(
        &caller("bob", &[]),
        LATER + 5_000,
        "i1",
        "status",
        "transition",
        json!({"state": "review"}),
    ));
    assert_eq!(
        moved,
        json!({"from": "in_progress", "to": "in_progress", "state": "review"})
    );
    assert_eq!(
        status(&host),
        (json!("in_progress"), json!(LATER), json!("review"))
    );
    // The named state the row is in already is already_in_state.
    let (code, details) = veto_of(transition(&mut host, LATER, json!({"state": "review"})));
    assert_eq!(code, "already_in_state");
    assert_eq!(
        details,
        json!({"from": "in_progress", "to": "in_progress", "state": "review"})
    );
}

#[test]
fn repeat_unchanged_answers_a_move_to_the_named_state_the_row_is_in() {
    let mut flow = issue_flow();
    flow["repeat"] = json!("unchanged");
    let mut host = host_with(flow);
    created(&mut host);
    changed(transition(&mut host, START, json!({"state": "todo-first"})));
    let answer = result(transition(&mut host, LATER, json!({"state": "todo-first"})));
    assert_eq!(
        answer,
        json!({"from": "todo", "to": "todo", "unchanged": true, "state": "todo-first"})
    );
    // Another named state of the category is a move of the relation.
    let moved = result(transition(&mut host, LATER, json!({"state": "todo-later"})));
    assert_eq!(
        moved,
        json!({"from": "todo", "to": "todo", "state": "todo-later"})
    );
    assert_eq!(
        status(&host),
        (json!("todo"), json!(START), json!("todo-later"))
    );
}

#[test]
fn a_transition_to_a_state_alone_takes_its_first_named_state_by_order_or_none() {
    let mut host = host();
    created(&mut host);
    // todo-first's position is 1, todo-later's 2.
    let moved = result(transition(&mut host, LATER, json!({"to": "todo"})));
    assert_eq!(
        moved,
        json!({"from": "backlog", "to": "todo", "state": "todo-first"})
    );
    assert_eq!(
        status(&host),
        (json!("todo"), json!(LATER), json!("todo-first"))
    );
    // t1 has no named state of canceled: the relation is cleared.
    let moved = result(transition(&mut host, LATER, json!({"to": "canceled"})));
    assert_eq!(
        moved,
        json!({"from": "todo", "to": "canceled", "state": null})
    );
    assert_eq!(
        status(&host),
        (json!("canceled"), json!(LATER), Value::Null)
    );
}

#[test]
fn without_order_the_first_named_state_is_by_key() {
    let mut flow = issue_flow();
    flow["named"] = json!({"field": "state", "category": "category", "within": "team"});
    let mut host = host_with(flow);
    created(&mut host);
    let moved = result(transition(&mut host, LATER, json!({"to": "todo"})));
    assert_eq!(moved["state"], json!("todo-first"));
}

#[test]
fn an_update_that_names_the_relation_is_vetoed_and_one_that_does_not_is_not() {
    let mut host = host();
    created(&mut host);
    let (code, _) =
        veto_of(host.update(&caller("alice", &[]), "i1", json!({"stateId": "shipped"})));
    assert_eq!(code, "named_state_owned");
    let refusal = refused(host.update(&caller("alice", &[]), "i1", json!({"stateId": null})));
    assert_eq!(refusal["details"]["vetoCode"], json!("named_state_owned"));
    assert_eq!(
        refusal["details"]["reason"],
        json!("Issue i1's state is Issue.status's named state: only transition sets it")
    );
    changed(host.update(&caller("alice", &[]), "i1", json!({"title": "Fix it now"})));
    assert_eq!(host.row("i1").own["title"], json!("Fix it now"));
    assert_eq!(status(&host).2, Value::Null);
}

#[test]
fn a_create_may_name_a_named_state_of_the_initial_category_alone() {
    let mut host = host();
    // A create that names no named state starts in the initial state, with
    // none.
    changed(host.create(
        &caller("alice", &["issues.start"]),
        "i0",
        json!({"title": "Plain", "teamId": "t1"}),
    ));
    assert_eq!(
        host.row("i0").owned("status", "status"),
        Some(&json!("backlog"))
    );
    assert_eq!(host.row("i0").own.get("stateId"), None);
    // One of the initial state's category is where the row starts.
    changed(host.create(
        &caller("alice", &[]),
        "i1",
        json!({"title": "Sort it", "teamId": "t1", "stateId": "triage"}),
    ));
    assert_eq!(
        status(&host),
        (json!("backlog"), json!(START), json!("triage"))
    );
    // One of another category is refused, even where a transition from the
    // initial state leads to it and the caller holds every permission: no
    // create moves a row past a transition.
    for (key, state, category) in [
        ("i2", "todo-later", "todo"),
        ("i3", "review", "in_progress"),
    ] {
        let (code, details) = veto_of(host.create(
            &caller("alice", &["issues.start"]),
            key,
            json!({"title": "Fix it", "teamId": "t1", "stateId": state}),
        ));
        assert_eq!(code, "named_state_not_initial");
        assert_eq!(
            details,
            json!({"state": state, "category": category, "initial": "backlog"})
        );
        assert!(!host.memory.rows.contains_key(key), "{key} was written");
    }
    let refusal = refused(host.create(
        &caller("alice", &[]),
        "i2",
        json!({"title": "Fix it", "teamId": "t1", "stateId": "todo-later"}),
    ));
    assert_eq!(
        refusal["details"]["reason"],
        json!("TeamState todo-later is a named state of todo, and Issue i2's status starts in backlog: create it in a named state of backlog, then make the transition")
    );
    // A key no named state has is invalid.
    let refusal = refused(host.create(
        &caller("alice", &[]),
        "i4",
        json!({"title": "Fix it", "teamId": "t1", "stateId": "lost"}),
    ));
    assert_eq!(refusal["code"], json!("invalid_instance"), "{refusal}");
}

#[test]
fn a_named_state_of_another_parent_is_refused() {
    let mut host = host();
    created(&mut host);
    changed(transition(&mut host, START, json!({"to": "todo"})));
    let (code, details) = veto_of(transition(&mut host, LATER, json!({"state": "t2-doing"})));
    assert_eq!(code, "named_state_foreign");
    assert_eq!(details, json!({"state": "t2-doing", "team": "t1"}));
    assert_eq!(
        status(&host),
        (json!("todo"), json!(START), json!("todo-first"))
    );
    // Nor may a create start in one.
    let (code, _) = veto_of(host.create(
        &caller("alice", &[]),
        "i2",
        json!({"title": "Fix it", "teamId": "t1", "stateId": "t2-doing"}),
    ));
    assert_eq!(code, "named_state_foreign");
}

#[test]
fn a_state_param_is_held_to_the_named_states() {
    let mut host = host();
    created(&mut host);
    let invalid = |outcome| {
        let refusal = refused(outcome);
        assert_eq!(refusal["code"], json!("invalid_argument"), "{refusal}");
        refusal["message"].as_str().unwrap_or_default().to_owned()
    };
    let message = invalid(transition(&mut host, LATER, json!({"state": "lost"})));
    assert!(message.contains("\"lost\" is no TeamState"), "{message}");
    let message = invalid(transition(
        &mut host,
        LATER,
        json!({"state": "doing", "to": "todo"}),
    ));
    assert!(
        message.contains("\"todo\" is not the category of TeamState doing, which is in_progress"),
        "{message}"
    );
    // A config with no named takes no state.
    let mut plain = issue_flow();
    plain
        .as_object_mut()
        .expect("an object")
        .shift_remove("named");
    let mut host = host_with(plain);
    created(&mut host);
    let message = invalid(transition(&mut host, LATER, json!({"state": "doing"})));
    assert!(message.contains("the config binds none"), "{message}");
}

#[test]
fn named_is_held_to_the_types_relations_at_define() {
    let mut flow = issue_flow();
    flow["named"]["field"] = json!("title");
    let reason = rule(&core(), &issue(flow), "Workflow");
    assert!(
        reason.contains("named.field names \"title\", which is not a to-one relation of Issue (its relations: team, state)"),
        "{reason}"
    );
    let mut flow = issue_flow();
    flow["named"]["within"] = json!("project");
    let reason = rule(&core(), &issue(flow), "Workflow");
    assert!(
        reason.contains("named.within names \"project\""),
        "{reason}"
    );
    let mut flow = issue_flow();
    flow["named"]["within"] = json!("state");
    let reason = rule(&core(), &issue(flow), "Workflow");
    assert!(
        reason.contains("a named state's parent is another relation"),
        "{reason}"
    );
    let mut flow = issue_flow();
    flow["named"] = json!({"field": "state"});
    let issues = shape(&core(), &issue(flow));
    assert!(
        issues
            .iter()
            .any(|issue| issue.contains("must have required property 'category'")),
        "{issues:?}"
    );
    define(&core(), &issue(issue_flow())).expect("a named config defines");
}

/// Only transition sets a row's named state: a restore's patch does not
/// (#1360), and a restore without one leaves the row where it was.
#[test]
fn a_restores_patch_does_not_set_the_named_state() {
    let mut host = Soft::new(core(), [team_state(), issue(issue_flow())]);
    let state = |category: &str| json!({"name": category, "teamId": "t1", "category": category, "position": 1});
    for category in ["backlog", "todo"] {
        host.create("TeamState", &starter(), 1, category, state(category))
            .unwrap();
    }
    host.create(
        "Issue",
        &starter(),
        1,
        "i1",
        json!({"title": "Fix it", "teamId": "t1"}),
    )
    .unwrap();
    host.call(
        "Issue",
        &starter(),
        2,
        "i1",
        "status.transition",
        json!({"to": "todo"}),
    )
    .unwrap();
    host.delete("Issue", &starter(), 3, "i1").unwrap();
    let (code, _) =
        soft::vetoed(host.restore("Issue", &starter(), 4, "i1", json!({"stateId": "backlog"})));
    assert_eq!(code, "named_state_owned");
    host.restore("Issue", &starter(), 4, "i1", json!({}))
        .unwrap();
    assert_eq!(host.row("Issue", "i1").own["stateId"], "todo");
    assert_eq!(host.owned("Issue", "i1", "status", "enteredAt"), 2);
}
