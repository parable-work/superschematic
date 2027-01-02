//! `Cx::update_on` through the core's public API, with toy behaviors
//! (#818): a use's update of the own fields of another type's row and of
//! its own, which that row's validation, guards and after-change hooks meet
//! as a caller's update; the write held to the version the row was read at;
//! a patch that changes nothing; a guard's veto, a validation's refusal and
//! a field anchor's field, each undone; two updates run as one
//! (`Cx::together`, #1253), a refusal of the second undoing the first; a row
//! that is not there; and the defects of a patch that is no object and of a
//! read-only operation.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};

use superschematic_rules::{
    merge_patch, Action, Answer, Behavior, Caller, Change, ChangeSet, Code, Command, ConfigError,
    ConfigTarget, Core, Cx, Declaration, GuardRequest, Hook, Outcome, ReadRequest, Refusal, Row,
    RowRef, RowWrite, Source, TypeSpec, UseSpec, ValidationIssue, ValidationRequest, Veto, View,
};

const NOW: i64 = 1_000_000;

// ---- the toy behaviors ----

// Mover: writes the own fields of a row, its own or another, through
// update_on. `move` passes a refusal on, `tryMove` goes on past one and
// answers its code, and `peek`, which does not write, tries all the same.
// `tryBoth` makes `first`, a patch of its own row, and the other as one, and
// goes on past a refusal as `tryMove` does; with no `together` it makes them
// one by one.
struct Mover;

impl Behavior for Mover {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Mover")
            .field("moves")
            .operation("move", true)
            .operation("tryMove", true)
            .operation("tryBoth", true)
            .operation("peek", false)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        let text = |key: &str| params.get(key).and_then(Value::as_str).map(str::to_owned);
        let type_name = text("type").unwrap_or_else(|| cx.type_name().to_owned());
        let key = text("key").unwrap_or_else(|| cx.key().unwrap_or_default().to_owned());
        let patch = params.get("patch").cloned().unwrap_or(Value::Null);
        let both = || {
            if let Some(first) = params.get("first") {
                cx.set("moves", 1)?;
                cx.update_on(cx.type_name(), cx.key().unwrap_or_default(), first)?;
            }
            cx.update_on(&type_name, &key, &patch)
        };
        let done = if params.get("together") == Some(&Value::Bool(true)) {
            cx.together(both)
        } else {
            both()
        };
        match done {
            Ok(changed) => Ok(json!({ "changed": changed })),
            Err(stop) if name.starts_with("try") && stop.is_refusal() => {
                let code = stop.refusal().map(|refusal| refusal.code.as_str());
                Ok(json!({ "refused": code }))
            }
            Err(stop) => Err(stop),
        }
    }
}

// Lock: vetoes an update that names title while the row's locked is true,
// refuses a title left empty, and counts the updates it hears, keeping the
// title each found.
struct Lock;

impl Behavior for Lock {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Lock")
            .field("updates")
            .field("was")
            .veto("locked")
            .veto("not_a_callers")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn validate(
        &self,
        _view: &View<'_, ()>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let ValidationRequest::Update { after, .. } = request else {
            return Ok(Vec::new());
        };
        Ok(match after.get("title") {
            Some(Value::String(title)) if title.is_empty() => {
                vec![ValidationIssue::new("title", "required", "title is empty")]
            }
            _ => Vec::new(),
        })
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let GuardRequest::Update { patch, writer, .. } = request else {
            return Ok(None);
        };
        // An update_on is asked about as a caller's update, with no
        // precondition.
        if writer.is_some() || view.precondition().is_some() {
            return Ok(Some(
                Veto::new("asked as another's write").with_code("not_a_callers"),
            ));
        }
        let locked = view.own_field("locked") == Some(Value::Bool(true));
        Ok((locked && patch.contains_key("title"))
            .then(|| Veto::new("it is locked").with_code("locked")))
    }

    fn after_change(&self, cx: &Cx<'_, ()>, change: &Change<'_>) -> Hook<()> {
        let Change::Update { before, .. } = change else {
            return Ok(());
        };
        let updates = cx.get("updates").and_then(|n| n.as_i64()).unwrap_or(0);
        cx.set("updates", updates + 1)?;
        cx.set("was", before.get("title").cloned().unwrap_or(Value::Null))
    }
}

// Tag: a value on a field, which only its operations change.
struct Tag;

impl Behavior for Tag {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Tag").value("tag")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }
}

// ---- the host ----

// Rows and types in memory, and every read the core asked for, in order.
#[derive(Default)]
struct Memory {
    rows: BTreeMap<(String, String), Row>,
    specs: BTreeMap<String, TypeSpec>,
    log: Vec<String>,
}

impl Source for Memory {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::Row { type_name, key, .. } => {
                self.log.push(format!("row {type_name} {key}"));
                Ok(Answer::Row(
                    self.rows.get(&(type_name.clone(), key.clone())).cloned(),
                ))
            }
            ReadRequest::Spec { type_name } => {
                self.log.push(format!("spec {type_name}"));
                Ok(Answer::Spec(self.specs.get(type_name).cloned()))
            }
            other => Err(Refusal::internal(format!(
                "this host answers no read of this kind: {other:?}"
            ))),
        }
    }
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().unwrap_or_default()
}

fn row(own: Value, owned: Value, version: i64) -> Row {
    Row {
        own: object(own),
        owned: object(owned)
            .into_iter()
            .map(|(id, fields)| (id, object(fields)))
            .collect(),
        version,
    }
}

fn core() -> Core {
    Core::new().with(Mover).with(Lock).with(Tag)
}

// An order that moves notes, and a note: a title, a body, whether it is
// locked, Lock on the type and a Tag on its label.
fn order() -> TypeSpec {
    TypeSpec::new("Order")
        .with(UseSpec::on_type("Mover", json!({})))
        .with(UseSpec::on_type("Lock", json!({})))
}

fn fresh(locked: bool) -> Memory {
    let note = TypeSpec::new("Note")
        .with(UseSpec::on_type("Lock", json!({})))
        .with(UseSpec::on_field("label", "Tag", json!({})));
    let mut memory = Memory::default();
    memory.specs.insert(note.name.clone(), note);
    memory.rows.insert(
        ("Order".into(), "o1".into()),
        row(json!({"title": "Desk"}), json!({}), 3),
    );
    memory.rows.insert(
        ("Note".into(), "n1".into()),
        row(
            json!({"title": "Draft", "body": "hi", "locked": locked}),
            json!({}),
            5,
        ),
    );
    memory
}

fn call(operation: &str, params: Value) -> Command {
    Command::new(
        Caller::new("alice", Vec::<String>::new()),
        NOW,
        Action::Operation {
            key: "o1".into(),
            use_id: "Mover".into(),
            operation: operation.into(),
            params,
        },
    )
    .with_request("r1")
}

fn on_note(patch: Value) -> Value {
    json!({"type": "Note", "key": "n1", "patch": patch})
}

fn changed(outcome: Outcome) -> ChangeSet {
    match outcome {
        Outcome::Changed(changes) => *changes,
        Outcome::Refused(refusal) => panic!("refused: {}", refusal.error_json()),
    }
}

fn refused(outcome: Outcome) -> Refusal {
    match outcome {
        Outcome::Refused(refusal) => refusal,
        Outcome::Changed(changes) => panic!("changed: {changes:?}"),
    }
}

// ---- the tests ----

/// An update of another type's row reads its type and the row, writes the
/// patch held to the version the row was read at, and runs that row's
/// after-change hooks, which hear an update and the fields before it.
#[test]
fn an_update_on_another_types_row_runs_its_rules_and_writes_the_row() {
    let mut memory = fresh(false);
    let changes = changed(core().drive(
        &order(),
        &call("move", on_note(json!({"title": "Final", "body": null}))),
        &mut memory,
    ));
    assert_eq!(memory.log, ["row Order o1", "spec Note", "row Note n1"]);
    assert_eq!(changes.result, json!({"changed": true}));
    assert_eq!(changes.rows.len(), 2);
    assert_eq!(changes.rows[0].row(), RowRef::new("Order", Some("o1")));
    assert_eq!(
        changes.rows[1],
        RowWrite::Update {
            whole: Vec::new(),
            type_name: "Note".into(),
            key: "n1".into(),
            expected_version: 5,
            own: object(json!({"title": "Final", "body": null})),
            owned: [(
                "Lock".to_owned(),
                object(json!({"updates": 1, "was": "Draft"}))
            )]
            .into_iter()
            .collect(),
        }
    );
}

/// A patch that takes a member of an object away writes the object whole and
/// says so, since a host that merges what a write gives over what the row
/// holds would keep the member (#1360); [`RowWrite::patch_over`] is the
/// patch such a host writes.
#[test]
fn a_write_that_takes_a_member_away_gives_the_field_whole() {
    let mut memory = fresh(false);
    let size = json!({"w": 1, "of": {"a": 1, "b": 2}});
    let note = memory.rows.get_mut(&("Note".to_owned(), "n1".to_owned()));
    let note = note.expect("the note");
    note.own.insert("size".into(), size);
    let before = note.own.clone();
    let patch = json!({"title": "Final", "size": {"w": 2, "of": {"b": null}}});
    let changes = changed(core().drive(&order(), &call("move", on_note(patch)), &mut memory));
    let RowWrite::Update { own, whole, .. } = &changes.rows[1] else {
        panic!("{:?}", changes.rows)
    };
    let after = json!({"title": "Final", "size": {"w": 2, "of": {"a": 1}}});
    assert_eq!(own, &object(after.clone()));
    assert_eq!(whole, &["size"]);
    let merged = merge_patch(&before, &changes.rows[1].patch_over(&before));
    assert_eq!(
        [&merged["size"], &merged["title"]],
        [&after["size"], &after["title"]]
    );
}

/// An update of the row the hook runs on is one too: its own type's hooks
/// hear it, and the row's write carries the patch.
#[test]
fn an_update_on_the_hooks_own_row_is_an_update_of_it() {
    let mut memory = fresh(false);
    let changes = changed(core().drive(
        &order(),
        &call("move", json!({"patch": {"title": "Bench"}})),
        &mut memory,
    ));
    assert_eq!(memory.log, ["row Order o1"]);
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 3,
            own: object(json!({"title": "Bench"})),
            owned: [(
                "Lock".to_owned(),
                object(json!({"updates": 1, "was": "Desk"}))
            )]
            .into_iter()
            .collect(),
        }]
    );
}

/// A patch that leaves the fields as they are asks no guard, runs no hook
/// and writes nothing of the row.
#[test]
fn an_update_on_that_changes_nothing_writes_nothing() {
    let mut memory = fresh(true);
    let changes = changed(core().drive(
        &order(),
        &call("move", on_note(json!({"title": "Draft"}))),
        &mut memory,
    ));
    assert_eq!(changes.result, json!({"changed": false}));
    assert_eq!(changes.rows.len(), 1);
    assert_eq!(changes.rows[0].row(), RowRef::new("Order", Some("o1")));
}

/// A guard of the row's type vetoes the update as it vetoes a caller's, in
/// the row's name; a hook that goes on past it finds the row as it was.
#[test]
fn a_guard_of_the_rows_type_vetoes_an_update_on() {
    let mut memory = fresh(true);
    let refusal = refused(core().drive(
        &order(),
        &call("move", on_note(json!({"title": "Final"}))),
        &mut memory,
    ));
    assert_eq!(refusal.code, Code::Vetoed);
    assert_eq!(
        refusal.message,
        "behavior Lock vetoes update of Note n1: it is locked"
    );
    // A field the guard does not hold is written on the locked row.
    let body = changed(core().drive(
        &order(),
        &call("move", on_note(json!({"body": "new"}))),
        &mut memory,
    ));
    assert_eq!(body.rows.len(), 2);
    // A refused update leaves none of its effects.
    let tried = changed(core().drive(
        &order(),
        &call("tryMove", on_note(json!({"title": "Final"}))),
        &mut memory,
    ));
    assert_eq!(tried.result, json!({"refused": "vetoed"}));
    assert_eq!(tried.rows.len(), 1);
    assert_eq!(tried.rows[0].row(), RowRef::new("Order", Some("o1")));
}

/// Writes made together stand or fall as one (#1253): the second refused,
/// the first is undone with the use's own state, and the hook goes on; not
/// refused, both are written. Made one by one, the first stands.
#[test]
fn updates_made_together_are_undone_together() {
    let both = |together: bool| {
        call(
            "tryBoth",
            json!({
                "first": {"title": "Bench"}, "together": together,
                "type": "Note", "key": "n1", "patch": {"title": "Final"}
            }),
        )
    };
    let refused = json!({"refused": "vetoed"});
    let mut memory = fresh(true);
    let undone = changed(core().drive(&order(), &both(true), &mut memory));
    assert_eq!(undone.result, refused);
    assert_eq!(
        undone.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 3,
            own: Map::new(),
            owned: BTreeMap::new(),
        }]
    );
    let apart = changed(core().drive(&order(), &both(false), &mut memory));
    assert_eq!(apart.result, refused);
    assert_eq!(apart.rows.len(), 1);
    let RowWrite::Update { own, .. } = &apart.rows[0] else {
        panic!("{:?}", apart.rows)
    };
    assert_eq!(own, &object(json!({"title": "Bench"})));
    let mut memory = fresh(false);
    let written = changed(core().drive(&order(), &both(true), &mut memory));
    assert_eq!(written.result, json!({"changed": true}));
    assert_eq!(written.rows.len(), 2);
}

/// The row's validation refuses the fields the patch would leave, and a
/// field anchor's field is its behavior's, as in a caller's update.
#[test]
fn an_update_on_is_held_to_the_rows_validation() {
    let mut memory = fresh(false);
    let empty = refused(core().drive(
        &order(),
        &call("move", on_note(json!({"title": ""}))),
        &mut memory,
    ));
    assert_eq!(empty.code, Code::InvalidInstance);
    let issues = &empty.details.as_ref().expect("details")["issues"];
    assert_eq!(issues[0]["message"], json!("title is empty"));
    let anchored = refused(core().drive(
        &order(),
        &call("move", on_note(json!({"label": "red"}))),
        &mut memory,
    ));
    assert_eq!(anchored.code, Code::InvalidInstance);
    let issues = &anchored.details.as_ref().expect("details")["issues"];
    assert_eq!(
        issues[0]["message"],
        json!("label is behavior Tag's field: only its operations change it")
    );
}

/// A row the type has none of is not found, a patch that is no object is a
/// defect, and so is an update from an operation that does not write.
#[test]
fn an_update_on_refuses_what_it_cannot_write() {
    let mut memory = fresh(false);
    let missing = refused(core().drive(
        &order(),
        &call(
            "move",
            json!({"type": "Note", "key": "n9", "patch": {"title": "x"}}),
        ),
        &mut memory,
    ));
    assert_eq!(missing.code, Code::NotFound);
    assert_eq!(missing.message, "Note n9 does not exist");
    let no_object =
        refused(core().drive(&order(), &call("move", on_note(json!([1]))), &mut memory));
    assert_eq!(no_object.code, Code::BehaviorError);
    assert_eq!(
        no_object.message,
        "behavior Mover: update_on() takes a JSON merge patch of the row's own fields: a JSON object"
    );
    let read_only = refused(core().drive(
        &order(),
        &call("peek", on_note(json!({"title": "x"}))),
        &mut memory,
    ));
    assert_eq!(read_only.code, Code::BehaviorError);
    assert_eq!(
        read_only.message,
        "behavior Mover: update_on(Note n1): a read-only operation writes nothing"
    );
}
