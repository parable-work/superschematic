//! Reactions on the pure core (D103), through the core's public API over a
//! source in memory that keeps rows of several types and their specs, as a
//! table's adapter keeps them: each when kind firing and not (enters by an
//! insert, an update and a new entry; changes from absent, to and from, a
//! delete, and one that acts only while the field still holds; allTerminal
//! with and without outcomes, over more than one page, with none linked
//! and from a row that is gone; anyTerminal by an entry and by a link moved
//! here; both over a state the linking type's Workflow names in finished,
//! which a row leaves and enters again, D113), a relation to a type keyed by
//! a number, each then that leaves its target as it is, a move the worker
//! may not make refusing the change, the config's checks in the core's
//! words, the cycle check, what it listens to, and the config held to the
//! declaration file's configSchema; and a then that sets fields (#818): on
//! the row itself and through a link, each value (a literal, null, a field
//! of the row the rule heard, the linking row for a terminal rule), a set
//! left where the rule no longer holds, a guard's veto leaving the target
//! and the rule's other effects standing, the target's own rules hearing
//! the write, the defects of a field a type lacks, the define checks, and
//! the circles of sets and moves; a then that sets and moves as one step,
//! all or nothing, the fields first and so judged in the state the row
//! leaves (#1253); and each and next: the
//! unfinished rows of
//! another type that point at the row set to the next row by a field within
//! a scope, null at the end and ties by key, a guard's veto leaving one
//! row, 200 rows a command and a deadline due at once going on from the
//! last key, a deadline whose rule no longer holds doing nothing, and a
//! next on the row itself.

#[path = "support/soft.rs"]
mod soft;

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};
use soft::Soft;
use superschematic_rules::{
    key_of, merge_patch, Action, Answer, Behavior, Caller, ChangeSet, Code, Command, ConfigError,
    ConfigTarget, Core, Declaration, FieldSpec, GuardRequest, Hook, KeyedRow, LinkedRows, Listen,
    Outcome, ReadRequest, Refusal, Row, RowChange, RowWrite, Source, SubRow, TypeSpec, UseSpec,
    ValidationIssue, ValidationRequest, Veto, View, WriteKind, LINKED_PAGE,
};
use superschematic_rules_behaviors::{core, Reactions, ReactionsConfig};

const NOW: i64 = 1_000_000;

// ---- the host ----

// Memory answers the core's reads from rows of any type and their specs,
// and applies a change set's row writes as an adapter does.
#[derive(Default)]
struct Memory {
    rows: BTreeMap<(String, String), Row>,
    specs: BTreeMap<String, TypeSpec>,
    // The sub-table rows of each row, by its type and key.
    sub_rows: BTreeMap<(String, String), Vec<SubRow>>,
}

impl Source for Memory {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::Row { type_name, key, .. } => Ok(Answer::Row(
                self.rows.get(&(type_name.clone(), key.clone())).cloned(),
            )),
            ReadRequest::Spec { type_name } => Ok(Answer::Spec(self.specs.get(type_name).cloned())),
            ReadRequest::HasRows { type_name } => Ok(Answer::HasRows(
                self.rows.keys().any(|(name, _)| name == type_name),
            )),
            ReadRequest::SubRows { type_name, key, .. } => Ok(Answer::SubRows(
                self.sub_rows
                    .get(&(type_name.clone(), key.clone()))
                    .cloned()
                    .unwrap_or_default(),
            )),
            ReadRequest::Linked {
                type_name,
                field,
                key,
                after,
                limit,
                ..
            } => {
                let mut rows: Vec<KeyedRow> = self
                    .rows
                    .iter()
                    .filter(|((name, row_key), row)| {
                        name == type_name
                            && row.own.get(field).and_then(key_of).as_deref() == Some(key.as_str())
                            && after.as_ref().is_none_or(|after| row_key > after)
                    })
                    .map(|((_, row_key), row)| KeyedRow::new(row_key.clone(), row.clone()))
                    .collect();
                let more = rows.len() > *limit;
                rows.truncate(*limit);
                Ok(Answer::Linked(LinkedRows { rows, more }))
            }
            ReadRequest::Rows {
                type_name,
                equal,
                after,
                limit,
                ..
            } => {
                let mut rows: Vec<KeyedRow> = self
                    .rows
                    .iter()
                    .filter(|((name, row_key), row)| {
                        name == type_name
                            && equal.iter().all(|(field, value)| {
                                row.own.get(field).unwrap_or(&Value::Null) == value
                            })
                            && after.as_ref().is_none_or(|after| row_key > after)
                    })
                    .map(|((_, row_key), row)| KeyedRow::new(row_key.clone(), row.clone()))
                    .collect();
                let more = rows.len() > *limit;
                rows.truncate(*limit);
                Ok(Answer::Linked(LinkedRows { rows, more }))
            }
            other => Err(Refusal::internal(format!(
                "this host answers no read of this kind: {other:?}"
            ))),
        }
    }
}

impl Memory {
    fn apply(&mut self, changes: &ChangeSet) {
        for write in &changes.rows {
            let at = (
                write.type_name().to_owned(),
                write.key().expect("a keyed row").to_owned(),
            );
            match write {
                RowWrite::Update {
                    expected_version,
                    owned,
                    ..
                } => {
                    let row = self.rows.get_mut(&at).expect("the row");
                    assert_eq!(row.version, *expected_version, "the version read");
                    row.own = merge_patch(&row.own, &write.patch_over(&row.own));
                    for (use_id, fields) in owned {
                        let held = row.owned.entry(use_id.clone()).or_default();
                        for (field, value) in fields {
                            held.insert(field.clone(), value.clone());
                        }
                    }
                    row.version += 1;
                }
                RowWrite::Gone { .. } => {}
                other => panic!("a write this host does not take: {other:?}"),
            }
        }
    }
}

struct Host {
    core: Core,
    memory: Memory,
}

impl Host {
    fn new(specs: impl IntoIterator<Item = TypeSpec>) -> Self {
        let mut memory = Memory::default();
        for spec in specs {
            memory.specs.insert(spec.name.clone(), spec);
        }
        Host {
            core: core().with(Freeze).with(Seal),
            memory,
        }
    }

    // own is a row's own fields as the host holds them.
    fn own(&self, type_name: &str, key: &str) -> Value {
        Value::Object(
            self.memory.rows[&(type_name.to_owned(), key.to_owned())]
                .own
                .clone(),
        )
    }

    // put writes a row: its own fields and its status, entered at a time.
    fn put(&mut self, type_name: &str, key: &str, own: Value, status: &str, entered: i64) {
        let row = Row {
            own: object(own),
            owned: [(
                "status".to_owned(),
                object(json!({"status": status, "enteredAt": entered})),
            )]
            .into_iter()
            .collect(),
            version: 1,
        };
        self.memory
            .rows
            .insert((type_name.to_owned(), key.to_owned()), row);
    }

    fn remove(&mut self, type_name: &str, key: &str) {
        self.memory
            .rows
            .remove(&(type_name.to_owned(), key.to_owned()));
    }

    // change runs a write of a row through the core as the worker and
    // applies what it writes.
    fn change(&mut self, type_name: &str, key: &str, change: RowChange) -> Outcome {
        self.change_as(&worker(), type_name, key, change)
    }

    fn change_as(
        &mut self,
        caller: &Caller,
        type_name: &str,
        key: &str,
        change: RowChange,
    ) -> Outcome {
        let spec = self.memory.specs[type_name].clone();
        let command = Command::new(
            caller.clone(),
            NOW,
            Action::Change {
                key: key.to_owned(),
                change,
            },
        )
        .with_request("r1");
        let outcome = self.core.drive(&spec, &command, &mut self.memory);
        if let Outcome::Changed(changes) = &outcome {
            self.memory.apply(changes);
        }
        outcome
    }

    fn status(&self, type_name: &str, key: &str) -> String {
        self.memory.rows[&(type_name.to_owned(), key.to_owned())].owned["status"]["status"]
            .as_str()
            .unwrap_or_default()
            .to_owned()
    }
}

// ---- the fixtures ----

fn worker() -> Caller {
    Caller::new("worker", Vec::<String>::new())
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().expect("an object")
}

// A project's status: planned starts, active ends done or failed, and
// either may be cancelled; done with success, failed with failure.
fn project_flow() -> Value {
    json!({
        "states": ["planned", "active", "done", "failed", "cancelled"],
        "transitions": [
            {"from": "planned", "to": "active"},
            {"from": "planned", "to": "cancelled"},
            {"from": "active", "to": "done"},
            {"from": "active", "to": "failed"},
            {"from": "active", "to": "cancelled"}
        ],
        "outcomes": {"done": "success", "failed": "failure", "cancelled": "neutral"}
    })
}

// A task's status: todo starts, doing ends done, failed or dropped.
fn task_flow() -> Value {
    json!({
        "states": ["todo", "doing", "done", "failed", "dropped"],
        "transitions": [
            {"from": "todo", "to": "doing"},
            {"from": "todo", "to": "dropped"},
            {"from": "doing", "to": "done"},
            {"from": "doing", "to": "failed"},
            {"from": "doing", "to": "dropped"}
        ],
        "outcomes": {"done": "success", "failed": "failure", "dropped": "neutral"}
    })
}

// A project as fixture-reactions-db holds it: its status a Workflow field,
// Reactions on the type, Freeze after it, a name.
fn project(reactions: Value) -> TypeSpec {
    TypeSpec::new("Project")
        .with(UseSpec::on_field("status", "Workflow", project_flow()))
        .with(UseSpec::on_type("Reactions", reactions))
        .with(UseSpec::on_type("Freeze", None))
        .with_field(FieldSpec::new("name", "string"))
}

fn project_rules() -> Value {
    json!({"rules": [
        {"when": {"allTerminal": {"schema": "Task", "link": "project", "outcomes": ["success"]}}, "then": {"transition": "done"}},
        {"when": {"anyTerminal": {"schema": "Task", "link": "project", "outcomes": ["failure"]}}, "then": {"transition": "failed"}}
    ]})
}

// A task: a title, a priority, its project, its status a Workflow field.
fn task(reactions: Value) -> TypeSpec {
    TypeSpec::new("Task")
        .with(UseSpec::on_field("status", "Workflow", task_flow()))
        .with(UseSpec::on_type("Reactions", reactions))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("priority", "string"))
        .with_field(FieldSpec::relation(
            "projectId",
            "Identity.UUID",
            "project",
            "Project",
        ))
}

fn task_rules() -> Value {
    json!({"rules": [
        {"when": {"enters": "doing"}, "then": {"link": "project", "transition": "active"}},
        {"when": {"changes": {"field": "priority", "to": "urgent"}}, "then": {"transition": "doing"}}
    ]})
}

fn fresh() -> Host {
    Host::new([project(project_rules()), task(task_rules())])
}

// image is a row's own fields and status as a write's image holds them.
fn image(own: Value, status: Option<(&str, i64)>) -> Value {
    match status {
        Some((status, entered)) => {
            json!({"own": own, "owned": {"status": {"status": status, "enteredAt": entered}}})
        }
        None => json!({"own": own}),
    }
}

fn write(write: WriteKind, before: Option<Value>, after: Option<Value>) -> RowChange {
    RowChange {
        write,
        at: NOW,
        before: before.map(|image| serde_json::from_value(image).expect("an image")),
        after: after.map(|image| serde_json::from_value(image).expect("an image")),
        resume: None,
    }
}

fn update(before: Value, after: Value) -> RowChange {
    write(WriteKind::Update, Some(before), Some(after))
}

fn changed(outcome: Outcome) -> ChangeSet {
    match outcome.into_result() {
        Ok(changes) => changes,
        Err(refusal) => panic!("refused: {}", refusal.error_json()),
    }
}

// written lists the rows a change set wrote, by type and key.
fn written(changes: &ChangeSet) -> Vec<String> {
    changes
        .rows
        .iter()
        .filter(|write| !matches!(write, RowWrite::Gone { .. }))
        .map(|write| format!("{} {}", write.type_name(), write.key().unwrap_or_default()))
        .collect()
}

// Freeze: vetoes a move of a row's status while its own frozen is true.
struct Freeze;

impl Behavior for Freeze {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Freeze").veto("frozen")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let frozen = view.own_field("frozen") == Some(Value::Bool(true));
        Ok(
            (request.operation_of("status", "transition").is_some() && frozen)
                .then(|| Veto::new("it is frozen").with_code("frozen")),
        )
    }
}

// Seal: vetoes an update that names headline while a row's own sealed is
// true, and refuses a headline left empty.
struct Seal;

impl Behavior for Seal {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Seal").veto("sealed")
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
        Ok(match after.get("headline") {
            Some(Value::String(headline)) if headline.is_empty() => {
                vec![ValidationIssue::new(
                    "headline",
                    "required",
                    "headline is empty",
                )]
            }
            _ => Vec::new(),
        })
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let GuardRequest::Update { patch, .. } = request else {
            return Ok(None);
        };
        let sealed = view.own_field("sealed") == Some(Value::Bool(true));
        Ok((sealed && patch.contains_key("headline"))
            .then(|| Veto::new("it is sealed").with_code("sealed")))
    }
}

// define runs the core's define check of a type.
fn define(spec: &TypeSpec) -> Result<(), Refusal> {
    let command = Command::new(worker(), NOW, Action::Define);
    core()
        .with(Freeze)
        .with(Seal)
        .drive(spec, &command, &mut Memory::default())
        .into_result()
        .map(|_| ())
}

// rule is the reason a define refuses a Reactions config for, after the
// core's prefix.
fn rule(spec: &TypeSpec) -> String {
    let refusal = define(spec).expect_err("refused");
    refusal
        .message
        .strip_prefix(&format!("type {}: behavior Reactions config: ", spec.name))
        .unwrap_or(&refusal.message)
        .to_owned()
}

// shape is what a define refuses a Reactions config's shape for: each
// issue as `<path into the use's entry>: <message>`.
fn shape(reactions: Value) -> Vec<String> {
    let refusal = define(&task(reactions)).expect_err("refused");
    refusal.details.expect("details")["issues"]
        .as_array()
        .expect("issues")
        .iter()
        .map(|issue| {
            format!(
                "{}: {}",
                issue["path"].as_str().unwrap(),
                issue["message"].as_str().unwrap()
            )
        })
        .collect()
}

// undescribed is a schema with every description left out, at any depth.
fn undescribed(schema: &Value) -> Value {
    match schema {
        Value::Object(members) => Value::Object(
            members
                .iter()
                .filter(|(key, _)| key.as_str() != "description")
                .map(|(key, member)| (key.clone(), undescribed(member)))
                .collect(),
        ),
        Value::Array(items) => Value::Array(items.iter().map(undescribed).collect()),
        other => other.clone(),
    }
}

// ---- the declaration and its schema ----

/// Reactions declares no field, sub-table or operation, hears its row's
/// writes, and arms the deadline that goes on with a rule's rows (#818).
#[test]
fn the_declaration_is_the_files() {
    assert_eq!(
        Reactions.declaration(),
        Declaration::new("Reactions")
            .hears_changes()
            .arms_deadlines()
            .require("Workflow")
    );
}

/// The checks Reactions writes by hand are the declaration's configSchema,
/// keyword for keyword: the schema, its descriptions left out, is exactly
/// the one they implement, so a keyword the file gains fails this test
/// until the checks take it. The shape refusals the recorded config
/// scenario holds (`core-reactions.json`, its steps 13 to 15) come out in
/// its words.
#[test]
fn the_config_checks_are_the_config_schema() {
    let file: Value = serde_json::from_str(superschematic_rules_behaviors::reactions::DECLARATION)
        .expect("the declaration file parses");
    let link = json!({"pattern": "^[a-z][A-Za-z0-9]{0,63}$", "type": "string"});
    let schema = json!({"pattern": "^[A-Za-z][A-Za-z0-9_-]{0,127}$", "type": "string"});
    let outcomes = json!({"items": {"enum": ["success", "failure", "neutral"]}, "minItems": 1, "type": "array", "uniqueItems": true});
    let terminal = |required: Value| {
        json!({
            "additionalProperties": false,
            "properties": {"link": link, "outcomes": outcomes, "schema": schema},
            "required": required,
            "type": "object"
        })
    };
    assert_eq!(
        undescribed(&file["configSchema"]),
        json!({
            "additionalProperties": false,
            "properties": {
                "rules": {
                    "items": {
                        "additionalProperties": false,
                        "properties": {
                            "then": {
                                "additionalProperties": false,
                                "anyOf": [{"required": ["transition"]}, {"required": ["set"]}],
                                "properties": {
                                    "each": {
                                        "additionalProperties": false,
                                        "properties": {"link": link, "schema": schema, "unfinished": {"type": "boolean"}},
                                        "required": ["schema", "link"],
                                        "type": "object"
                                    },
                                    "link": link,
                                    "set": {
                                        "additionalProperties": {"oneOf": [
                                            {"type": ["string", "number", "boolean", "null"]},
                                            {
                                                "additionalProperties": false,
                                                "properties": {"field": {"minLength": 1, "type": "string"}},
                                                "required": ["field"],
                                                "type": "object"
                                            },
                                            {
                                                "additionalProperties": false,
                                                "properties": {"next": {
                                                    "additionalProperties": false,
                                                    "properties": {
                                                        "by": {"minLength": 1, "type": "string"},
                                                        "within": {"minLength": 1, "type": "string"}
                                                    },
                                                    "required": ["by", "within"],
                                                    "type": "object"
                                                }},
                                                "required": ["next"],
                                                "type": "object"
                                            },
                                            {
                                                "additionalProperties": false,
                                                "properties": {"literal": {}},
                                                "required": ["literal"],
                                                "type": "object"
                                            },
                                            {
                                                "additionalProperties": false,
                                                "properties": {"key": {"const": true}},
                                                "required": ["key"],
                                                "type": "object"
                                            }
                                        ]},
                                        "maxProperties": 64,
                                        "minProperties": 1,
                                        "type": "object"
                                    },
                                    "transition": {"minLength": 1, "type": "string"}
                                },
                                "type": "object"
                            },
                            "when": {
                                "additionalProperties": false,
                                "maxProperties": 1,
                                "minProperties": 1,
                                "properties": {
                                    "allTerminal": terminal(json!(["schema", "link"])),
                                    "anyTerminal": terminal(json!(["schema", "link", "outcomes"])),
                                    "changes": {
                                        "additionalProperties": false,
                                        "properties": {
                                            "field": {"maxLength": 512, "pattern": "^[^.]+(\\.[^.]+)*$", "type": "string"},
                                            "from": {},
                                            "to": {}
                                        },
                                        "required": ["field"],
                                        "type": "object"
                                    },
                                    "enters": {"minLength": 1, "type": "string"},
                                    "holds": link,
                                    "revised": {
                                        "additionalProperties": false,
                                        "properties": {"link": link},
                                        "required": ["link"],
                                        "type": "object"
                                    }
                                },
                                "type": "object"
                            }
                        },
                        "required": ["when", "then"],
                        "type": "object"
                    },
                    "maxItems": 64,
                    "minItems": 1,
                    "type": "array"
                },
                "status": {"minLength": 1, "type": "string"}
            },
            "required": ["rules"],
            "type": "object"
        })
    );
    assert_eq!(file.get("operations"), None);
    assert_eq!(file.get("fields"), None);

    // The recorded config scenario's shape refusals.
    let one = |when: Value| json!({"rules": [{"when": when, "then": {"transition": "done"}}]});
    assert_eq!(
        shape(one(
            json!({"enters": "doing", "allTerminal": {"schema": "Task", "link": "project"}})
        )),
        ["/config/rules/0/when: must NOT have more than 1 properties"]
    );
    assert_eq!(
        shape(one(
            json!({"anyTerminal": {"schema": "Project", "link": "project"}})
        )),
        ["/config/rules/0/when/anyTerminal: must have required property 'outcomes'"]
    );
    assert_eq!(
        shape(one(
            json!({"allTerminal": {"schema": "Project", "link": "project", "outcomes": ["lost"]}})
        )),
        ["/config/rules/0/when/allTerminal/outcomes/0: must be one of \"success\", \"failure\", \"neutral\""]
    );
    // And the rest of the schema's keywords, in ajv's words.
    assert_eq!(
        shape(json!({"rules": [
            {"when": {}, "then": {"transition": "", "link": "Bad", "x": 1}},
            {"when": {"changes": {"field": "a..b", "x": 1}}},
            {"when": {"allTerminal": {"schema": "2nd", "link": "p", "outcomes": ["success", "success"]}}, "then": {"transition": "done"}},
            {"when": {"revised": {}}, "then": {"transition": "done"}}
        ], "status": "", "extra": true})),
        [
            "/config: unknown key \"extra\"",
            "/config/rules/0/then: unknown key \"x\"",
            "/config/rules/0/then/link: must match pattern \"^[a-z][A-Za-z0-9]{0,63}$\"",
            "/config/rules/0/then/transition: must NOT have fewer than 1 characters",
            "/config/rules/0/when: must NOT have fewer than 1 properties",
            "/config/rules/1: must have required property 'then'",
            "/config/rules/1/when/changes: unknown key \"x\"",
            "/config/rules/1/when/changes/field: must match pattern \"^[^.]+(\\.[^.]+)*$\"",
            "/config/rules/2/when/allTerminal/outcomes: must NOT have duplicate items (items ## 1 and 0 are identical)",
            "/config/rules/2/when/allTerminal/schema: must match pattern \"^[A-Za-z][A-Za-z0-9_-]{0,127}$\"",
            "/config/rules/3/when/revised: must have required property 'link'",
            "/config/status: must NOT have fewer than 1 characters"
        ]
    );
    assert_eq!(
        shape(json!({"rules": []})),
        ["/config/rules: must NOT have fewer than 1 items"]
    );
    // A then holds a transition, a set or both (#818, #1253), and a set's
    // value is a string, a number, a boolean, null or { field }.
    let then = |then: Value| json!({"rules": [{"when": {"enters": "doing"}, "then": then}]});
    assert!(define(&task(then(
        json!({"transition": "done", "set": {"title": "x"}})
    )))
    .is_ok());
    assert_eq!(
        shape(then(json!({"link": "project"}))),
        [
            "/config/rules/0/then: must match a schema in anyOf",
            "/config/rules/0/then: must have required property 'set'",
            "/config/rules/0/then: must have required property 'transition'"
        ]
    );
    assert_eq!(
        shape(then(json!({"set": {}}))),
        ["/config/rules/0/then/set: must NOT have fewer than 1 properties"]
    );
    assert_eq!(
        shape(then(json!({"set": {
            "title": {"value": "x"},
            "priority": ["a"],
            "note": {"field": ""},
            "parent": {"key": false}
        }}))),
        [
            "/config/rules/0/then/set/note: unknown key \"field\"",
            "/config/rules/0/then/set/note: unknown key \"field\"",
            "/config/rules/0/then/set/note: unknown key \"field\"",
            "/config/rules/0/then/set/note: must match exactly one schema in oneOf",
            "/config/rules/0/then/set/note: must have required property 'key'",
            "/config/rules/0/then/set/note: must have required property 'literal'",
            "/config/rules/0/then/set/note: must have required property 'next'",
            "/config/rules/0/then/set/note: must be string,number,boolean,null",
            "/config/rules/0/then/set/note/field: must NOT have fewer than 1 characters",
            "/config/rules/0/then/set/parent: unknown key \"key\"",
            "/config/rules/0/then/set/parent: unknown key \"key\"",
            "/config/rules/0/then/set/parent: unknown key \"key\"",
            "/config/rules/0/then/set/parent: must match exactly one schema in oneOf",
            "/config/rules/0/then/set/parent: must have required property 'field'",
            "/config/rules/0/then/set/parent: must have required property 'literal'",
            "/config/rules/0/then/set/parent: must have required property 'next'",
            "/config/rules/0/then/set/parent: must be string,number,boolean,null",
            "/config/rules/0/then/set/parent/key: must be equal to constant",
            "/config/rules/0/then/set/priority: must match exactly one schema in oneOf",
            "/config/rules/0/then/set/priority: must be object",
            "/config/rules/0/then/set/priority: must be object",
            "/config/rules/0/then/set/priority: must be object",
            "/config/rules/0/then/set/priority: must be object",
            "/config/rules/0/then/set/priority: must be string,number,boolean,null",
            "/config/rules/0/then/set/title: unknown key \"value\"",
            "/config/rules/0/then/set/title: unknown key \"value\"",
            "/config/rules/0/then/set/title: unknown key \"value\"",
            "/config/rules/0/then/set/title: unknown key \"value\"",
            "/config/rules/0/then/set/title: must match exactly one schema in oneOf",
            "/config/rules/0/then/set/title: must have required property 'field'",
            "/config/rules/0/then/set/title: must have required property 'key'",
            "/config/rules/0/then/set/title: must have required property 'literal'",
            "/config/rules/0/then/set/title: must have required property 'next'",
            "/config/rules/0/then/set/title: must be string,number,boolean,null"
        ]
    );
    // each names a schema and its link, and next a by and a within.
    assert_eq!(
        shape(then(json!({
            "each": {"schema": "2nd", "unfinished": "yes", "x": 1},
            "set": {"project": {"next": {"by": "", "x": 1}}}
        }))),
        [
            "/config/rules/0/then/each: unknown key \"x\"",
            "/config/rules/0/then/each: must have required property 'link'",
            "/config/rules/0/then/each/schema: must match pattern \"^[A-Za-z][A-Za-z0-9_-]{0,127}$\"",
            "/config/rules/0/then/each/unfinished: must be boolean",
            "/config/rules/0/then/set/project: unknown key \"next\"",
            "/config/rules/0/then/set/project: unknown key \"next\"",
            "/config/rules/0/then/set/project: unknown key \"next\"",
            "/config/rules/0/then/set/project: must match exactly one schema in oneOf",
            "/config/rules/0/then/set/project: must have required property 'field'",
            "/config/rules/0/then/set/project: must have required property 'key'",
            "/config/rules/0/then/set/project: must have required property 'literal'",
            "/config/rules/0/then/set/project: must be string,number,boolean,null",
            "/config/rules/0/then/set/project/next: unknown key \"x\"",
            "/config/rules/0/then/set/project/next: must have required property 'within'",
            "/config/rules/0/then/set/project/next/by: must NOT have fewer than 1 characters"
        ]
    );
}

// ---- its own row's writes ----

/// An enters rule fires when a write moves the status into its state: an
/// insert that leaves it there, an update from another state, or one that
/// enters it again (enteredAt moved); a write that leaves the status where
/// it was fires nothing.
#[test]
fn enters_fires_on_an_insert_an_update_and_a_new_entry() {
    let mut host = fresh();
    host.put("Project", "p1", json!({}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let doing = image(json!({"projectId": "p1"}), Some(("doing", 2)));
    // An insert in the state.
    let inserted = changed(host.change(
        "Task",
        "t1",
        write(WriteKind::Insert, None, Some(doing.clone())),
    ));
    assert_eq!(written(&inserted), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "active");
    // An update that leaves the status as it was fires nothing.
    let mut host = Host::new([project(project_rules()), task(task_rules())]);
    host.put("Project", "p1", json!({}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let same = changed(host.change("Task", "t1", update(doing.clone(), doing.clone())));
    assert!(same.rows.is_empty());
    // One from another state fires, and so does one that enters it again.
    let todo = image(json!({"projectId": "p1"}), Some(("todo", 1)));
    changed(host.change("Task", "t1", update(todo, doing.clone())));
    assert_eq!(host.status("Project", "p1"), "active");
    let again = image(json!({"projectId": "p1"}), Some(("doing", 3)));
    let mut host = Host::new([project(project_rules()), task(task_rules())]);
    host.put("Project", "p1", json!({}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 3);
    changed(host.change("Task", "t1", update(doing, again)));
    assert_eq!(host.status("Project", "p1"), "active");
}

/// A changes rule fires when a write moves its field: an insert from
/// absent, an update to `to`; not an update that leaves it, nor a delete;
/// with `from`, only a move from that value; and one with `to` on the row
/// itself acts only while the field still holds it.
#[test]
fn changes_fires_on_a_move_of_its_field() {
    let urgent = |priority: Option<&str>, status: &str| {
        image(json!({"priority": priority}), Some((status, 1)))
    };
    // An insert moves the field from absent.
    let mut host = fresh();
    host.put("Task", "t1", json!({"priority": "urgent"}), "todo", 1);
    changed(host.change(
        "Task",
        "t1",
        write(
            WriteKind::Insert,
            None,
            Some(urgent(Some("urgent"), "todo")),
        ),
    ));
    assert_eq!(host.status("Task", "t1"), "doing");
    // An update to it fires; one that leaves it does not.
    let mut host = host_with_task("todo", json!({"priority": "urgent"}));
    let moved = changed(host.change(
        "Task",
        "t1",
        update(urgent(Some("low"), "todo"), urgent(Some("urgent"), "todo")),
    ));
    assert_eq!(written(&moved), ["Task t1"]);
    let mut host = host_with_task("todo", json!({"priority": "urgent"}));
    let left = changed(host.change(
        "Task",
        "t1",
        update(
            urgent(Some("urgent"), "todo"),
            urgent(Some("urgent"), "todo"),
        ),
    ));
    assert!(left.rows.is_empty());
    // A delete moves nothing.
    let mut host = host_with_task("todo", json!({"priority": "urgent"}));
    host.remove("Task", "t1");
    let deleted = changed(host.change(
        "Task",
        "t1",
        write(
            WriteKind::Delete,
            Some(urgent(Some("urgent"), "todo")),
            None,
        ),
    ));
    assert!(matches!(&deleted.rows[..], [RowWrite::Gone { .. }]));
    // With to on the row itself, it acts only while the field still holds
    // what it moved to.
    let mut host = host_with_task("todo", json!({"priority": "low"}));
    let stale = changed(host.change(
        "Task",
        "t1",
        update(urgent(Some("low"), "todo"), urgent(Some("urgent"), "todo")),
    ));
    assert!(stale.rows.is_empty());
    assert_eq!(host.status("Task", "t1"), "todo");
    // With from, only a move from that value fires.
    let from = json!({"rules": [{"when": {"changes": {"field": "priority", "from": "low", "to": "urgent"}}, "then": {"transition": "doing"}}]});
    for (was, fires) in [("low", true), ("normal", false)] {
        let mut host = Host::new([project(project_rules()), task(from.clone())]);
        host.put("Task", "t1", json!({"priority": "urgent"}), "todo", 1);
        changed(host.change(
            "Task",
            "t1",
            update(urgent(Some(was), "todo"), urgent(Some("urgent"), "todo")),
        ));
        assert_eq!(host.status("Task", "t1") == "doing", fires, "{was}");
    }
}

// host_with_task is a host with a task t1 of no project.
fn host_with_task(status: &str, own: Value) -> Host {
    let mut host = fresh();
    host.put("Task", "t1", own, status, 1);
    host
}

/// A changes rule names a field of the table by its name: a relation,
/// which hears the key its column holds, and a field anchor, which hears
/// its behavior's value field; and the engine's qualified form.
#[test]
fn a_changes_rule_names_a_relation_a_field_anchor_or_the_qualified_form() {
    for field in ["status", "status.status"] {
        let rules = json!({"rules": [{"when": {"changes": {"field": field, "to": "doing"}}, "then": {"link": "project", "transition": "active"}}]});
        let mut host = Host::new([project(project_rules()), task(rules)]);
        host.put("Project", "p1", json!({}), "planned", 1);
        host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
        changed(host.change(
            "Task",
            "t1",
            update(
                image(json!({"projectId": "p1"}), Some(("todo", 1))),
                image(json!({"projectId": "p1"}), Some(("doing", 2))),
            ),
        ));
        assert_eq!(host.status("Project", "p1"), "active", "{field}");
    }
    let rules = json!({"rules": [{"when": {"changes": {"field": "project", "to": "p2"}}, "then": {"transition": "doing"}}]});
    let mut host = Host::new([project(project_rules()), task(rules)]);
    host.put("Task", "t1", json!({"projectId": "p2"}), "todo", 1);
    changed(host.change(
        "Task",
        "t1",
        update(
            image(json!({"projectId": "p1"}), Some(("todo", 1))),
            image(json!({"projectId": "p2"}), Some(("todo", 1))),
        ),
    ));
    assert_eq!(host.status("Task", "t1"), "doing");
}

// ---- the rows that point here ----

// tasks puts tasks of p1 in states.
fn tasks(host: &mut Host, states: &[(&str, &str)]) {
    for (key, status) in states {
        host.put("Task", key, json!({"projectId": "p1"}), status, 1);
    }
}

fn task_moved(key: &str, from: &str, to: &str) -> (String, RowChange) {
    (
        key.to_owned(),
        update(
            image(json!({"projectId": "p1"}), Some((from, 1))),
            image(json!({"projectId": "p1"}), Some((to, 2))),
        ),
    )
}

/// allTerminal fires when every row that points here is in a terminal
/// state whose outcome it lists, at least one: not while one is not, nor
/// while one ended with another outcome; with no outcomes listed, any
/// terminal state counts.
#[test]
fn all_terminal_fires_when_every_linked_row_is_terminal() {
    let mut host = fresh();
    host.put("Project", "p1", json!({}), "active", 1);
    tasks(&mut host, &[("t1", "done"), ("t2", "doing")]);
    let (key, change) = task_moved("t1", "doing", "done");
    changed(host.change("Task", &key, change));
    assert_eq!(host.status("Project", "p1"), "active");
    host.put("Task", "t2", json!({"projectId": "p1"}), "dropped", 2);
    let (key, change) = task_moved("t2", "doing", "dropped");
    changed(host.change("Task", &key, change));
    // Dropped ends neutral, which [success] does not count.
    assert_eq!(host.status("Project", "p1"), "active");
    host.put("Task", "t2", json!({"projectId": "p1"}), "done", 2);
    let (key, change) = task_moved("t2", "dropped", "done");
    let changes = changed(host.change("Task", &key, change));
    assert_eq!(written(&changes), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "done");
    // With no outcomes, any terminal state counts.
    let any = json!({"rules": [{"when": {"allTerminal": {"schema": "Task", "link": "project"}}, "then": {"transition": "done"}}]});
    let mut host = Host::new([project(any), task(task_rules())]);
    host.put("Project", "p1", json!({}), "active", 1);
    tasks(&mut host, &[("t1", "dropped"), ("t2", "failed")]);
    let (key, change) = task_moved("t2", "doing", "failed");
    changed(host.change("Task", &key, change));
    assert_eq!(host.status("Project", "p1"), "done");
}

/// allTerminal reads the rows that point here a page at a time, to the
/// last; with none it fires nothing; and a row that is gone settles the
/// project it pointed at before.
#[test]
fn all_terminal_pages_through_its_rows_and_hears_a_row_that_is_gone() {
    let mut host = fresh();
    host.put("Project", "p1", json!({}), "active", 1);
    for n in 0..=LINKED_PAGE {
        host.put(
            "Task",
            &format!("t{n:04}"),
            json!({"projectId": "p1"}),
            "done",
            1,
        );
    }
    host.put(
        "Task",
        &format!("t{LINKED_PAGE:04}"),
        json!({"projectId": "p1"}),
        "doing",
        1,
    );
    let (_, change) = task_moved("t0000", "doing", "done");
    changed(host.change("Task", "t0000", change));
    // The last row, on the second page, is not done.
    assert_eq!(host.status("Project", "p1"), "active");
    host.put(
        "Task",
        &format!("t{LINKED_PAGE:04}"),
        json!({"projectId": "p1"}),
        "done",
        2,
    );
    let (_, change) = task_moved(&format!("t{LINKED_PAGE:04}"), "doing", "done");
    changed(host.change("Task", &format!("t{LINKED_PAGE:04}"), change));
    assert_eq!(host.status("Project", "p1"), "done");

    // A row gone: the project it pointed at, whose rows left are done, is
    // done; one with none left is left as it is.
    let mut host = host_of(&[("t1", "done")]);
    let gone = write(
        WriteKind::Delete,
        Some(image(json!({"projectId": "p1"}), Some(("doing", 1)))),
        None,
    );
    let changes = changed(host.change("Task", "t2", gone.clone()));
    assert!(matches!(&changes.rows[0], RowWrite::Gone { key, .. } if key == "t2"));
    assert_eq!(host.status("Project", "p1"), "done");
    let mut host = host_of(&[]);
    changed(host.change("Task", "t2", gone));
    assert_eq!(host.status("Project", "p1"), "active");
}

// host_of is a host with an active project p1 and tasks of it.
fn host_of(states: &[(&str, &str)]) -> Host {
    let mut host = fresh();
    host.put("Project", "p1", json!({}), "active", 1);
    tasks(&mut host, states);
    host
}

/// anyTerminal fires when a row that points here enters a terminal state
/// whose outcome it lists, or is pointed here while in one; not on a write
/// that leaves both as they were.
#[test]
fn any_terminal_fires_on_an_entry_and_on_a_link_moved_here() {
    let mut host = host_of(&[("t1", "failed")]);
    let (key, change) = task_moved("t1", "doing", "failed");
    changed(host.change("Task", &key, change));
    assert_eq!(host.status("Project", "p1"), "failed");
    // A link moved here while failed.
    let mut host = host_of(&[("t1", "failed")]);
    let moved = update(
        image(json!({"projectId": "p9"}), Some(("failed", 1))),
        image(json!({"projectId": "p1"}), Some(("failed", 1))),
    );
    changed(host.change("Task", "t1", moved));
    assert_eq!(host.status("Project", "p1"), "failed");
    // A write that moves neither does not.
    let mut host = host_of(&[("t1", "failed")]);
    let titled = update(
        image(
            json!({"projectId": "p1", "title": "a"}),
            Some(("failed", 1)),
        ),
        image(
            json!({"projectId": "p1", "title": "b"}),
            Some(("failed", 1)),
        ),
    );
    let changes = changed(host.change("Task", "t1", titled));
    assert!(changes.rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "active");
}

// ---- a state a transition leaves that counts as finished (D113) ----

// A task that is done may be reopened, and one that failed tried again:
// finished names done, a success, and failed, a failure, each of which a
// transition leaves; dropped stays terminal.
fn reopening_task_flow() -> Value {
    json!({
        "states": ["todo", "doing", "done", "failed", "dropped"],
        "transitions": [
            {"from": "todo", "to": "doing"},
            {"from": "todo", "to": "dropped"},
            {"from": "doing", "to": "done"},
            {"from": "doing", "to": "failed"},
            {"from": "doing", "to": "dropped"},
            {"from": "done", "to": "todo"},
            {"from": "failed", "to": "todo"}
        ],
        "outcomes": {"dropped": "neutral"},
        "finished": {"done": "success", "failed": "failure"}
    })
}

// A project that is done or failed goes back to active when its work
// starts again: finished names both, and cancelled stays terminal.
fn reopening_project_flow() -> Value {
    json!({
        "states": ["planned", "active", "done", "failed", "cancelled"],
        "transitions": [
            {"from": "planned", "to": "active"},
            {"from": "planned", "to": "cancelled"},
            {"from": "active", "to": "done"},
            {"from": "active", "to": "failed"},
            {"from": "active", "to": "cancelled"},
            {"from": "done", "to": "active"},
            {"from": "failed", "to": "active"}
        ],
        "outcomes": {"cancelled": "neutral"},
        "finished": {"done": "success", "failed": "failure"}
    })
}

// with_flow is a type with its status's Workflow config replaced.
fn with_flow(mut spec: TypeSpec, flow: Value) -> TypeSpec {
    let status = spec
        .uses
        .iter_mut()
        .find(|entry| entry.id() == "status")
        .expect("a status");
    *status = UseSpec::on_field("status", "Workflow", flow);
    spec
}

// reopening is a host of a project and its tasks, whose done and failed a
// transition leaves: the tasks' always, the project's when it reopens too.
fn reopening(project_reopens: bool) -> Host {
    let project = if project_reopens {
        with_flow(project(project_rules()), reopening_project_flow())
    } else {
        project(project_rules())
    };
    let mut host = Host::new([
        project,
        with_flow(task(task_rules()), reopening_task_flow()),
    ]);
    host.put("Project", "p1", json!({}), "active", 1);
    host
}

// step moves a task of p1 from a state to another, as its table has it
// after the write, and runs the write through the core.
fn step(host: &mut Host, key: &str, from: &str, to: &str) -> ChangeSet {
    host.put("Task", key, json!({"projectId": "p1"}), to, 2);
    let (key, change) = task_moved(key, from, to);
    changed(host.change("Task", &key, change))
}

/// allTerminal counts a row in a state its Workflow's finished names as it
/// counts one in a terminal state, with the outcome finished names: every
/// task done closes the project, though a task may leave done. A task
/// reopened moves nothing by itself, and a project whose done no transition
/// leaves stays done whatever its tasks do next.
#[test]
fn all_terminal_counts_a_state_finished_names_and_a_reopened_row_moves_nothing() {
    let mut host = reopening(false);
    tasks(&mut host, &[("t1", "doing"), ("t2", "doing")]);
    assert!(step(&mut host, "t1", "doing", "done").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "active");
    let closed = step(&mut host, "t2", "doing", "done");
    assert_eq!(written(&closed), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "done");
    // A task reopened leaves the project as it is.
    assert!(step(&mut host, "t2", "done", "todo").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "done");
    // Its starting again finds no transition out of the project's done.
    assert!(step(&mut host, "t2", "todo", "doing").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "done");

    // A failure finished names is not a success, which [success] does not
    // count; with no outcomes listed, every state finished names counts, as
    // every terminal state does.
    for (terminal, closes) in [
        (
            json!({"schema": "Task", "link": "project", "outcomes": ["success"]}),
            false,
        ),
        (json!({"schema": "Task", "link": "project"}), true),
    ] {
        let rules =
            json!({"rules": [{"when": {"allTerminal": terminal}, "then": {"transition": "done"}}]});
        let mut host = Host::new([
            project(rules),
            with_flow(task(task_rules()), reopening_task_flow()),
        ]);
        host.put("Project", "p1", json!({}), "active", 1);
        tasks(
            &mut host,
            &[("t1", "done"), ("t2", "doing"), ("t3", "dropped")],
        );
        step(&mut host, "t2", "doing", "failed");
        assert_eq!(host.status("Project", "p1") == "done", closes);
    }

    // Without finished, a state a transition leaves has no outcome, and a
    // task in it counts for nothing, as before.
    let mut plain = reopening_task_flow();
    plain
        .as_object_mut()
        .expect("an object")
        .shift_remove("finished");
    let mut host = Host::new([
        project(project_rules()),
        with_flow(task(task_rules()), plain),
    ]);
    host.put("Project", "p1", json!({}), "active", 1);
    tasks(&mut host, &[("t1", "done")]);
    assert!(step(&mut host, "t1", "doing", "done").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "active");
}

/// A project whose done a transition leaves, and finished names, goes back
/// to active when a reopened task starts again, through the task's own
/// rule, and closes again when the task is done again.
#[test]
fn a_reopened_row_starting_again_moves_its_project_back_and_closes_it_again() {
    let mut host = reopening(true);
    tasks(&mut host, &[("t1", "done"), ("t2", "doing")]);
    let closed = step(&mut host, "t2", "doing", "done");
    assert_eq!(written(&closed), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "done");
    // Reopened: nothing moves a project back by itself.
    assert!(step(&mut host, "t2", "done", "todo").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "done");
    // Started again: the task's rule moves its project to active.
    let started = step(&mut host, "t2", "todo", "doing");
    assert_eq!(written(&started), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "active");
    // Done again: every task is done, and the project closes again.
    let closed = step(&mut host, "t2", "doing", "done");
    assert_eq!(written(&closed), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "done");
}

/// anyTerminal fires when a row enters a state its Workflow's finished
/// names with an outcome the rule lists, and again when the row enters it
/// again after leaving it; a row that leaves it fires nothing.
#[test]
fn any_terminal_fires_each_time_a_row_enters_a_state_finished_names() {
    let mut host = reopening(true);
    tasks(&mut host, &[("t1", "doing"), ("t2", "todo")]);
    let failed = step(&mut host, "t1", "doing", "failed");
    assert_eq!(written(&failed), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "failed");
    // Tried again: leaving failed fires nothing.
    assert!(step(&mut host, "t1", "failed", "todo").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "failed");
    step(&mut host, "t1", "todo", "doing");
    assert_eq!(host.status("Project", "p1"), "active");
    // Failed again: heard again.
    let again = step(&mut host, "t1", "doing", "failed");
    assert_eq!(written(&again), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "failed");
    // A success finished names is not a failure: [failure] does not hear it.
    let mut host = reopening(true);
    tasks(&mut host, &[("t1", "doing"), ("t2", "todo")]);
    assert!(step(&mut host, "t1", "doing", "done").rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "active");
    // A link moved here while the row is in a state finished names.
    let mut host = reopening(true);
    host.put("Task", "t1", json!({"projectId": "p1"}), "failed", 1);
    let moved = update(
        image(json!({"projectId": "p9"}), Some(("failed", 1))),
        image(json!({"projectId": "p1"}), Some(("failed", 1))),
    );
    changed(host.change("Task", "t1", moved));
    assert_eq!(host.status("Project", "p1"), "failed");
}

/// A to-one relation to a type keyed by a number holds the key as a number,
/// which the core reads as its decimal text, the key a command names the
/// row by (key_of): a then with a link moves the row it holds, and a write
/// of a linking row reaches its target's allTerminal and anyTerminal rules.
#[test]
fn a_relation_to_a_number_key_is_heard_and_moved() {
    let numbered = || {
        TypeSpec::new("Task")
            .with(UseSpec::on_field("status", "Workflow", task_flow()))
            .with(UseSpec::on_type("Reactions", task_rules()))
            .with_field(FieldSpec::new("priority", "string"))
            .with_field(FieldSpec::relation(
                "projectId",
                "Generic.Int64",
                "project",
                "Project",
            ))
    };
    let mut host = Host::new([project(project_rules()), numbered()]);
    host.put("Project", "7", json!({}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": 7}), "doing", 2);
    host.put("Task", "t2", json!({"projectId": 7}), "done", 2);
    let moved = |from: &str, to: &str| {
        update(
            image(json!({"projectId": 7}), Some((from, 1))),
            image(json!({"projectId": 7}), Some((to, 2))),
        )
    };
    let started = changed(host.change("Task", "t1", moved("todo", "doing")));
    assert_eq!(written(&started), ["Project 7"]);
    assert_eq!(host.status("Project", "7"), "active");
    host.put("Task", "t1", json!({"projectId": 7}), "done", 3);
    changed(host.change("Task", "t1", moved("doing", "done")));
    assert_eq!(host.status("Project", "7"), "done");

    let mut host = Host::new([project(project_rules()), numbered()]);
    host.put("Project", "7", json!({}), "active", 1);
    host.put("Task", "t1", json!({"projectId": 7}), "failed", 2);
    changed(host.change("Task", "t1", moved("doing", "failed")));
    assert_eq!(host.status("Project", "7"), "failed");

    for (value, key) in [
        (json!(7), Some("7")),
        (json!(7.0), Some("7")),
        (json!("p1"), Some("p1")),
        (json!(7.5), None),
        (json!(true), None),
        (Value::Null, None),
    ] {
        assert_eq!(key_of(&value).as_deref(), key, "key_of({value})");
    }
}

// ---- what a then leaves as it is ----

/// A then leaves its target as it is, with no refusal of the change: a
/// target already in the state, one with no transition to it, one whose
/// guards veto the move, one that is gone, and, for an enters rule on the
/// row itself, a row that has left the state since.
#[test]
fn a_then_leaves_a_target_it_cannot_move() {
    let start = || task_moved("t1", "todo", "doing");
    // Already in the state.
    let mut host = fresh();
    host.put("Project", "p1", json!({}), "active", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let (key, change) = start();
    assert!(changed(host.change("Task", &key, change)).rows.is_empty());
    // No transition to it (done is terminal).
    let mut host = fresh();
    host.put("Project", "p1", json!({}), "done", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let (key, change) = start();
    assert!(changed(host.change("Task", &key, change)).rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "done");
    // Vetoed by its guards.
    let mut host = fresh();
    host.put("Project", "p1", json!({"frozen": true}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let (key, change) = start();
    assert!(changed(host.change("Task", &key, change)).rows.is_empty());
    assert_eq!(host.status("Project", "p1"), "planned");
    // Gone.
    let mut host = fresh();
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let (key, change) = start();
    assert!(changed(host.change("Task", &key, change)).rows.is_empty());
    // An enters rule on the row itself, the row since moved on.
    let rules = json!({"rules": [{"when": {"enters": "doing"}, "then": {"transition": "done"}}]});
    let mut host = Host::new([project(project_rules()), task(rules)]);
    host.put("Task", "t1", json!({}), "dropped", 3);
    let entered = update(
        image(json!({}), Some(("todo", 1))),
        image(json!({}), Some(("doing", 2))),
    );
    assert!(changed(host.change("Task", "t1", entered)).rows.is_empty());
    assert_eq!(host.status("Task", "t1"), "dropped");
}

/// A move the worker may not make (a transition's permission it lacks)
/// refuses the change command, which fails its message; nothing of it
/// applies.
#[test]
fn a_forbidden_move_refuses_the_change() {
    let mut flow = project_flow();
    flow["transitions"][0]["permission"] = json!("projects.start");
    let guarded = TypeSpec::new("Project")
        .with(UseSpec::on_field("status", "Workflow", flow))
        .with(UseSpec::on_type("Reactions", project_rules()));
    let mut host = Host::new([guarded, task(task_rules())]);
    host.put("Project", "p1", json!({}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let (key, change) = task_moved("t1", "todo", "doing");
    let refusal = host
        .change("Task", &key, change.clone())
        .into_result()
        .expect_err("refused");
    assert_eq!(refusal.code, Code::Forbidden);
    assert_eq!(host.status("Project", "p1"), "planned");
    // A worker that holds it moves the project.
    changed(host.change_as(
        &Caller::new("worker", ["projects.start"]),
        "Task",
        &key,
        change,
    ));
    assert_eq!(host.status("Project", "p1"), "active");
}

/// A linking type with no Workflow, or several, and a then's target with
/// none, are defects at run time: the build checks what reads another
/// type, and a run finds what a later version changed.
#[test]
fn a_linking_type_or_a_target_with_no_workflow_is_a_defect() {
    let plain = TypeSpec::new("Task").with_field(FieldSpec::relation(
        "projectId",
        "Identity.UUID",
        "project",
        "Project",
    ));
    let mut host = Host::new([project(project_rules()), plain]);
    host.put("Project", "p1", json!({}), "active", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "done", 1);
    let refusal = host
        .change(
            "Task",
            "t1",
            update(
                image(json!({"projectId": "p1"}), None),
                image(json!({"projectId": "p1", "title": "x"}), None),
            ),
        )
        .into_result()
        .expect_err("a defect");
    assert_eq!(refusal.code, Code::BehaviorError);
    assert_eq!(
        refusal.message,
        "behavior Reactions: allTerminal names Task, which does not compose Workflow, so its rows have no terminal state"
    );
    let bare = TypeSpec::new("Project").with_field(FieldSpec::new("name", "string"));
    let mut host = Host::new([bare, task(task_rules())]);
    host.put("Project", "p1", json!({}), "planned", 1);
    host.put("Task", "t1", json!({"projectId": "p1"}), "doing", 2);
    let (key, change) = task_moved("t1", "todo", "doing");
    let refusal = host
        .change("Task", &key, change)
        .into_result()
        .expect_err("a defect");
    assert_eq!(
        refusal.message,
        "behavior Reactions: a rule moves Project p1 to active, but Project does not compose Workflow"
    );
}

// ---- what it listens to ----

/// Reactions listens to the types its allTerminal and anyTerminal rules
/// name, through their links, each once in rule order.
#[test]
fn it_listens_to_the_types_its_terminal_rules_name() {
    let core = core().with(Freeze);
    assert_eq!(
        core.listeners(&project(project_rules()))
            .expect("its listeners"),
        [Listen::new("Task", "project")]
    );
    assert!(core
        .listeners(&task(task_rules()))
        .expect("none")
        .is_empty());
}

// ---- the config's rules ----

fn config_of(spec: &TypeSpec) -> ReactionsConfig {
    let index = spec
        .use_of("Reactions")
        .map(|(index, _)| index)
        .expect("a Reactions use");
    let raw = spec.uses[index].config_or_empty();
    Reactions
        .parse_config(&raw, &ConfigTarget::new(spec, index))
        .unwrap_or_else(|error| panic!("{error}"))
}

/// A config resolves the Workflow its rules read (the type's one, or the
/// one status names) and each field a changes rule names.
#[test]
fn a_config_resolves_its_workflow_and_its_fields() {
    let config = config_of(&task(task_rules()));
    assert_eq!(config.status.as_deref(), Some("status"));
    let field = config.field("priority").expect("priority");
    assert_eq!(
        (field.use_id.as_deref(), field.field.as_str()),
        (None, "priority")
    );
    // A project's rules read no Workflow of its own row but in their thens.
    assert_eq!(
        config_of(&project(project_rules())).status.as_deref(),
        Some("status")
    );
    let linked = json!({"rules": [{"when": {"changes": {"field": "project"}}, "then": {"link": "project", "transition": "active"}}]});
    let config = config_of(&task(linked));
    assert_eq!(config.status, None);
    assert_eq!(
        config.field("project").map(|field| field.field.as_str()),
        Some("projectId")
    );
}

/// Each rule the config breaks, in the core's words, the first reported.
#[test]
fn the_config_is_held_to_the_type() {
    let one = |when: Value, then: Value| json!({"rules": [{"when": when, "then": then}]});
    let done = json!({"transition": "done"});
    // status names no Workflow of the type.
    let mut config = task_rules();
    config["status"] = json!("phase");
    assert_eq!(
        rule(&task(config)),
        "status \"phase\" is not a Workflow of the type (its Workflows: status)"
    );
    // A changes rule's field.
    assert_eq!(
        rule(&task(one(json!({"changes": {"field": "colour"}}), done.clone()))),
        "rule 1: when.changes names colour, which is not a field of Task (title, priority, project, status)"
    );
    assert_eq!(
        rule(&task(one(json!({"changes": {"field": "Nope.x"}}), done.clone()))),
        "rule 1: when.changes names Nope.x, which is not a field of a behavior the type lists (status, Reactions)"
    );
    assert_eq!(
        rule(&task(one(json!({"changes": {"field": "status.colour"}}), done.clone()))),
        "rule 1: when.changes names status.colour, but Workflow declares no field colour (status, enteredAt)"
    );
    assert_eq!(
        rule(&task(one(json!({"changes": {"field": "status.enteredAt"}}), done.clone()))),
        "rule 1: when.changes names status.enteredAt, which every move of the status moves; a rule on status hears those"
    );
    let timed = task(one(
        json!({"changes": {"field": "Timers.deadlines.nudge.fired", "to": true}}),
        done.clone(),
    ))
    .with(UseSpec::on_type(
        "Timers",
        json!({"deadlines": {"nudge": {"start": {"create": true}}}}),
    ));
    assert_eq!(
        rule(&timed),
        "rule 1: when.changes names Timers.deadlines.nudge.fired, which Timers computes at a read and no column holds, so a write of the row does not carry it: a rule on it waits for a later step (D103)"
    );
    // holds and revised wait for step 4.
    assert_eq!(
        rule(&task(one(json!({"holds": "steps"}), done.clone()))),
        "rule 1: when.holds names rollup steps: a rule that hears a rollup waits for Rollups on the core (D103's order of the work, step 4)"
    );
    assert_eq!(
        rule(&task(one(json!({"revised": {"link": "spec"}}), done.clone()))),
        "rule 1: when.revised names link spec: a rule that hears a revision or a release waits for Revisions and Branches on the core (D103's order of the work, step 4)"
    );
    // A rule that reads the status of a type with no Workflow, or several.
    let bare = TypeSpec::new("Task").with(UseSpec::on_type(
        "Reactions",
        one(json!({"enters": "doing"}), done.clone()),
    ));
    assert_eq!(
        rule(&bare),
        "type Task: behavior Reactions requires behavior Workflow, which the type does not list"
    );
    let several = task(one(json!({"changes": {"field": "priority"}}), done.clone()))
        .with(UseSpec::on_field("phase", "Workflow", task_flow()));
    assert_eq!(
        rule(&several),
        "rule 1: then reads the status of Workflow, and the type has several (status, phase): status names the field whose Workflow it reads"
    );
    // The engine's check_rules, in its words.
    assert_eq!(
        rule(&task(one(json!({"enters": "review"}), done.clone()))),
        "rule 1: when.enters \"review\" is not a state of the type's Workflow (todo, doing, done, failed, dropped)"
    );
    assert_eq!(
        rule(&task(one(json!({"changes": {"field": "status", "to": "review"}}), done.clone()))),
        "rule 1: when.changes.to \"review\" is not a state of the type's Workflow (todo, doing, done, failed, dropped)"
    );
    assert_eq!(
        rule(&task(one(json!({"changes": {"field": "status", "from": 1}}), done.clone()))),
        "rule 1: when.changes.from 1 is not a state of the type's Workflow (todo, doing, done, failed, dropped)"
    );
    assert_eq!(
        rule(&task(one(
            json!({"allTerminal": {"schema": "Task", "link": "parent"}}),
            done.clone()
        ))),
        "rule 1: when.allTerminal names link parent of Task, which has no such link to Task"
    );
    assert_eq!(
        rule(&task(one(
            json!({"enters": "doing"}),
            json!({"link": "parent", "transition": "active"})
        ))),
        "rule 1: then.link parent is not a to-one relation of Task (project)"
    );
    assert_eq!(
        rule(&task(one(json!({"enters": "doing"}), json!({"transition": "shipped"})))),
        "rule 1: then.transition \"shipped\" is not a state of the type's Workflow (todo, doing, done, failed, dropped)"
    );
    assert_eq!(
        rule(&task(one(json!({"enters": "todo"}), done.clone()))),
        "rule 1: no transition of the type's Workflow leads from todo to done, so the rule could never move the instance"
    );
    assert_eq!(
        rule(&task(one(
            json!({"changes": {"field": "priority"}}),
            json!({"transition": "todo"})
        ))),
        "rule 1: no transition of the type's Workflow leads to todo, so the rule could never move the instance"
    );
}

/// Rules on the row itself that move it round its states for ever are
/// refused: enters rules, and a changes rule on the status, with to or
/// without it.
#[test]
fn a_cycle_of_rules_on_the_row_itself_is_refused() {
    let flow = json!({"states": ["open", "held"], "transitions": [{"from": "open", "to": "held"}, {"from": "held", "to": "open"}]});
    let spec = |rules: Value| {
        TypeSpec::new("Task")
            .with(UseSpec::on_field("status", "Workflow", flow.clone()))
            .with(UseSpec::on_type("Reactions", rules))
    };
    let cycle =
        "its rules on the instance itself move it round the states open, held, open for ever";
    assert_eq!(
        rule(&spec(json!({"rules": [
            {"when": {"enters": "open"}, "then": {"transition": "held"}},
            {"when": {"enters": "held"}, "then": {"transition": "open"}}
        ]}))),
        cycle
    );
    assert_eq!(
        rule(&spec(json!({"rules": [
            {"when": {"changes": {"field": "status", "to": "open"}}, "then": {"transition": "held"}},
            {"when": {"changes": {"field": "status"}}, "then": {"transition": "open"}}
        ]}))),
        cycle
    );
    assert!(define(&spec(json!({"rules": [
        {"when": {"enters": "open"}, "then": {"transition": "held"}}
    ]})))
    .is_ok());
}

// ---- a then that sets fields (#818) ----

// A card: a task with a note, its points, whether it is flagged, who owns
// it and who reviews it.
fn card(reactions: Value) -> TypeSpec {
    task(reactions)
        .with_field(FieldSpec::new("note", "string"))
        .with_field(FieldSpec::new("points", "number"))
        .with_field(FieldSpec::new("flagged", "boolean"))
        .with_field(FieldSpec::relation(
            "ownerId",
            "Identity.UUID",
            "owner",
            "User",
        ))
        .with_field(FieldSpec::relation(
            "reviewerId",
            "Identity.UUID",
            "reviewer",
            "User",
        ))
}

// A board: a project with a headline, a stage and who leads it, and Seal
// after Freeze.
fn board(reactions: Value) -> TypeSpec {
    project(reactions)
        .with(UseSpec::on_type("Seal", None))
        .with_field(FieldSpec::new("headline", "string"))
        .with_field(FieldSpec::new("stage", "string"))
        .with_field(FieldSpec::relation(
            "leadId",
            "Identity.UUID",
            "lead",
            "User",
        ))
}

// rules is a config of rules, each a when and a then.
fn rules<const N: usize>(rules: [(Value, Value); N]) -> Value {
    let rules: Vec<Value> = rules
        .into_iter()
        .map(|(when, then)| json!({"when": when, "then": then}))
        .collect();
    json!({ "rules": rules })
}

// entered is a write that moved a row's status and left its own fields.
fn entered(own: &Value, from: &str, to: &str) -> RowChange {
    update(
        image(own.clone(), Some((from, 1))),
        image(own.clone(), Some((to, 2))),
    )
}

// set_of is the one row a change set wrote, and the own fields it set.
fn set_of(changes: &ChangeSet) -> (String, Value) {
    match &changes.rows[..] {
        [RowWrite::Update {
            type_name,
            key,
            own,
            ..
        }] => (format!("{type_name} {key}"), Value::Object(own.clone())),
        other => panic!("one update: {other:?}"),
    }
}

/// A set writes own fields of the row in one update of it: a string, a
/// number, a boolean, null, which clears a field, a relation by its name,
/// and a field of the row itself, read before the update; a field with no
/// value gives null; and a set that leaves the fields as they are writes
/// nothing.
#[test]
fn a_set_writes_own_fields_of_the_row_itself() {
    let done = rules([(
        json!({"enters": "done"}),
        json!({"set": {
            "note": "finished", "points": 0, "flagged": true, "priority": null,
            "reviewer": {"field": "owner"}, "title": {"field": "note"}
        }}),
    )]);
    let mut host = Host::new([project(project_rules()), card(done)]);
    let own =
        json!({"title": "Fix", "priority": "urgent", "note": "wip", "points": 5, "ownerId": "u1"});
    host.put("Task", "t1", own.clone(), "done", 2);
    let changes = changed(host.change("Task", "t1", entered(&own, "doing", "done")));
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Task".into(),
            key: "t1".into(),
            expected_version: 1,
            own: object(json!({
                "note": "finished", "points": 0, "flagged": true, "priority": null,
                "reviewerId": "u1", "title": "wip"
            })),
            owned: BTreeMap::new(),
        }]
    );
    assert_eq!(
        host.own("Task", "t1"),
        json!({
            "title": "wip", "note": "finished", "points": 0, "flagged": true,
            "ownerId": "u1", "reviewerId": "u1"
        })
    );
    assert_eq!(host.status("Task", "t1"), "done");

    // A field of the heard row with no value clears the field it is set to;
    // the update carries each field the set names, changed or not; and a
    // set that leaves the fields as they are writes nothing.
    let cleared = rules([(
        json!({"enters": "done"}),
        json!({"set": {"note": "finished", "priority": null, "reviewer": {"field": "owner"}}}),
    )]);
    let mut host = Host::new([project(project_rules()), card(cleared)]);
    let own = json!({"note": "finished", "reviewerId": "u9"});
    host.put("Task", "t1", own.clone(), "done", 2);
    let changes = changed(host.change("Task", "t1", entered(&own, "doing", "done")));
    assert_eq!(
        set_of(&changes),
        (
            "Task t1".to_owned(),
            json!({"note": "finished", "priority": null, "reviewerId": null})
        )
    );
    let own = host.own("Task", "t1");
    assert_eq!(own, json!({"note": "finished"}));
    let again = changed(host.change("Task", "t1", entered(&own, "doing", "done")));
    assert!(again.rows.is_empty());
}

/// A set on the row itself acts only where the rule still holds, as a move
/// does: an enters rule while the row is still in the state, a changes rule
/// with to while the field still holds it.
#[test]
fn a_set_on_the_row_itself_is_left_once_the_row_has_moved_on() {
    let both = rules([
        (
            json!({"enters": "doing"}),
            json!({"set": {"note": "started"}}),
        ),
        (
            json!({"changes": {"field": "priority", "to": "urgent"}}),
            json!({"set": {"flagged": true}}),
        ),
    ]);
    // The row has left the state it entered.
    let mut host = Host::new([project(project_rules()), card(both.clone())]);
    host.put("Task", "t1", json!({}), "dropped", 3);
    let left = changed(host.change("Task", "t1", entered(&json!({}), "todo", "doing")));
    assert!(left.rows.is_empty());
    // Still in it, the set stands.
    let mut host = Host::new([project(project_rules()), card(both.clone())]);
    host.put("Task", "t1", json!({}), "doing", 2);
    let stands = changed(host.change("Task", "t1", entered(&json!({}), "todo", "doing")));
    assert_eq!(
        set_of(&stands),
        ("Task t1".to_owned(), json!({"note": "started"}))
    );
    // The field holds another value now, then the one it moved to.
    let moved = update(
        image(json!({"priority": "low"}), Some(("todo", 1))),
        image(json!({"priority": "urgent"}), Some(("todo", 1))),
    );
    let mut host = Host::new([project(project_rules()), card(both.clone())]);
    host.put("Task", "t1", json!({"priority": "low"}), "todo", 1);
    assert!(changed(host.change("Task", "t1", moved.clone()))
        .rows
        .is_empty());
    let mut host = Host::new([project(project_rules()), card(both)]);
    host.put("Task", "t1", json!({"priority": "urgent"}), "todo", 1);
    let flagged = changed(host.change("Task", "t1", moved));
    assert_eq!(
        set_of(&flagged),
        ("Task t1".to_owned(), json!({"flagged": true}))
    );
}

/// A set through a link writes the row the relation points at, held to the
/// version it was read at, with fields of the row the rule heard; it moves
/// no status; and a target that is gone, or a row that points at none, is
/// left.
#[test]
fn a_set_through_a_link_writes_the_row_it_points_at() {
    let started = rules([(
        json!({"enters": "doing"}),
        json!({"link": "project", "set": {
            "headline": {"field": "title"}, "lead": {"field": "owner"}, "stage": "started"
        }}),
    )]);
    let mut host = Host::new([board(project_rules()), card(started.clone())]);
    host.put("Project", "p1", json!({"name": "Site"}), "planned", 4);
    let own = json!({"title": "Fix", "ownerId": "u1", "projectId": "p1"});
    host.put("Task", "t1", own.clone(), "doing", 2);
    let changes = changed(host.change("Task", "t1", entered(&own, "todo", "doing")));
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Project".into(),
            key: "p1".into(),
            expected_version: 1,
            own: object(json!({"headline": "Fix", "leadId": "u1", "stage": "started"})),
            owned: BTreeMap::new(),
        }]
    );
    assert_eq!(
        host.own("Project", "p1"),
        json!({"name": "Site", "headline": "Fix", "leadId": "u1", "stage": "started"})
    );
    assert_eq!(host.status("Project", "p1"), "planned");
    // The target gone.
    host.remove("Project", "p1");
    let gone = changed(host.change("Task", "t1", entered(&own, "todo", "doing")));
    assert!(gone.rows.is_empty());
    // A row that points at none.
    let own = json!({"title": "Fix"});
    host.put("Task", "t2", own.clone(), "doing", 2);
    let none = changed(host.change("Task", "t2", entered(&own, "todo", "doing")));
    assert!(none.rows.is_empty());
}

/// A `{ literal }` gives a field any value (#818): a date-time's text, which
/// a field of instants holds as its epoch milliseconds, a wall date-time's
/// text in its canonical form, a UUID's hyphenated text in base62, and a
/// JSON value as it is. `{ key: true }` gives the key of the row the rule
/// heard: the row itself, or the linking row of a terminal rule.
#[test]
fn a_set_gives_a_literal_of_any_type_and_the_heard_rows_key() {
    let typed = |reactions: Value| {
        card(reactions)
            .with_field(FieldSpec::date_time("dueAt", "Temporal.DateTime"))
            .with_field(FieldSpec::new("wakeAt", "Temporal.LocalDateTime"))
            .with_field(FieldSpec::new("ref", "Identity.UUID"))
            .with_field(FieldSpec::new("meta", "Generic.JSON"))
            .with_field(FieldSpec::relation(
                "parentId",
                "Identity.UUID",
                "parent",
                "Task",
            ))
    };
    let done = rules([(
        json!({"enters": "done"}),
        json!({"set": {
            "dueAt": {"literal": "2026-01-01T01:00:00+01:00"},
            "wakeAt": {"literal": "2026-10-31 09:00"},
            "ref": {"literal": "00000000-0000-0000-0000-00000000003e"},
            "meta": {"literal": {"tags": ["a"], "n": 1}},
            "note": {"literal": "plain"},
            "parent": {"key": true}
        }}),
    )]);
    let mut host = Host::new([project(project_rules()), typed(done)]);
    host.put("Task", "t1", json!({}), "done", 2);
    let changes = changed(host.change("Task", "t1", entered(&json!({}), "doing", "done")));
    assert_eq!(
        set_of(&changes),
        (
            "Task t1".to_owned(),
            json!({
                "dueAt": 1_767_225_600_000_i64,
                "wakeAt": "2026-10-31T09:00:00",
                "ref": "10",
                "meta": {"tags": ["a"], "n": 1},
                "note": "plain",
                "parentId": "t1"
            })
        )
    );

    // A terminal rule's key is the linking row's, which a link to the
    // linking type takes.
    let closing = rules([(
        json!({"anyTerminal": {"schema": "Task", "link": "project", "outcomes": ["failure"]}}),
        json!({"set": {"lead": {"key": true}}}),
    )]);
    let mut host = Host::new([board(closing), card(task_rules())]);
    host.put("Project", "p1", json!({}), "active", 1);
    let own = json!({"projectId": "p1"});
    host.put("Task", "t7", own.clone(), "failed", 2);
    let changes = changed(host.change("Task", "t7", entered(&own, "doing", "failed")));
    assert_eq!(
        set_of(&changes),
        ("Project p1".to_owned(), json!({"leadId": "t7"}))
    );
}

/// A { field } of an allTerminal or an anyTerminal rule reads the linking
/// row whose write the rule heard; two rules that set one row write it
/// once; and a { field } of a linking row that is gone leaves its set, a
/// literal's beside it standing.
#[test]
fn a_set_of_a_terminal_rule_reads_the_linking_row_it_heard() {
    let closing = rules([
        (
            json!({"anyTerminal": {"schema": "Task", "link": "project", "outcomes": ["failure"]}}),
            json!({"set": {"headline": {"field": "title"}, "lead": {"field": "owner"}}}),
        ),
        (
            json!({"allTerminal": {"schema": "Task", "link": "project"}}),
            json!({"set": {"stage": "closed"}}),
        ),
    ]);
    let mut host = Host::new([board(closing), card(task_rules())]);
    host.put("Project", "p1", json!({}), "active", 1);
    let own = json!({"title": "Deploy", "ownerId": "u2", "projectId": "p1"});
    host.put("Task", "t1", own.clone(), "failed", 2);
    let changes = changed(host.change("Task", "t1", entered(&own, "doing", "failed")));
    assert_eq!(
        set_of(&changes),
        (
            "Project p1".to_owned(),
            json!({"headline": "Deploy", "leadId": "u2", "stage": "closed"})
        )
    );

    // The linking row gone: a set that reads it is left, a literal stands.
    let closing = rules([
        (
            json!({"allTerminal": {"schema": "Task", "link": "project"}}),
            json!({"set": {"headline": {"field": "title"}, "stage": "read"}}),
        ),
        (
            json!({"allTerminal": {"schema": "Task", "link": "project"}}),
            json!({"set": {"stage": "closed"}}),
        ),
    ]);
    let mut host = Host::new([board(closing), card(task_rules())]);
    host.put("Project", "p1", json!({}), "active", 1);
    host.put("Task", "t2", json!({"projectId": "p1"}), "done", 2);
    let deleted = write(
        WriteKind::Delete,
        Some(image(
            json!({"title": "Deploy", "projectId": "p1"}),
            Some(("doing", 1)),
        )),
        None,
    );
    let changes = changed(host.change("Task", "t1", deleted));
    assert_eq!(written(&changes), ["Project p1"]);
    assert_eq!(host.own("Project", "p1"), json!({"stage": "closed"}));
}

/// A guard of another use of the target vetoes the update as it vetoes a
/// caller's, which leaves the target's fields as they are and the rule's
/// other effects standing, as a vetoed move does; an update the target's
/// validation refuses refuses the change, which fails its message.
#[test]
fn a_set_a_guard_vetoes_is_left_and_the_other_effects_stand() {
    let started = rules([
        (
            json!({"enters": "doing"}),
            json!({"link": "project", "set": {"headline": {"field": "title"}}}),
        ),
        (
            json!({"enters": "doing"}),
            json!({"link": "project", "set": {"stage": "started"}}),
        ),
        (
            json!({"enters": "doing"}),
            json!({"link": "project", "transition": "active"}),
        ),
    ]);
    let own = json!({"title": "Fix", "projectId": "p1"});
    let run = |project: Value, task: &Value| {
        let mut host = Host::new([board(project_rules()), card(started.clone())]);
        host.put("Project", "p1", project, "planned", 1);
        host.put("Task", "t1", task.clone(), "doing", 2);
        let outcome = host.change("Task", "t1", entered(task, "todo", "doing"));
        (host, outcome)
    };
    // Seal vetoes the set of the headline: the other set and the move stand.
    let (host, outcome) = run(json!({"sealed": true, "headline": "Old"}), &own);
    assert_eq!(written(&changed(outcome)), ["Project p1"]);
    assert_eq!(
        host.own("Project", "p1"),
        json!({"sealed": true, "headline": "Old", "stage": "started"})
    );
    assert_eq!(host.status("Project", "p1"), "active");
    // Freeze vetoes the move: both sets stand.
    let (host, outcome) = run(json!({"frozen": true}), &own);
    assert_eq!(written(&changed(outcome)), ["Project p1"]);
    assert_eq!(
        host.own("Project", "p1"),
        json!({"frozen": true, "headline": "Fix", "stage": "started"})
    );
    assert_eq!(host.status("Project", "p1"), "planned");
    // The target's validation refuses the fields the set would leave.
    let (host, outcome) = run(json!({}), &json!({"title": "", "projectId": "p1"}));
    let refusal = outcome.into_result().expect_err("refused");
    assert_eq!(refusal.code, Code::InvalidInstance);
    assert_eq!(host.own("Project", "p1"), json!({}));
    assert_eq!(host.status("Project", "p1"), "planned");
}

// A board whose status StateRules holds: failed requires a stage and
// freezes the headline.
fn ruled(reactions: Value) -> TypeSpec {
    board(reactions).with(UseSpec::on_type(
        "StateRules",
        json!({"states": {"failed": {"required": ["stage"], "frozen": ["headline"]}}}),
    ))
}

/// A then that moves and sets does both as one step (#1253), on the row
/// itself and through a link, in one write of the row: a `{ field }` reads
/// the row the rule heard, and the fields are set before the move, so a
/// state that requires one finds it and one that freezes it is entered
/// with the new value.
#[test]
fn a_then_moves_and_sets_in_one_step() {
    let urgent = rules([(
        json!({"changes": {"field": "priority", "to": "urgent"}}),
        json!({"transition": "doing", "set": {"note": {"field": "title"}, "title": {"field": "note"}}}),
    )]);
    let mut host = Host::new([project(project_rules()), card(urgent)]);
    let own = json!({"title": "Fix", "note": "wip", "priority": "urgent"});
    host.put("Task", "t1", own.clone(), "todo", 1);
    let marked = || {
        update(
            image(json!({"title": "Fix", "note": "wip"}), Some(("todo", 1))),
            image(own.clone(), Some(("todo", 1))),
        )
    };
    let changes = changed(host.change("Task", "t1", marked()));
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Task".into(),
            key: "t1".into(),
            expected_version: 1,
            own: object(json!({"note": "Fix", "title": "wip"})),
            owned: [(
                "status".to_owned(),
                object(json!({"status": "doing", "enteredAt": NOW}))
            )]
            .into_iter()
            .collect(),
        }]
    );

    // Through a link, into a state that requires the one field and freezes
    // the other.
    let failed = rules([(
        json!({"enters": "failed"}),
        json!({"link": "project", "transition": "failed", "set": {
            "headline": {"field": "title"}, "stage": "broken"
        }}),
    )]);
    let mut host = Host::new([ruled(project_rules()), card(failed)]);
    host.put("Project", "p1", json!({"headline": "Old"}), "active", 1);
    let own = json!({"title": "Deploy", "projectId": "p1"});
    host.put("Task", "t1", own.clone(), "failed", 2);
    let changes = changed(host.change("Task", "t1", entered(&own, "doing", "failed")));
    assert_eq!(written(&changes), ["Project p1"]);
    assert_eq!(
        host.own("Project", "p1"),
        json!({"headline": "Deploy", "stage": "broken"})
    );
    assert_eq!(host.status("Project", "p1"), "failed");
}

/// A target a then cannot move keeps its fields too (#1253): one in the
/// state already, one with no transition to it, one that is gone, a row
/// that has moved on from the state its enters rule heard, and one a
/// `{ field }` of a linking row that is gone leaves. Two rules with one when
/// each do what they can alone.
#[test]
fn a_then_that_cannot_move_its_target_sets_nothing() {
    let fails = json!({"link": "project", "transition": "failed", "set": {"stage": "broken"}});
    let both = rules([(json!({"enters": "failed"}), fails)]);
    let own = json!({"title": "Deploy", "projectId": "p1"});
    for (status, apart) in [
        ("failed", json!({"stage": "broken"})),
        ("planned", json!({"stage": "broken"})),
    ] {
        let mut host = Host::new([board(project_rules()), card(both.clone())]);
        host.put("Project", "p1", json!({}), status, 1);
        host.put("Task", "t1", own.clone(), "failed", 2);
        let left = changed(host.change("Task", "t1", entered(&own, "doing", "failed")));
        assert!(left.rows.is_empty(), "{status}");
        // The same as two rules sets the field alone.
        let two = rules([
            (
                json!({"enters": "failed"}),
                json!({"link": "project", "set": {"stage": "broken"}}),
            ),
            (
                json!({"enters": "failed"}),
                json!({"link": "project", "transition": "failed"}),
            ),
        ]);
        let mut host = Host::new([board(project_rules()), card(two)]);
        host.put("Project", "p1", json!({}), status, 1);
        host.put("Task", "t1", own.clone(), "failed", 2);
        changed(host.change("Task", "t1", entered(&own, "doing", "failed")));
        assert_eq!(host.own("Project", "p1"), apart, "{status}");
        assert_eq!(host.status("Project", "p1"), status);
    }
    let mut host = Host::new([board(project_rules()), card(both)]);
    host.put("Task", "t1", own.clone(), "failed", 2);
    let gone = changed(host.change("Task", "t1", entered(&own, "doing", "failed")));
    assert!(gone.rows.is_empty());

    // The row itself, moved on from the state it entered.
    let started = rules([(
        json!({"enters": "doing"}),
        json!({"transition": "done", "set": {"note": "done"}}),
    )]);
    let mut host = Host::new([project(project_rules()), card(started)]);
    host.put("Task", "t1", json!({}), "failed", 3);
    let left = changed(host.change("Task", "t1", entered(&json!({}), "todo", "doing")));
    assert!(left.rows.is_empty());

    // The linking row a `{ field }` reads, gone.
    let closing = rules([(
        json!({"allTerminal": {"schema": "Task", "link": "project"}}),
        json!({"transition": "done", "set": {"headline": {"field": "title"}}}),
    )]);
    let mut host = Host::new([board(closing), card(task_rules())]);
    host.put("Project", "p1", json!({}), "active", 1);
    host.put("Task", "t2", json!({"projectId": "p1"}), "done", 2);
    let deleted = write(
        WriteKind::Delete,
        Some(image(own.clone(), Some(("doing", 1)))),
        None,
    );
    let left = changed(host.change("Task", "t1", deleted));
    assert!(written(&left).is_empty(), "{:?}", left.rows);
    assert_eq!(host.own("Project", "p1"), json!({}));
    assert_eq!(host.status("Project", "p1"), "active");
}

/// A guard's veto of the set or of the move undoes both and leaves the
/// rule's other effects standing (#1253); an update the target's validation
/// refuses, and a move the worker may not make, refuse the change.
#[test]
fn a_veto_of_either_half_of_a_then_undoes_both() {
    let started = rules([
        (
            json!({"enters": "doing"}),
            json!({"link": "project", "set": {"stage": "seen"}}),
        ),
        (
            json!({"enters": "doing"}),
            json!({"link": "project", "transition": "active", "set": {
                "headline": {"field": "title"}, "stage": "started"
            }}),
        ),
    ]);
    let run = |spec: TypeSpec, project: Value, title: &str| {
        let own = json!({"title": title, "projectId": "p1"});
        let mut host = Host::new([spec, card(started.clone())]);
        host.put("Project", "p1", project, "planned", 1);
        host.put("Task", "t1", own.clone(), "doing", 2);
        let outcome = host.change("Task", "t1", entered(&own, "todo", "doing"));
        (host, outcome)
    };
    // Nothing vetoes: both, with the other rule's set.
    let (host, outcome) = run(board(project_rules()), json!({}), "Fix");
    assert_eq!(written(&changed(outcome)), ["Project p1"]);
    assert_eq!(
        host.own("Project", "p1"),
        json!({"headline": "Fix", "stage": "started"})
    );
    assert_eq!(host.status("Project", "p1"), "active");
    // Seal vetoes the set, and Freeze the move after it: neither happens,
    // and the other rule's set stands.
    for held in ["sealed", "frozen"] {
        let (host, outcome) = run(board(project_rules()), json!({ held: true }), "Fix");
        assert_eq!(written(&changed(outcome)), ["Project p1"], "{held}");
        assert_eq!(
            host.own("Project", "p1"),
            json!({ held: true, "stage": "seen" })
        );
        assert_eq!(host.status("Project", "p1"), "planned", "{held}");
    }
    // The target's validation refuses the fields.
    let (host, outcome) = run(board(project_rules()), json!({}), "");
    let refusal = outcome.into_result().expect_err("refused");
    assert_eq!(refusal.code, Code::InvalidInstance);
    assert_eq!(host.own("Project", "p1"), json!({}));
    // The worker lacks the transition's permission.
    let mut flow = project_flow();
    flow["transitions"][0]["permission"] = json!("project:start");
    let (host, outcome) = run(with_flow(board(project_rules()), flow), json!({}), "Fix");
    let refusal = outcome.into_result().expect_err("refused");
    assert_eq!(refusal.code, Code::Forbidden);
    assert_eq!(host.own("Project", "p1"), json!({}));
}

/// A then that sets and moves is judged in the state its target leaves
/// (#1253): a field StateRules freezes there, and one whose change spends the
/// sign-offs Approvals counts for the move, leave the target as it is, where
/// two rules, the move first, do both. So does a null for a field StateRules
/// requires in the state entered, where two rules make the move alone. The
/// build refuses such a then (reactionsOneStep).
#[test]
fn a_then_whose_set_vetoes_its_move_leaves_the_target() {
    let when = json!({"enters": "doing"});
    let apart_and_as_one = |to: &str, headline: Value| {
        let moves = json!({"link": "project", "transition": to});
        let sets = json!({"link": "project", "set": {"headline": headline}});
        let both = json!({"link": "project", "transition": to, "set": {"headline": headline}});
        [
            rules([(when.clone(), moves), (when.clone(), sets)]),
            rules([(when.clone(), both)]),
        ]
    };
    let run = |spec: &TypeSpec, reactions: Value, from: &str| {
        let own = json!({"title": "Fix", "projectId": "p1"});
        let mut host = Host::new([spec.clone(), card(reactions)]);
        host.put("Project", "p1", json!({"headline": "Broke"}), from, 1);
        host.put("Task", "t1", own.clone(), "doing", 2);
        host.memory.sub_rows.insert(
            ("Project".to_owned(), "p1".to_owned()),
            vec![SubRow::new(
                "0000000001",
                object(json!({"state": "done", "subject": "ann", "at": 1})),
            )],
        );
        changed(host.change("Task", "t1", entered(&own, "todo", "doing")));
        (host.status("Project", "p1"), host.own("Project", "p1"))
    };

    // failed freezes the headline, which reopening clears.
    let mut flow = project_flow();
    flow["transitions"][1] = json!({"from": "failed", "to": "active"});
    flow["outcomes"] = json!({"done": "success", "cancelled": "neutral"});
    let frozen = with_flow(ruled(project_rules()), flow.clone());
    let [apart, one] = apart_and_as_one("active", Value::Null);
    assert_eq!(
        run(&frozen, apart, "failed"),
        ("active".to_owned(), json!({}))
    );
    assert_eq!(
        run(&frozen, one, "failed"),
        ("failed".to_owned(), json!({"headline": "Broke"}))
    );

    // active requires the headline, which the set has cleared as it moves.
    let required = with_flow(board(project_rules()), flow).with(UseSpec::on_type(
        "StateRules",
        json!({"states": {"active": {"required": ["headline"]}}}),
    ));
    let [apart, one] = apart_and_as_one("active", Value::Null);
    assert_eq!(
        run(&required, apart, "failed"),
        ("active".to_owned(), json!({"headline": "Broke"}))
    );
    assert_eq!(
        run(&required, one, "failed"),
        ("failed".to_owned(), json!({"headline": "Broke"}))
    );

    // done is gated, and any change spends its sign-offs.
    let gate = json!({"count": 1, "permission": "project:sign", "excludeCreator": false});
    let gated = board(project_rules()).with(UseSpec::on_type(
        "Approvals",
        json!({"gates": {"done": gate}}),
    ));
    let [apart, one] = apart_and_as_one("done", json!({"field": "title"}));
    assert_eq!(
        run(&gated, apart, "active"),
        ("done".to_owned(), json!({"headline": "Fix"}))
    );
    assert_eq!(
        run(&gated, one, "active"),
        ("active".to_owned(), json!({"headline": "Broke"}))
    );
}

/// Both halves of a then count among the rules on the row itself (#1253):
/// its move among the states they go round, and its set among the sets that
/// set one another off. A circle that leaves the rule by its move alone is
/// the states' to judge.
#[test]
fn both_halves_of_a_then_count_in_the_circles() {
    let flow = json!({
        "states": ["open", "held"],
        "transitions": [{"from": "open", "to": "held"}, {"from": "held", "to": "open"}]
    });
    assert_eq!(
        rule(&with_flow(
            card(rules([
                (
                    json!({"enters": "open"}),
                    json!({"transition": "held", "set": {"flagged": true}})
                ),
                (json!({"enters": "held"}), json!({"transition": "open"}))
            ])),
            flow
        )),
        "its rules on the instance itself move it round the states open, held, open for ever"
    );
    assert_eq!(
        rule(&card(rules([
            (
                json!({"enters": "doing"}),
                json!({"transition": "done", "set": {"note": "x"}})
            ),
            (
                json!({"changes": {"field": "note"}}),
                json!({"transition": "doing"})
            )
        ]))),
        "its rules on the instance itself set one another off for ever: rule 1, rule 2, rule 1"
    );
    // A rule with no to hears its own move, which leaves it in the state.
    let any = rules([(
        json!({"changes": {"field": "status"}}),
        json!({"transition": "dropped", "set": {"flagged": true}}),
    )]);
    assert!(define(&card(any)).is_ok());
    // A then with each still sets alone.
    assert_eq!(
        rule(&board(rules([(
            json!({"enters": "done"}),
            json!({"each": {"schema": "Task", "link": "project"}, "transition": "done", "set": {"note": "x"}})
        )]))),
        "rule 1: then.each names the rows a set writes, and the then moves: a then with each sets their fields"
    );
}

/// The write a set makes is an update of its target's own fields, which
/// the target's change queue carries as any write of the row: the target's
/// own rules hear it.
#[test]
fn a_sets_write_is_heard_by_the_targets_own_rules() {
    let started = rules([(
        json!({"enters": "doing"}),
        json!({"link": "project", "set": {"stage": "started"}}),
    )]);
    let staged = rules([(
        json!({"changes": {"field": "stage", "to": "started"}}),
        json!({"transition": "active"}),
    )]);
    let mut host = Host::new([board(staged), card(started)]);
    host.put("Project", "p1", json!({}), "planned", 1);
    let own = json!({"projectId": "p1"});
    host.put("Task", "t1", own.clone(), "doing", 2);
    let changes = changed(host.change("Task", "t1", entered(&own, "todo", "doing")));
    assert_eq!(
        set_of(&changes),
        ("Project p1".to_owned(), json!({"stage": "started"}))
    );
    assert_eq!(host.status("Project", "p1"), "planned");
    // The project's queue hands its rules the write the set made.
    let heard = update(
        image(json!({}), Some(("planned", 1))),
        image(json!({"stage": "started"}), Some(("planned", 1))),
    );
    let moved = changed(host.change("Project", "p1", heard));
    assert_eq!(written(&moved), ["Project p1"]);
    assert_eq!(host.status("Project", "p1"), "active");
}

/// A field the target lacks, and a field the heard row lacks, are defects
/// at run time: the build checks what reads another type, and a run finds
/// what a later version changed.
#[test]
fn a_field_the_target_or_the_heard_row_lacks_is_a_defect() {
    let started = rules([(
        json!({"enters": "doing"}),
        json!({"link": "project", "set": {"headline": "x"}}),
    )]);
    let mut host = Host::new([project(project_rules()), card(started)]);
    host.put("Project", "p1", json!({}), "planned", 1);
    let own = json!({"projectId": "p1"});
    host.put("Task", "t1", own.clone(), "doing", 2);
    let refusal = host
        .change("Task", "t1", entered(&own, "todo", "doing"))
        .into_result()
        .expect_err("a defect");
    assert_eq!(refusal.code, Code::BehaviorError);
    assert_eq!(
        refusal.message,
        "behavior Reactions: a rule sets headline of Project p1, which is not a field of Project (name)"
    );
    let failed = rules([(
        json!({"anyTerminal": {"schema": "Task", "link": "project", "outcomes": ["failure"]}}),
        json!({"set": {"headline": {"field": "summary"}}}),
    )]);
    let mut host = Host::new([board(failed), task(task_rules())]);
    host.put("Project", "p1", json!({}), "active", 1);
    host.put("Task", "t1", own.clone(), "failed", 2);
    let refusal = host
        .change("Task", "t1", entered(&own, "doing", "failed"))
        .into_result()
        .expect_err("a defect");
    assert_eq!(refusal.code, Code::BehaviorError);
    assert_eq!(
        refusal.message,
        "behavior Reactions: a rule sets headline of Project p1 to field summary of Task, which has no such field (title, priority, project)"
    );
}

/// A set on the row itself, and a { field } of the row an enters or a
/// changes rule heard, name the type's own fields, a relation by its name;
/// a field anchor's field is its behavior's. What a then's link points at,
/// and the linking type a terminal rule heard, are the build's to check. A
/// then that sets reads no status. A then with each sets, names no link
/// and, on the type itself, a link to it; a { next } on the row itself
/// sets a to-one relation of it (#818).
#[test]
fn a_set_is_held_to_the_types_own_fields_at_define() {
    let fields = "title, priority, project, note, points, flagged, owner, reviewer";
    let doing = |then: Value| card(rules([(json!({"enters": "doing"}), then)]));
    assert_eq!(
        rule(&doing(json!({"set": {"colour": "red"}}))),
        format!("rule 1: then.set names colour, which is not a field of Task ({fields})")
    );
    assert_eq!(
        rule(&doing(json!({"set": {"status": "done"}}))),
        "rule 1: then.set names status, which is behavior Workflow's field: only its operations change it"
    );
    assert_eq!(
        rule(&doing(json!({"set": {"projectId": "p1"}}))),
        format!("rule 1: then.set names projectId, which is not a field of Task ({fields})")
    );
    assert_eq!(
        rule(&doing(json!({"set": {"note": {"field": "colour"}}}))),
        format!(
            "rule 1: then.set.note reads field colour, which is not a field of Task ({fields})"
        )
    );
    assert_eq!(
        rule(&doing(json!({"set": {"note": {"field": "status"}}}))),
        "rule 1: then.set.note reads field status, which is behavior Workflow's field: a set reads an own field of the instance the rule heard"
    );
    assert_eq!(
        rule(&doing(json!({"link": "parent", "set": {"note": "x"}}))),
        "rule 1: then.link parent is not a to-one relation of Task (project, owner, reviewer)"
    );
    // Through a link the target's fields are the build's, and the heard
    // row is still the row itself.
    assert!(define(&doing(json!({"link": "project", "set": {"anything": 1}}))).is_ok());
    assert_eq!(
        rule(&doing(
            json!({"link": "project", "set": {"headline": {"field": "colour"}}})
        )),
        format!(
            "rule 1: then.set.headline reads field colour, which is not a field of Task ({fields})"
        )
    );
    // A terminal rule heard a row of another type.
    assert!(define(&board(rules([(
        json!({"allTerminal": {"schema": "Task", "link": "project"}}),
        json!({"set": {"headline": {"field": "anything"}}})
    )])))
    .is_ok());
    // A then that sets reads no status, so a type with several Workflows
    // names none for it.
    let several = card(rules([(
        json!({"changes": {"field": "priority"}}),
        json!({"set": {"flagged": true}}),
    )]))
    .with(UseSpec::on_field("phase", "Workflow", task_flow()));
    assert!(define(&several).is_ok());
    // A then with each sets the rows it names, which no link names too,
    // and their fields, and the type each names, are the build's.
    assert!(define(&board(rules([(
        json!({"enters": "done"}),
        json!({"each": {"schema": "Task", "link": "project", "unfinished": true}, "set": {"project": {"next": {"by": "name", "within": "lead"}}, "anything": 1}})
    )])))
    .is_ok());
    assert_eq!(
        rule(&board(rules([(
            json!({"enters": "done"}),
            json!({"each": {"schema": "Task", "link": "project"}, "transition": "done"})
        )]))),
        "rule 1: then.each names the rows a set writes, and the then moves: a then with each sets their fields"
    );
    assert_eq!(
        rule(&board(rules([(
            json!({"enters": "done"}),
            json!({"each": {"schema": "Task", "link": "project"}, "link": "lead", "set": {"note": "x"}})
        )]))),
        "rule 1: then.each and then.link lead each name the rows a then writes: a then names one"
    );
    assert_eq!(
        rule(&doing(
            json!({"each": {"schema": "Task", "link": "project"}, "set": {"note": "x"}})
        )),
        "rule 1: then.each names link project of Task, which has no such link to Task"
    );
    // A { next } on the row itself sets a to-one relation of it, whose
    // type's fields are the build's but for one to the type itself.
    assert!(define(&doing(
        json!({"set": {"project": {"next": {"by": "name", "within": "lead"}}}})
    ))
    .is_ok());
    assert_eq!(
        rule(&doing(json!({"set": {"note": {"next": {"by": "name", "within": "owner"}}}}))),
        "rule 1: then.set.note is { next }, and note is not a to-one relation of Task: next follows the instance a relation points to"
    );
    let nested = |next: Value| {
        card(rules([(
            json!({"enters": "doing"}),
            json!({"set": {"parent": {"next": next}}}),
        )]))
        .with_field(FieldSpec::relation(
            "parentId",
            "Identity.UUID",
            "parent",
            "Task",
        ))
    };
    assert!(define(&nested(json!({"by": "points", "within": "project"}))).is_ok());
    assert_eq!(
        rule(&nested(json!({"by": "rank", "within": "project"}))),
        format!("rule 1: then.set.parent.next.by names rank, which is not a field of Task ({fields}, parent)")
    );
}

/// Rules on the row itself whose sets and moves set one another off in a
/// circle are refused: a set of a field sets off each changes rule on it
/// whose to is absent or the value set, and any when it sets a { field };
/// a move sets off the enters rule of its state.
#[test]
fn rules_on_the_row_itself_that_set_one_another_off_are_refused() {
    let circle = |rules: &str| {
        format!("its rules on the instance itself set one another off for ever: {rules}")
    };
    let note = |to: &str, set: Value| {
        (
            json!({"changes": {"field": "note", "to": to}}),
            json!({"set": {"note": set}}),
        )
    };
    // Two sets of one field, each to the value the other hears.
    assert_eq!(
        rule(&card(rules([note("a", json!("b")), note("b", json!("a"))]))),
        circle("rule 1, rule 2, rule 1")
    );
    // A set and a move.
    assert_eq!(
        rule(&card(rules([
            (
                json!({"enters": "doing"}),
                json!({"set": {"note": "started"}})
            ),
            (
                json!({"changes": {"field": "note"}}),
                json!({"transition": "doing"})
            )
        ]))),
        circle("rule 1, rule 2, rule 1")
    );
    // A { field } may hold the value the rule hears.
    assert_eq!(
        rule(&card(rules([note("a", json!({"field": "title"}))]))),
        circle("rule 1, rule 1")
    );
    // A relation is heard and set by its name.
    assert_eq!(
        rule(&card(rules([(
            json!({"changes": {"field": "owner"}}),
            json!({"set": {"owner": null}})
        )]))),
        circle("rule 1, rule 1")
    );
    // No circle: a set to another value than the one heard, a set of null
    // beside a to, a set of another field, and a set through a link.
    for rules in [
        rules([note("a", json!("b"))]),
        rules([note("a", Value::Null)]),
        rules([
            (
                json!({"changes": {"field": "note"}}),
                json!({"set": {"flagged": true}}),
            ),
            (
                json!({"changes": {"field": "flagged", "to": false}}),
                json!({"set": {"note": "x"}}),
            ),
        ]),
        rules([(
            json!({"changes": {"field": "note"}}),
            json!({"link": "project", "set": {"note": "x"}}),
        )]),
    ] {
        assert!(define(&card(rules.clone())).is_ok(), "{rules}");
    }
}

// ---- each and next (#818) ----

// A cycle's status: planned starts, active ends completed or cancelled.
fn cycle_flow() -> Value {
    json!({
        "states": ["planned", "active", "completed", "cancelled"],
        "transitions": [
            {"from": "planned", "to": "active"},
            {"from": "active", "to": "completed"},
            {"from": "planned", "to": "cancelled"}
        ],
        "outcomes": {"completed": "success", "cancelled": "neutral"}
    })
}

// An issue's status: todo starts, doing ends done or dropped; done may be
// reopened, so the Workflow names it in finished.
fn issue_flow() -> Value {
    json!({
        "states": ["todo", "doing", "review", "done", "dropped"],
        "transitions": [
            {"from": "todo", "to": "doing"},
            {"from": "doing", "to": "review"},
            {"from": "review", "to": "done"},
            {"from": "doing", "to": "dropped"}
        ],
        "outcomes": {"dropped": "neutral"},
        "finished": {"review": "success"}
    })
}

// The rule that hands a completed cycle's unfinished issues to the next
// cycle of its team.
fn hand_over() -> Value {
    rules([(
        json!({"enters": "completed"}),
        json!({
            "each": {"schema": "Issue", "link": "cycle", "unfinished": true},
            "set": {"cycle": {"next": {"by": "startsAt", "within": "team"}}, "carried": true}
        }),
    )])
}

// A cycle of a team, which starts at a time.
fn cycle(reactions: Value) -> TypeSpec {
    TypeSpec::new("Cycle")
        .with(UseSpec::on_field("status", "Workflow", cycle_flow()))
        .with(UseSpec::on_type("Reactions", reactions))
        .with_field(FieldSpec::new("name", "string"))
        .with_field(FieldSpec::new("startsAt", "Temporal.DateTime"))
        .with_field(FieldSpec::relation(
            "teamId",
            "Identity.UUID",
            "team",
            "Team",
        ))
}

// An issue, in a cycle or none, whether it was carried over.
fn issue() -> TypeSpec {
    TypeSpec::new("Issue")
        .with(UseSpec::on_field("status", "Workflow", issue_flow()))
        .with(UseSpec::on_type("Seal", None))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("carried", "boolean"))
        .with_field(FieldSpec::relation(
            "cycleId",
            "Identity.UUID",
            "cycle",
            "Cycle",
        ))
}

// issues_written lists the issues a change set wrote: a deadline's command
// writes its own row too, held to its version.
fn issues_written(changes: &ChangeSet) -> Vec<String> {
    written(changes)
        .into_iter()
        .filter(|row| row.starts_with("Issue "))
        .collect()
}

// cycles is a host with cycles, each by key, team and start, and the
// hand-over rule on them.
fn cycles(rows: &[(&str, &str, i64)]) -> Host {
    let mut host = Host::new([cycle(hand_over()), issue()]);
    for (key, team, starts) in rows {
        host.put(
            "Cycle",
            key,
            json!({"name": key, "startsAt": starts, "teamId": team}),
            "active",
            1,
        );
    }
    host
}

// issue_in puts an issue in a cycle, in a state.
fn issue_in(host: &mut Host, key: &str, cycle: &str, status: &str) {
    host.put(
        "Issue",
        key,
        json!({"title": key, "cycleId": cycle}),
        status,
        1,
    );
}

// complete runs the change of a cycle that completed, which the host
// applies.
fn complete(host: &mut Host, key: &str) -> ChangeSet {
    let own = host.own("Cycle", key);
    let mut row = host.memory.rows[&("Cycle".to_owned(), key.to_owned())].clone();
    row.owned.insert(
        "status".to_owned(),
        object(json!({"status": "completed", "enteredAt": 2})),
    );
    host.memory
        .rows
        .insert(("Cycle".to_owned(), key.to_owned()), row);
    changed(host.change("Cycle", key, entered(&own, "active", "completed")))
}

/// A completed cycle hands each of its unfinished issues to the next cycle
/// of its team, by start, in an update of each issue: not one whose status
/// has an outcome (done, dropped) or a state finished names (review), nor
/// one of another cycle; and a cycle of another team never follows.
#[test]
fn each_sets_the_unfinished_rows_that_point_here_to_the_next_row() {
    let mut host = cycles(&[
        ("c1", "t1", 100),
        ("c2", "t1", 300),
        ("c3", "t1", 200),
        ("c4", "t2", 150),
    ]);
    issue_in(&mut host, "i1", "c1", "todo");
    issue_in(&mut host, "i2", "c1", "review");
    issue_in(&mut host, "i3", "c1", "doing");
    issue_in(&mut host, "i4", "c1", "dropped");
    issue_in(&mut host, "i5", "c2", "todo");
    let changes = complete(&mut host, "c1");
    assert_eq!(written(&changes), ["Issue i1", "Issue i3"]);
    assert!(changes.deadlines.is_empty(), "no more to do");
    for (key, cycle, carried) in [
        ("i1", "c3", json!(true)),
        ("i2", "c1", Value::Null),
        ("i3", "c3", json!(true)),
        ("i4", "c1", Value::Null),
        ("i5", "c2", Value::Null),
    ] {
        let own = host.own("Issue", key);
        assert_eq!(own["cycleId"], json!(cycle), "{key}");
        assert_eq!(
            own.get("carried").cloned().unwrap_or(Value::Null),
            carried,
            "{key}"
        );
    }
}

/// The last cycle of a team has no next one, so its issues are set to no
/// cycle; of two cycles that start at once the one with the lower key comes
/// first; a cycle that starts at no time has no next one; and a cycle that
/// has moved on from completed hands nothing over.
#[test]
fn next_is_null_at_the_end_ties_go_by_key_and_a_moved_row_sets_nothing() {
    let mut host = cycles(&[("c1", "t1", 100), ("c2", "t1", 100), ("c3", "t1", 100)]);
    issue_in(&mut host, "i1", "c2", "todo");
    issue_in(&mut host, "i2", "c3", "todo");
    issue_in(&mut host, "i3", "c1", "todo");
    complete(&mut host, "c2");
    assert_eq!(host.own("Issue", "i1")["cycleId"], json!("c3"));
    complete(&mut host, "c3");
    assert_eq!(host.own("Issue", "i2")["cycleId"], Value::Null);
    // A cycle that starts at no time has no next one.
    let mut host = cycles(&[("c1", "t1", 100), ("c2", "t1", 200)]);
    let mut row = host.memory.rows[&("Cycle".to_owned(), "c1".to_owned())].clone();
    row.own.remove("startsAt");
    host.memory
        .rows
        .insert(("Cycle".to_owned(), "c1".to_owned()), row);
    issue_in(&mut host, "i1", "c1", "todo");
    complete(&mut host, "c1");
    assert_eq!(host.own("Issue", "i1")["cycleId"], Value::Null);
    // The row moved on from the state its enters rule heard.
    let mut host = cycles(&[("c1", "t1", 100), ("c2", "t1", 200)]);
    issue_in(&mut host, "i1", "c1", "todo");
    let own = host.own("Cycle", "c1");
    let outcome = host.change("Cycle", "c1", entered(&own, "active", "completed"));
    assert!(written(&changed(outcome)).is_empty(), "the cycle is active");
}

/// A guard's veto of one row's update leaves that row and sets the others.
#[test]
fn a_row_whose_update_a_guard_vetoes_is_left() {
    let mut host = Host::new([
        cycle(rules([(
            json!({"enters": "completed"}),
            json!({"each": {"schema": "Issue", "link": "cycle"}, "set": {"headline": "moved"}}),
        )])),
        issue().with_field(FieldSpec::new("headline", "string")),
    ]);
    host.put(
        "Cycle",
        "c1",
        json!({"name": "c1", "teamId": "t1"}),
        "active",
        1,
    );
    issue_in(&mut host, "i1", "c1", "todo");
    host.put(
        "Issue",
        "i2",
        json!({"title": "i2", "cycleId": "c1", "sealed": true}),
        "done",
        1,
    );
    let changes = complete(&mut host, "c1");
    assert_eq!(
        written(&changes),
        ["Issue i1"],
        "i2 is sealed, and without unfinished its state counts not"
    );
}

/// A command writes 200 rows at most: with more to do the rule arms its
/// deadline on the row, due at once, whose command goes on from the last
/// key written, the rows it reads paged past the core's page, until none
/// is left.
#[test]
fn each_writes_200_rows_a_command_and_goes_on_from_a_deadline() {
    let mut host = cycles(&[("c1", "t1", 100), ("c2", "t1", 200)]);
    let total = LINKED_PAGE + 20;
    for i in 0..total {
        issue_in(
            &mut host,
            &format!("i{i:04}"),
            "c1",
            if i % 2 == 0 { "todo" } else { "done" },
        );
    }
    let unfinished = total.div_ceil(2);
    let mut moved = 0;
    let mut changes = complete(&mut host, "c1");
    let mut commands = 1;
    loop {
        let rows = issues_written(&changes).len();
        assert!(rows <= 200, "{rows} rows in one command");
        moved += rows;
        let Some(armed) = changes.deadlines.first() else {
            break;
        };
        let superschematic_rules::DeadlineChange::Arm {
            use_id,
            name,
            at,
            payload,
            ..
        } = armed
        else {
            panic!("an arm: {armed:?}");
        };
        assert_eq!((name.as_str(), *at), ("each-1", NOW), "due at once");
        assert_eq!(payload["rule"], json!(1));
        let spec = host.memory.specs["Cycle"].clone();
        let command = Command::new(
            worker(),
            NOW,
            Action::Deadline {
                key: "c1".to_owned(),
                use_id: use_id.clone(),
                name: name.clone(),
                at: *at,
                payload: payload.clone(),
            },
        )
        .with_request(format!("d{commands}"));
        changes = changed(host.core.drive(&spec, &command, &mut host.memory));
        host.memory.apply(&changes);
        commands += 1;
        assert!(commands < 10, "it ends");
    }
    assert_eq!(moved, unfinished);
    assert_eq!(commands, unfinished.div_ceil(200));
    let left = host
        .memory
        .rows
        .iter()
        .filter(|((name, _), row)| name == "Issue" && row.own["cycleId"] == json!("c1"))
        .count();
    assert_eq!(left, total - unfinished, "the done issues stay");
}

/// A deadline of a rule the config no longer holds as an each, and one of
/// a cycle that moved on, does nothing.
#[test]
fn a_deadline_whose_rule_no_longer_holds_does_nothing() {
    let mut host = cycles(&[("c1", "t1", 100), ("c2", "t1", 200)]);
    issue_in(&mut host, "i1", "c1", "todo");
    let deadline = |host: &mut Host, rule: usize| {
        let spec = host.memory.specs["Cycle"].clone();
        let command = Command::new(
            worker(),
            NOW,
            Action::Deadline {
                key: "c1".to_owned(),
                use_id: "Reactions".to_owned(),
                name: format!("each-{rule}"),
                at: NOW,
                payload: json!({"rule": rule, "after": "i0"}),
            },
        )
        .with_request("d1");
        changed(host.core.drive(&spec, &command, &mut host.memory))
    };
    // c1 is active, not completed.
    assert!(issues_written(&deadline(&mut host, 1)).is_empty());
    // No rule 2.
    assert!(issues_written(&deadline(&mut host, 2)).is_empty());
    let mut row = host.memory.rows[&("Cycle".to_owned(), "c1".to_owned())].clone();
    row.owned.insert(
        "status".to_owned(),
        object(json!({"status": "completed", "enteredAt": 2})),
    );
    host.memory
        .rows
        .insert(("Cycle".to_owned(), "c1".to_owned()), row);
    assert_eq!(issues_written(&deadline(&mut host, 1)), ["Issue i1"]);
}

/// A { next } on the row itself, or through a link, follows the row its
/// relation points at; with unfinished, a type with no Workflow is a
/// defect.
#[test]
fn next_on_the_row_itself_and_a_type_without_workflow_for_unfinished() {
    let mut host = Host::new([
        cycle(rules([(
            json!({"enters": "completed"}),
            json!({"set": {"team": null}}),
        )])),
        TypeSpec::new("Issue")
            .with(UseSpec::on_field("status", "Workflow", issue_flow()))
            .with(UseSpec::on_type(
                "Reactions",
                rules([(
                    json!({"enters": "doing"}),
                    json!({"set": {"cycle": {"next": {"by": "startsAt", "within": "team"}}}}),
                )]),
            ))
            .with_field(FieldSpec::relation(
                "cycleId",
                "Identity.UUID",
                "cycle",
                "Cycle",
            )),
    ]);
    host.put(
        "Cycle",
        "c1",
        json!({"startsAt": 100, "teamId": "t1"}),
        "active",
        1,
    );
    host.put(
        "Cycle",
        "c2",
        json!({"startsAt": 200, "teamId": "t1"}),
        "active",
        1,
    );
    issue_in(&mut host, "i1", "c1", "doing");
    let own = host.own("Issue", "i1");
    let changes = changed(host.change("Issue", "i1", entered(&own, "todo", "doing")));
    assert_eq!(
        set_of(&changes),
        ("Issue i1".to_owned(), json!({"cycleId": "c2"}))
    );

    let mut host = Host::new([
        cycle(rules([(
            json!({"enters": "completed"}),
            json!({"each": {"schema": "Note", "link": "cycle", "unfinished": true}, "set": {"cycle": null}}),
        )])),
        TypeSpec::new("Note").with_field(FieldSpec::relation(
            "cycleId",
            "Identity.UUID",
            "cycle",
            "Cycle",
        )),
    ]);
    host.put(
        "Cycle",
        "c1",
        json!({"startsAt": 100, "teamId": "t1"}),
        "active",
        1,
    );
    let own = host.own("Cycle", "c1");
    let mut row = host.memory.rows[&("Cycle".to_owned(), "c1".to_owned())].clone();
    row.owned.insert(
        "status".to_owned(),
        object(json!({"status": "completed", "enteredAt": 2})),
    );
    host.memory
        .rows
        .insert(("Cycle".to_owned(), "c1".to_owned()), row);
    let refusal = host
        .change("Cycle", "c1", entered(&own, "active", "completed"))
        .into_result()
        .expect_err("a defect");
    assert!(
        refusal
            .message
            .contains("then.each names Note with unfinished, and Note does not compose Workflow"),
        "{}",
        refusal.message
    );
}

/// A restored row's status enters nothing, so no `enters` rule runs again,
/// while a rule over the rows that link to one counts the row again, once
/// (#1360).
#[test]
fn a_restore_runs_no_rule_twice_and_counts_its_row_again() {
    let core = superschematic_rules_behaviors::core().with(Freeze);
    let mut host = Soft::new(core, [project(project_rules()), task(task_rules())]);
    let who = worker();
    host.create("Project", &who, NOW, "p1", json!({"name": "Launch"}))
        .unwrap();
    for key in ["t1", "t2"] {
        host.create(
            "Task",
            &who,
            NOW,
            key,
            json!({"title": key, "projectId": "p1"}),
        )
        .unwrap();
    }
    host.call(
        "Task",
        &who,
        NOW,
        "t2",
        "status.transition",
        json!({"to": "doing"}),
    )
    .unwrap();
    let heard = |host: &mut Soft| {
        for (queued, outcome) in host.0.run_changes(&worker(), NOW + 1) {
            outcome.unwrap_or_else(|refusal| panic!("{}: {refusal:?}", queued.key));
        }
    };
    heard(&mut host);
    let status =
        |host: &Soft, type_name: &str, key: &str| host.owned(type_name, key, "status", "status");
    let entered = host.owned("Project", "p1", "status", "enteredAt");
    host.delete("Task", &who, NOW + 2, "t2").unwrap();
    heard(&mut host);
    host.restore("Task", &who, NOW + 3, "t2", json!({}))
        .unwrap();
    heard(&mut host);
    assert_eq!(status(&host, "Task", "t2"), "doing");
    assert_eq!(host.owned("Project", "p1", "status", "enteredAt"), entered);
    // t1 done alone does not finish the project while t2 is live again.
    for to in ["doing", "done"] {
        host.call(
            "Task",
            &who,
            NOW + 4,
            "t1",
            "status.transition",
            json!({"to": to}),
        )
        .unwrap();
    }
    heard(&mut host);
    assert_ne!(status(&host, "Project", "p1"), "done");
    host.call(
        "Task",
        &who,
        NOW + 5,
        "t2",
        "status.transition",
        json!({"to": "done"}),
    )
    .unwrap();
    heard(&mut host);
    assert_eq!(status(&host, "Project", "p1"), "done");
}
