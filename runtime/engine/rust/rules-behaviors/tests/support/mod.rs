//! The host the tests of the ported behaviors share: a source
//! in memory that keeps rows, their sub-table rows and the deadlines the
//! core arms, as a table's adapter keeps them, and the define, command and
//! read helpers each file's cases are written with.

#![allow(dead_code)]

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{Map, Value};
use superschematic_rules::{
    key_of, merge_patch, Action, Answer, Caller, ChangeSet, Command, Core, DeadlineChange,
    KeyedRow, LinkedRows, OutboxEvent, Outcome, ReadRequest, Refusal, Row, RowWrite, SharedRow,
    SharedRowChange, Source, SubRow, SubRowChange, TypeSpec,
};

pub const START: i64 = 1_000_000;

// ---- the source ----

/// Rows, their sub-table rows and the deadlines armed on them, by row key;
/// one type's.
#[derive(Default)]
pub struct Memory {
    pub rows: BTreeMap<String, Row>,
    /// By row key, use id, table and key.
    pub sub_rows: BTreeMap<(String, String, String, String), Map<String, Value>>,
    /// By row key, use id and name: the time it falls due.
    pub armed: BTreeMap<(String, String, String), i64>,
    /// The rows of the uses' shared tables (D103's step 4), by use id,
    /// table and key, which no row's delete takes.
    pub shared: BTreeMap<(String, String, String), SharedRow>,
    /// Rows of other types, by type and key, and their specs, which a
    /// rule that reads another type's rows reads (Revisions' evidence).
    pub others: BTreeMap<(String, String), Row>,
    /// The type `rows` are of, for a rule that reads its own table's rows
    /// (Ordered's neighbors, #1316): a read of that type's rows answers
    /// them. Without it such a read answers `others` alone.
    pub own_type: Option<String>,
    pub specs: BTreeMap<String, TypeSpec>,
    /// The rows a read as the command's caller answers none of
    /// ([`ReadRequest::row_as_caller`]), by type and key: those a host's
    /// access rules keep from the caller.
    pub kept: BTreeSet<(String, String)>,
    /// The permissions each subject holds now, which a permissions read
    /// answers (D200); a subject absent here is one the host cannot answer
    /// for.
    pub permissions: BTreeMap<String, Vec<String>>,
    /// The events the change sets applied emitted, in order (D104).
    pub events: Vec<OutboxEvent>,
    /// The permissions each Agent's agent role grants now, which a
    /// permissions read's agents are answered from (#625).
    pub agent_permissions: BTreeMap<String, Vec<String>>,
    /// The conditions of the sub-table reads it answered by a condition
    /// (#588), each with its table, in order. It answers every row
    /// whatever the condition, as a host may: the core keeps those that
    /// meet it.
    pub conditions: Vec<(String, Value)>,
    /// The key field of each sub-table it answers a page of (#1360), by the
    /// table's name, as a host that reads in SQL does: the rows the page
    /// asks for alone, and a count by a condition that may test the key.
    pub pages: BTreeMap<String, String>,
    /// The pages and the counts it answered of those tables, in order, each
    /// with how many rows or what count it answered (#1260).
    pub asked: Vec<(ReadRequest, usize)>,
    /// The reads across a type's rows it answered, in order: a read of the
    /// rows themselves and a read of one row's neighbor (#1316), which
    /// tells a rule that reads two rows from one that reads the group.
    pub across: Vec<ReadRequest>,
}

impl Source for Memory {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::Row {
                type_name,
                key,
                as_caller,
                write: false,
                deleted: false,
            } => {
                let named = (type_name.clone(), key.clone());
                if *as_caller && self.kept.contains(&named) {
                    return Ok(Answer::Row(None));
                }
                Ok(Answer::Row(
                    self.others
                        .get(&named)
                        .or_else(|| self.rows.get(key))
                        .cloned(),
                ))
            }
            ReadRequest::Spec { type_name } => Ok(Answer::Spec(self.specs.get(type_name).cloned())),
            ReadRequest::HasRows { .. } => Ok(Answer::HasRows(!self.rows.is_empty())),
            ReadRequest::SubRows {
                key,
                use_id,
                table,
                condition,
                ..
            } => {
                if let Some(condition) = condition {
                    self.conditions.push((
                        table.clone(),
                        serde_json::to_value(condition).unwrap_or_default(),
                    ));
                }
                let rows = self.table(key, use_id, table);
                let Some(key_field) = self.pages.get(table) else {
                    return Ok(Answer::SubRows(rows));
                };
                let page = request.page().unwrap_or_default();
                let rows = page.of(Some(key_field), rows);
                self.asked.push((request.clone(), rows.len()));
                Ok(Answer::SubRows(rows))
            }
            // A count of a sub-table's rows (#587): those of the row that
            // meet the condition, on the key field only in a table of
            // `pages`.
            ReadRequest::Count {
                key,
                use_id,
                table,
                condition,
                ..
            } => {
                let rows = self.table(key, use_id, table);
                let key_field = self.pages.get(table).map(String::as_str);
                let count = rows
                    .iter()
                    .filter(|row| condition.as_ref().is_none_or(|c| c.holds(key_field, row)))
                    .count();
                if key_field.is_some() {
                    self.asked.push((request.clone(), count));
                }
                Ok(Answer::Count(count as u64))
            }
            // A read across another type's rows (Recurrence's holidays,
            // D152): those of `others` whose own fields hold `equal`'s
            // values, in key order.
            ReadRequest::Rows {
                type_name,
                equal,
                after,
                limit,
                ..
            } => {
                self.across.push(request.clone());
                // A null holds for a field with no value, as a host
                // answers it.
                let holds = |row: &Row| {
                    equal.iter().all(|(field, value)| match row.own.get(field) {
                        None => value.is_null(),
                        Some(held) => held == value,
                    })
                };
                let own = self
                    .rows
                    .iter()
                    .filter(|_| self.own_type.as_deref() == Some(type_name.as_str()));
                let others = self
                    .others
                    .iter()
                    .filter(|((named, _), _)| named == type_name)
                    .map(|((_, key), row)| (key, row));
                let rows: Vec<KeyedRow> = own
                    .chain(others)
                    .filter(|(key, row)| {
                        after.as_ref().is_none_or(|after| *key > after) && holds(row)
                    })
                    .map(|(key, row)| KeyedRow::new(key.clone(), row.clone()))
                    .collect();
                let more = rows.len() > *limit;
                Ok(Answer::Linked(LinkedRows {
                    rows: rows.into_iter().take(*limit).collect(),
                    more,
                }))
            }
            // The rows of `others` of a type whose own field holds a key,
            // in key order (Approvals' requirement rows, D200).
            ReadRequest::Linked {
                type_name,
                field,
                key,
                after,
                limit,
                ..
            } => {
                let rows: Vec<KeyedRow> = self
                    .others
                    .iter()
                    .filter(|((named, row_key), row)| {
                        named == type_name
                            && after.as_ref().is_none_or(|after| row_key > after)
                            && row.own.get(field).and_then(key_of).as_deref() == Some(key.as_str())
                    })
                    .map(|((_, row_key), row)| KeyedRow::new(row_key.clone(), row.clone()))
                    .collect();
                let more = rows.len() > *limit;
                Ok(Answer::Linked(LinkedRows {
                    rows: rows.into_iter().take(*limit).collect(),
                    more,
                }))
            }
            // The row of the type next to a value in an owned field's
            // order (#1316), among `rows`, as the core's own rule finds it
            // among every row.
            ReadRequest::Neighbor {
                type_name,
                use_id,
                field,
                equal,
                value,
                side,
                except,
            } => {
                self.across.push(request.clone());
                let candidates = self
                    .rows
                    .iter()
                    .filter(|_| self.own_type.as_deref() == Some(type_name.as_str()))
                    .filter(|(key, row)| {
                        !except.contains(key)
                            && equal.iter().all(|(field, value)| match row.own.get(field) {
                                None => value.is_null(),
                                Some(held) => held == value,
                            })
                    })
                    .filter_map(|(key, row)| {
                        row.owned(use_id, field)
                            .map(|held| (key.as_str(), held, (key, row)))
                    });
                Ok(Answer::Linked(LinkedRows {
                    rows: superschematic_rules::nearest(candidates, value, *side)
                        .map(|(key, row)| KeyedRow::new(key.clone(), row.clone()))
                        .into_iter()
                        .collect(),
                    more: false,
                }))
            }
            ReadRequest::Permissions { subjects, agents } => Ok(Answer::Permissions(
                subjects
                    .iter()
                    .filter_map(|subject| {
                        self.permissions
                            .get(subject)
                            .map(|held| (subject.clone(), held.clone()))
                    })
                    .chain(agents.iter().filter_map(|agent| {
                        self.agent_permissions
                            .get(agent)
                            .map(|held| (agent.clone(), held.clone()))
                    }))
                    .collect(),
            )),
            ReadRequest::SharedRow {
                use_id, table, key, ..
            } => Ok(Answer::SharedRow(
                self.shared
                    .get(&(use_id.clone(), table.clone(), key.clone()))
                    .cloned(),
            )),
            other => Err(Refusal::internal(format!(
                "this host answers no read of this kind: {other:?}"
            ))),
        }
    }
}

impl Memory {
    /// A row's sub-table rows, in key order.
    pub fn table(&self, key: &str, use_id: &str, table: &str) -> Vec<SubRow> {
        self.sub_rows
            .iter()
            .filter(|((row, used, named, _), _)| row == key && used == use_id && named == table)
            .map(|((_, _, _, sub_key), values)| SubRow::new(sub_key.clone(), values.clone()))
            .collect()
    }

    // apply writes a change set as an adapter does: a create at version 1,
    // an update held to its version, a delete that takes the row's
    // sub-table rows and deadlines; a deadline command spends the arming it
    // ran for before the change set's own deadline changes.
    pub fn apply(&mut self, command: &Command, changes: &ChangeSet) {
        let mut deleted = Vec::new();
        for write in &changes.rows {
            let key = write.key().expect("a keyed row").to_owned();
            match write {
                RowWrite::Create { own, owned, .. } => {
                    let row = Row {
                        own: own.clone(),
                        owned: owned.clone(),
                        version: 1,
                    };
                    self.rows.insert(key, row);
                }
                RowWrite::Update {
                    expected_version,
                    owned,
                    ..
                } => {
                    let row = self.rows.get_mut(&key).expect("the row");
                    assert_eq!(row.version, *expected_version);
                    row.own = merge_patch(&row.own, &write.patch_over(&row.own));
                    for (use_id, fields) in owned {
                        let held = row.owned.entry(use_id.clone()).or_default();
                        for (field, value) in fields {
                            held.insert(field.clone(), value.clone());
                        }
                    }
                    row.version += 1;
                }
                RowWrite::Delete { .. } => {
                    self.rows.remove(&key);
                    self.sub_rows.retain(|(row, ..), _| *row != key);
                    self.armed.retain(|(row, ..), _| *row != key);
                    deleted.push(key);
                }
                other => panic!("a write this host does not take: {other:?}"),
            }
        }
        if let Action::Deadline {
            key, use_id, name, ..
        } = &command.action
        {
            self.armed
                .remove(&(key.clone(), use_id.clone(), name.clone()));
        }
        for write in &changes.sub_rows {
            let key = write.row.key.clone().expect("a keyed row");
            if deleted.contains(&key) {
                continue;
            }
            let at = (
                key,
                write.use_id.clone(),
                write.table.clone(),
                write.key.clone(),
            );
            match &write.change {
                SubRowChange::Insert { values } => {
                    assert!(!self.sub_rows.contains_key(&at), "a new row: {at:?}");
                    self.sub_rows.insert(at, present(values));
                }
                SubRowChange::Update { values } => {
                    let row = self.sub_rows.get_mut(&at).expect("the row it updates");
                    for (name, value) in values {
                        if value.is_null() {
                            row.remove(name);
                        } else {
                            row.insert(name.clone(), value.clone());
                        }
                    }
                }
                SubRowChange::Delete => {
                    assert!(self.sub_rows.remove(&at).is_some(), "the row it deletes");
                }
                other => panic!("a sub-table change this host does not take: {other:?}"),
            }
        }
        for write in &changes.shared_rows {
            let at = (write.use_id.clone(), write.table.clone(), write.key.clone());
            match &write.change {
                SharedRowChange::Insert { values } => {
                    assert!(!self.shared.contains_key(&at), "a new shared row: {at:?}");
                    self.shared
                        .insert(at, SharedRow::new(&write.key, values.clone(), 1));
                }
                SharedRowChange::Update {
                    expected_version,
                    values,
                } => {
                    let row = self.shared.get_mut(&at).expect("the shared row it updates");
                    assert_eq!(row.version, *expected_version, "{at:?}");
                    for (name, value) in values {
                        if value.is_null() {
                            row.values.remove(name);
                        } else {
                            row.values.insert(name.clone(), value.clone());
                        }
                    }
                    row.version += 1;
                }
                SharedRowChange::Delete { expected_version } => {
                    let row = self.shared.remove(&at).expect("the shared row it deletes");
                    assert_eq!(row.version, *expected_version, "{at:?}");
                }
                other => panic!("a shared-table change this host does not take: {other:?}"),
            }
        }
        for change in &changes.deadlines {
            let key = change.row().key.clone().expect("a keyed row");
            if deleted.contains(&key) {
                continue;
            }
            let arming = (key, change.use_id().to_owned(), change.name().to_owned());
            match change {
                DeadlineChange::Arm { at, .. } => {
                    self.armed.insert(arming, *at);
                }
                _ => {
                    self.armed.remove(&arming);
                }
            }
        }
        self.events.extend(changes.events.iter().cloned());
    }
}

fn present(values: &Map<String, Value>) -> Map<String, Value> {
    values
        .iter()
        .filter(|(_, value)| !value.is_null())
        .map(|(name, value)| (name.clone(), value.clone()))
        .collect()
}

// ---- the host ----

/// A type's rows on a core.
pub struct Host {
    pub core: Core,
    pub spec: TypeSpec,
    pub memory: Memory,
}

impl Host {
    pub fn new(core: Core, spec: TypeSpec) -> Self {
        Host {
            core,
            spec,
            memory: Memory::default(),
        }
    }

    /// Drives a command to its outcome and applies its change set.
    pub fn run(&mut self, caller: &Caller, now: i64, action: Action) -> Outcome {
        self.run_presenting(caller, now, action, Map::new())
    }

    /// Drives a command that presents the caller's preconditions, by use id
    /// (D104), to its outcome and applies its change set.
    pub fn run_presenting(
        &mut self,
        caller: &Caller,
        now: i64,
        action: Action,
        preconditions: Map<String, Value>,
    ) -> Outcome {
        let command = Command::new(caller.clone(), now, action)
            .with_request("r1")
            .with_preconditions(preconditions);
        let outcome = self.core.drive(&self.spec, &command, &mut self.memory);
        if let Outcome::Changed(changes) = &outcome {
            self.memory.apply(&command, changes);
        }
        outcome
    }

    pub fn create(&mut self, caller: &Caller, key: &str, own: Value) -> Outcome {
        self.run(
            caller,
            START,
            Action::Create {
                id: Some(key.to_owned()),
                own: object(own),
                params: Map::new(),
            },
        )
    }

    pub fn update(&mut self, caller: &Caller, key: &str, patch: Value) -> Outcome {
        self.update_at(caller, START, key, patch)
    }

    pub fn delete(&mut self, caller: &Caller, key: &str) -> Outcome {
        self.run(
            caller,
            START,
            Action::Delete {
                key: key.to_owned(),
            },
        )
    }

    pub fn update_at(&mut self, caller: &Caller, now: i64, key: &str, patch: Value) -> Outcome {
        self.run(
            caller,
            now,
            Action::Update {
                key: key.to_owned(),
                patch: object(patch),
                list_ops: Default::default(),
            },
        )
    }

    pub fn invoke(
        &mut self,
        caller: &Caller,
        key: &str,
        use_id: &str,
        operation: &str,
        params: Value,
    ) -> Outcome {
        self.invoke_at(caller, START, key, use_id, operation, params)
    }

    pub fn invoke_at(
        &mut self,
        caller: &Caller,
        now: i64,
        key: &str,
        use_id: &str,
        operation: &str,
        params: Value,
    ) -> Outcome {
        self.run(
            caller,
            now,
            Action::Operation {
                key: key.to_owned(),
                use_id: use_id.to_owned(),
                operation: operation.to_owned(),
                params,
            },
        )
    }

    /// Runs every deadline armed and due at a time, as the API's worker
    /// does, as the runner: what each came to.
    pub fn fall_due(&mut self, now: i64, runner: &Caller) -> Vec<(String, Outcome)> {
        let due: Vec<((String, String, String), i64)> = self
            .memory
            .armed
            .iter()
            .filter(|(_, at)| **at <= now)
            .map(|(arming, at)| (arming.clone(), *at))
            .collect();
        due.into_iter()
            .map(|((key, use_id, name), at)| {
                let outcome = self.run(
                    runner,
                    now.max(at),
                    Action::Deadline {
                        key,
                        use_id,
                        name: name.clone(),
                        at,
                        payload: Value::Null,
                    },
                );
                (name, outcome)
            })
            .collect()
    }

    pub fn row(&self, key: &str) -> &Row {
        self.memory.rows.get(key).expect("the row")
    }

    /// A row's sub-table rows, in key order.
    pub fn sub_rows(&self, key: &str, use_id: &str, table: &str) -> Vec<SubRow> {
        self.memory.table(key, use_id, table)
    }

    /// The fields a read of a row shows for a use beyond its owned columns.
    pub fn read_fields(&self, key: &str, use_id: &str, table: &str) -> Map<String, Value> {
        let mut tables = BTreeMap::new();
        tables.insert(table.to_owned(), self.sub_rows(key, use_id, table));
        self.core
            .read_fields(&self.spec, use_id, self.row(key), &tables)
            .expect("its fields")
    }

    /// The fields a read of a row at a time shows for a use beyond its
    /// owned columns (D104).
    pub fn read_fields_at(
        &self,
        key: &str,
        use_id: &str,
        table: &str,
        now: i64,
    ) -> Map<String, Value> {
        let mut tables = BTreeMap::new();
        tables.insert(table.to_owned(), self.sub_rows(key, use_id, table));
        self.core
            .read_fields_at(&self.spec, use_id, self.row(key), &tables, now)
            .expect("its fields")
    }
}

// ---- the define check ----

/// The core's define check of a type.
pub fn define(core: &Core, spec: &TypeSpec) -> Result<(), Refusal> {
    let command = Command::new(caller("alice", &[]), START, Action::Define);
    core.drive(spec, &command, &mut Memory::default())
        .into_result()
        .map(|_| ())
}

/// The reason a define refuses a behavior's config for, after the core's
/// prefix (`type <T>: behavior <B> config: `).
pub fn rule(core: &Core, spec: &TypeSpec, behavior: &str) -> String {
    let refusal = define(core, spec).expect_err("refused");
    refusal
        .message
        .strip_prefix(&format!("type {}: behavior {behavior} config: ", spec.name))
        .unwrap_or(&refusal.message)
        .to_owned()
}

/// What a define refuses a config's shape for: each issue as `<path into
/// the use's entry>: <message>`.
pub fn shape(core: &Core, spec: &TypeSpec) -> Vec<String> {
    let refusal = define(core, spec).expect_err("refused");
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

/// A schema with every description left out, at any depth: what the checks
/// implement, and nothing else.
pub fn undescribed(schema: &Value) -> Value {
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

// ---- values ----

pub fn caller(subject: &str, permissions: &[&str]) -> Caller {
    Caller::new(subject, permissions.iter().copied())
}

pub fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().expect("an object")
}

/// The change set of a command that was applied.
pub fn changed(outcome: Outcome) -> ChangeSet {
    match outcome.into_result() {
        Ok(changes) => changes,
        Err(refusal) => panic!("refused: {}", refusal.error_json()),
    }
}

/// An applied operation's result.
pub fn result(outcome: Outcome) -> Value {
    changed(outcome).result
}

/// A refusal as the engine's error JSON.
pub fn refused(outcome: Outcome) -> Value {
    match outcome.into_result() {
        Ok(changes) => panic!("not refused: {changes:?}"),
        Err(refusal) => refusal.error_json(),
    }
}

/// A refusal's veto: its code and its details, `null` for none.
pub fn veto_of(outcome: Outcome) -> (String, Value) {
    let error = refused(outcome);
    let details = &error["details"];
    (
        details["vetoCode"].as_str().unwrap_or_default().to_owned(),
        details["vetoDetails"].clone(),
    )
}
