//! The reference host over types that keep their deleted rows (#1360), for
//! the cases of what a behavior does when a soft-deleted row is restored.

#![allow(dead_code)]

use serde_json::{Map, Value};
use superschematic_rules::{
    Action, Answers, Caller, Code, Command, Core, Outcome, Refusal, Row, Step, TypeSpec, MAX_ROUNDS,
};
use superschematic_rules_testkit::{DeadlineKey, MemoryHost};

pub type Ran = Result<Value, Refusal>;

/// The reference host, every type of it soft-deletable.
pub struct Soft(pub MemoryHost);

impl Soft {
    pub fn new(core: Core, specs: impl IntoIterator<Item = TypeSpec>) -> Soft {
        let mut host = MemoryHost::new(core);
        let admin = Caller::new("admin", Vec::<String>::new());
        let mut names = Vec::new();
        for spec in specs {
            let name = spec.name.clone();
            host.define(spec, &admin, 0)
                .unwrap_or_else(|refusal| panic!("{name}: {refusal:?}"));
            host.publish(&name, &admin, 0)
                .unwrap_or_else(|refusal| panic!("{name}: {refusal:?}"));
            names.push(name);
        }
        host.store_mut().set_soft_deletes(names);
        Soft(host)
    }

    pub fn run(&mut self, type_name: &str, who: &Caller, now: i64, action: Action) -> Ran {
        self.0
            .execute(type_name, Command::new(who.clone(), now, action))
            .map(|applied| applied.changes.result.clone())
    }

    /// Drive a command without applying it, keeping the read and lock rounds
    /// in order. A lock invalidates earlier answers just as in Core::drive.
    pub fn steps(
        &self,
        type_name: &str,
        who: &Caller,
        now: i64,
        action: Action,
    ) -> (Vec<Step>, Outcome) {
        let store = self.0.store();
        let spec = store.live(type_name).expect("a published type");
        let command = Command::new(who.clone(), now, action).with_request("rounds");
        let mut answers = Answers::new();
        let mut steps = Vec::new();
        for _ in 0..MAX_ROUNDS {
            let step = self.0.core().run(spec, &command, &answers);
            match step {
                Step::Done(outcome) => return (steps, outcome),
                Step::Read(ref reads) => {
                    for read in reads {
                        answers.answer(read.clone(), store.answer(read).expect("a supported read"));
                    }
                }
                Step::Lock(ref keys) => {
                    for key in keys {
                        answers.hold(key.clone());
                    }
                }
            }
            steps.push(step);
        }
        panic!("{type_name} still waits after {MAX_ROUNDS} rounds")
    }

    pub fn create(
        &mut self,
        type_name: &str,
        who: &Caller,
        now: i64,
        key: &str,
        own: Value,
    ) -> Ran {
        self.run(
            type_name,
            who,
            now,
            Action::Create {
                id: Some(key.into()),
                own: object(own),
                params: Map::new(),
            },
        )
    }

    pub fn update(
        &mut self,
        type_name: &str,
        who: &Caller,
        now: i64,
        key: &str,
        patch: Value,
    ) -> Ran {
        self.run(
            type_name,
            who,
            now,
            Action::Update {
                key: key.into(),
                patch: object(patch),
                list_ops: Default::default(),
            },
        )
    }

    pub fn delete(&mut self, type_name: &str, who: &Caller, now: i64, key: &str) -> Ran {
        self.run(type_name, who, now, Action::Delete { key: key.into() })
    }

    pub fn restore(
        &mut self,
        type_name: &str,
        who: &Caller,
        now: i64,
        key: &str,
        patch: Value,
    ) -> Ran {
        self.run(
            type_name,
            who,
            now,
            Action::Restore {
                key: key.into(),
                patch: object(patch),
            },
        )
    }

    /// Runs `use.operation` on a row.
    pub fn call(
        &mut self,
        type_name: &str,
        who: &Caller,
        now: i64,
        key: &str,
        operation: &str,
        params: Value,
    ) -> Ran {
        let (use_id, operation) = operation.split_once('.').expect("use.operation");
        self.run(
            type_name,
            who,
            now,
            Action::Operation {
                key: key.into(),
                use_id: use_id.into(),
                operation: operation.into(),
                params,
            },
        )
    }

    pub fn row(&self, type_name: &str, key: &str) -> Row {
        self.0
            .store()
            .row(type_name, key)
            .unwrap_or_else(|| panic!("{type_name} {key} is not live"))
            .as_row()
    }

    /// An owned field of a live row; null when it holds none.
    pub fn owned(&self, type_name: &str, key: &str, use_id: &str, field: &str) -> Value {
        let row = self.row(type_name, key);
        row.owned(use_id, field).cloned().unwrap_or(Value::Null)
    }

    /// A sub-table's rows of a row, live or deleted, by key.
    pub fn sub_rows(
        &self,
        type_name: &str,
        key: &str,
        use_id: &str,
        table: &str,
    ) -> Vec<(String, Map<String, Value>)> {
        self.0
            .store()
            .sub_table(type_name, key, use_id, table)
            .into_iter()
            .map(|row| (row.key, row.values))
            .collect()
    }

    /// The deadlines armed on a row, each its use, its name and its time.
    pub fn armed(&self, type_name: &str, key: &str) -> Vec<(String, String, i64)> {
        self.0
            .store()
            .deadlines()
            .iter()
            .filter(|(at, _)| at.type_name == type_name && at.key == key)
            .map(|(at, armed)| (at.use_id.clone(), at.name.clone(), armed.at))
            .collect()
    }

    pub fn armed_at(&self, type_name: &str, key: &str, use_id: &str, name: &str) -> Option<i64> {
        self.0.store().armed_at(&DeadlineKey {
            type_name: type_name.into(),
            key: key.into(),
            use_id: use_id.into(),
            name: name.into(),
        })
    }

    /// Runs what is due, as a worker does; none of it may be refused.
    /// Answers the names that ran, in order.
    pub fn fall_due(&mut self, now: i64) -> Vec<String> {
        let runner = Caller::new("runner", Vec::<String>::new());
        self.0
            .run_due(now, &runner)
            .into_iter()
            .map(|(at, outcome)| {
                outcome.unwrap_or_else(|refusal| panic!("{at:?}: {refusal:?}"));
                at.name
            })
            .collect()
    }

    /// The kinds of the events written so far.
    pub fn events(&self) -> Vec<String> {
        self.0
            .store()
            .outbox()
            .iter()
            .map(|entry| entry.event.kind.clone())
            .collect()
    }
}

pub fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().expect("an object")
}

/// The code and the details of a veto.
pub fn vetoed(outcome: Ran) -> (String, Value) {
    let refusal = outcome.expect_err("a veto");
    assert_eq!(refusal.code, Code::Vetoed, "{refusal:?}");
    let written = serde_json::to_value(&refusal).expect("a refusal is JSON");
    let details = &written["details"];
    (
        details["vetoCode"].as_str().unwrap_or_default().to_owned(),
        details["vetoDetails"].clone(),
    )
}
