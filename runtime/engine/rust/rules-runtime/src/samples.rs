//! What a plan computes with a draft's formulas (#1320): the first rows of
//! each type whose formulas it makes stale, in key order, each settled by
//! the draft's sources before anything is published.
//!
//! A row is settled as a write that left it stale settles it
//! ([`settle_sources`]): `pending`, the evaluator and `settle`, over the
//! draft's types and the tables there are. The store it is settled in
//! ([`Unwritten`]) answers the reads from the database and keeps the unit,
//! so nothing is written: no row, version, event, message or deadline. It
//! begins no transaction either, and holds no lock while a source runs.
//!
//! A sample is a read of rows. They are the ones a list by the plan's
//! caller answers, over the recorded types, and `was` is what it shows. A
//! draft names what it reads, so its author could have it read more than the
//! caller may: a field whose formula reads a secret, a type the policy
//! refuses the caller, or a row whose audience does not hold it is left
//! out, with its error, and so is each field computed from it.
//!
//! A draft's types may point at a compiled service's (#1325), so they are
//! served with what the draft borrows, and a row that inherits its audience
//! from a compiled row is held to it as a list holds it. A borrowed type has
//! no formula of the draft's and no sample, and a formula reads none: the
//! planner refuses one that does.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use serde_json::{json, Map, Value};
use superschematic_rules::formulas::{FormulaRunner, FORMULAS};
use superschematic_rules::{Caller, Code, Core, Refusal};
use superschematic_rules_handler::access::{Action, Question};
use superschematic_rules_handler::audience::{self, Reader};
use superschematic_rules_handler::document::Model;
use superschematic_rules_handler::filter::Sort;
use superschematic_rules_handler::{
    formula_reads, serve_publishing, settle_sources, Context, Declarations, DueDeadline,
    FormulaRow, Handler, Policy, QueuedChange, QueuedEvent, Reading, Request, Store, StoreAnswer,
    StoreRead, StoreWrite, StoredRow, Unit,
};

use crate::record::{self, Record, Served, Sources, StaleRows, Types};
use crate::store::RuntimeStore;

/// The most rows of a type a plan computes.
pub const MAX_SAMPLE: usize = 20;

/// Who asks for a sample, of how many rows, and what the host computes it
/// with.
pub(crate) struct Sampling<'a> {
    pub caller: &'a Caller,
    pub namespace: &'a str,
    pub rows: usize,
    pub core: &'a Core,
    pub declarations: &'a Declarations,
    pub policy: &'a Policy,
    pub formulas: Option<&'a dyn FormulaRunner>,
    /// Who settles, as after a write ([`crate::Runtime::with_runner`]).
    pub runner: &'a Caller,
    pub now: i64,
}

/// The draft a plan is of, as a publish of it would record it, with what
/// it makes stale, each entry in the plan's order, and the objects its
/// steps change.
pub(crate) struct Drafted<'a> {
    pub record: Record,
    pub stale: &'a [StaleRows],
    pub subjects: Vec<&'a str>,
}

/// The table a step changes, by its subject's path; `None` for a function,
/// an enum, a view or raw SQL.
fn table_of(subject: &str) -> Option<&str> {
    if let Some(table) = subject.strip_prefix("rls:") {
        return Some(table);
    }
    let mut path = subject.split('/');
    match path.next() {
        Some("table" | "trigger" | "role" | "row") => path.next(),
        _ => None,
    }
}

/// A type's Formulas config, and the formula fields it gives.
fn formulas_of(model: &Model) -> Option<(&Value, &Map<String, Value>)> {
    let used = model
        .uses
        .iter()
        .find(|used| used.spec.behavior == FORMULAS)?;
    let config = used.spec.config.as_ref()?;
    Some((config, config.get("fields")?.as_object()?))
}

fn gives_source(fields: &Map<String, Value>, name: &str) -> bool {
    fields
        .get(name)
        .is_some_and(|entry| entry.get("source").is_some_and(Value::is_string))
}

/// The formula fields of its own row a formula field reads.
fn own_formulas<'c>(fields: &'c Map<String, Value>, name: &str) -> impl Iterator<Item = &'c str> {
    fields
        .get(name)
        .and_then(|entry| entry.get("from"))
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .filter(|input| fields.contains_key(*input))
}

/// Whether one of the fields gives its source, or reads one that does.
fn draws_on_a_source(fields: &Map<String, Value>, stale: &[String]) -> bool {
    let mut seen: BTreeSet<&str> = BTreeSet::new();
    let mut left: Vec<&str> = stale.iter().map(String::as_str).collect();
    while let Some(name) = left.pop() {
        if gives_source(fields, name) {
            return true;
        }
        if seen.insert(name) {
            left.extend(own_formulas(fields, name));
        }
    }
    false
}

/// What a formula field reads beyond its own row, and whether the plan's
/// caller may be shown what it computes.
struct Reach {
    /// The types of the rows relations lead it to.
    linked: BTreeSet<String>,
    /// Whether it reads a secret, or a type the caller may not.
    withheld: bool,
}

/// One row of a sample.
struct Sampled {
    id: String,
    /// The row as the list answers it.
    was: Value,
    /// The formula fields its settles computed.
    computed: BTreeSet<String>,
    /// The types of which its settles read a row the caller may not.
    hidden: BTreeSet<String>,
}

/// The tables as they are, read over a draft's types or the recorded ones:
/// a store that keeps what it is told to write.
struct Unwritten<'a> {
    store: &'a mut RuntimeStore,
    types: Arc<Types>,
    /// The type sampled, and the id of the row being settled.
    type_name: &'a str,
    at: String,
    /// The rows settled so far, as their settles leave them, by id.
    settled: BTreeMap<String, StoredRow>,
    /// Those of them the caller may be shown whole, which a row reads as the
    /// row before it.
    shown: BTreeSet<String>,
    /// Whether the plan's caller may not read a row of a type.
    hides: &'a dyn Fn(&str, &StoredRow) -> bool,
    hidden: BTreeSet<String>,
}

impl Store for Unwritten<'_> {
    fn namespace(&self) -> &str {
        self.store.namespace()
    }

    fn due(&mut self, _now: i64) -> Result<Vec<DueDeadline>, Refusal> {
        Ok(Vec::new())
    }

    fn queued(&mut self) -> Result<Vec<QueuedChange>, Refusal> {
        Ok(Vec::new())
    }

    fn events(&mut self, _after: i64) -> Result<Vec<QueuedEvent>, Refusal> {
        Ok(Vec::new())
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        Ok(())
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        Ok(())
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        Ok(())
    }

    fn read(&mut self, read: &StoreRead) -> Result<StoreAnswer, Refusal> {
        let own = |type_name: &str| type_name == self.type_name;
        if let StoreRead::Row { type_name, id } = read {
            if own(type_name) && *id == self.at {
                if let Some(row) = self.settled.get(id) {
                    return Ok(StoreAnswer::Row(Some(row.clone())));
                }
            }
        }
        let mut answer = self.store.read_as(&self.types, read)?;
        let type_name = match read {
            StoreRead::Row { type_name, .. }
            | StoreRead::Rows { type_name }
            | StoreRead::Page { type_name, .. }
            | StoreRead::Holders { type_name, .. }
            | StoreRead::Linked { type_name, .. }
            | StoreRead::Holding { type_name, .. }
            | StoreRead::Matching { type_name, .. }
            | StoreRead::Neighbor { type_name, .. }
            | StoreRead::Above { type_name, .. }
            | StoreRead::Below { type_name, .. } => type_name,
            _ => return Ok(answer),
        };
        // The row before gives what the sample computed of it, as it would
        // once it is settled. What a formula reads of any other row is what
        // the row holds now.
        if let (StoreRead::Neighbor { .. }, StoreAnswer::Rows(rows)) = (read, &mut answer) {
            for row in rows.iter_mut().filter(|row| self.shown.contains(&row.id)) {
                if let Some(settled) = self.settled.get(&row.id) {
                    row.clone_from(settled);
                }
            }
        }
        let rows: Vec<&StoredRow> = match &answer {
            StoreAnswer::Row(row) => row.iter().collect(),
            StoreAnswer::Rows(rows) => rows.iter().collect(),
            StoreAnswer::Walked(rows) => rows.iter().map(|walked| &walked.row).collect(),
            _ => Vec::new(),
        };
        if rows
            .iter()
            .any(|row| !(own(type_name) && row.id == self.at) && (self.hides)(type_name, row))
        {
            self.hidden.insert(type_name.clone());
        }
        Ok(answer)
    }

    // The unit stays here: of what it writes, only the row settled is read
    // again.
    fn apply(&mut self, unit: &Unit) -> Result<bool, Refusal> {
        for write in &unit.writes {
            if let StoreWrite::Update {
                type_name,
                id,
                expected,
                data,
                owned,
            } = write
            {
                if type_name == self.type_name && *id == self.at {
                    let row = StoredRow {
                        id: id.clone(),
                        version: expected + 1,
                        data: data.clone(),
                        owned: owned.clone(),
                    };
                    self.settled.insert(id.clone(), row);
                }
            }
        }
        Ok(true)
    }
}

/// What a sample of a type is given with: the recorded type whose table
/// holds the rows, and the draft's.
struct Trial<'a> {
    sampling: &'a Sampling<'a>,
    recorded: Arc<Types>,
    draft: Arc<Types>,
    reader: Option<Reader>,
}

/// The column that holds a field of a type, by the field's name.
fn column_of<'s>(served: &'s Served, field: &str) -> Option<&'s str> {
    if served.table.key.field == field {
        return Some(&served.table.key.column);
    }
    let (_, column) = served.own.iter().find(|(own, _)| own.name == field)?;
    Some(&column.column)
}

/// Whether the draft reads each field a recorded type has too from the
/// column that holds it. A layout the planner writes does, where no step
/// changes the table; one a publish is given may not.
fn reads_the_same_columns(draft: &Served, recorded: &Served) -> bool {
    let same = |field: &str| {
        let column = column_of(draft, field);
        column.is_none() || column == column_of(recorded, field)
    };
    same(&recorded.model.key.name) && recorded.own.iter().all(|(field, _)| same(&field.name))
}

impl Trial<'_> {
    /// The recorded type whose table a type of the draft reads.
    fn recorded_of(&self, type_name: &str) -> Option<&Served> {
        let table = &self.draft.types.get(type_name)?.table.table;
        self.recorded
            .types
            .values()
            .find(|served| served.table.table == *table)
    }

    /// Whether the policy lets the plan's caller read a recorded type.
    fn may_read(&self, type_name: &str) -> bool {
        let Sampling {
            caller,
            policy,
            core,
            ..
        } = self.sampling;
        policy.allows(
            &Question::new(caller, Action::Read, type_name)
                .in_namespace(self.sampling.namespace.to_owned()),
            core.matcher(),
        )
    }

    /// Whether a row of a type of the draft is one the caller may not read,
    /// by the recorded type's audience over the columns it is kept in.
    fn hides(&self, type_name: &str, row: &StoredRow) -> bool {
        let (Some(draft), Some(recorded)) =
            (self.draft.types.get(type_name), self.recorded_of(type_name))
        else {
            return true;
        };
        !(audience::reads(&recorded.model, row, self.reader.as_ref())
            && reads_the_same_columns(draft, recorded))
    }

    /// Whether a sample keeps a field of a type of the draft from the
    /// caller: one that is secret as the database records it or as the draft
    /// gives it, one of a type the caller may not read, and one the draft
    /// reads from another column than the recorded field of its name.
    fn keeps(&self, type_name: &str, field: &str) -> bool {
        let shown = |served: &Served| {
            served.model.key.name == field
                || served.model.field(field).is_some_and(|field| !field.secret)
        };
        let (Some(draft), Some(recorded)) =
            (self.draft.types.get(type_name), self.recorded_of(type_name))
        else {
            return true;
        };
        !(shown(draft)
            && shown(recorded)
            && column_of(draft, field) == column_of(recorded, field)
            && self.may_read(&recorded.model.name))
    }

    fn reach(&self, model: &Model, config: &Value, field: &str) -> Reach {
        let mut reach = Reach {
            linked: BTreeSet::new(),
            withheld: self.keeps(&model.name, field),
        };
        for read in formula_reads(&self.draft.models, model, config, field) {
            // A type the documents have no table for gives no row.
            let Some(on) = self.draft.models.get(&read.type_name) else {
                continue;
            };
            let audience = || {
                self.recorded_of(&on.name)
                    .is_some_and(|recorded| recorded.model.audience.is_some())
            };
            reach.withheld |= self.keeps(&on.name, &read.field)
                // What a row holds picks it, so the draft's author would
                // learn of a row by naming it: a build refuses the formula.
                || (read.row == FormulaRow::Picked && self.reader.is_some() && audience());
            if read.row == FormulaRow::Linked {
                reach.linked.insert(read.type_name);
            }
        }
        reach
    }

    fn context(&self, caller: &Caller) -> Context {
        Context::new(
            caller.clone(),
            self.sampling.now,
            uuid::Uuid::new_v4().to_string(),
            uuid::Uuid::new_v4().as_u128(),
        )
        .with_namespace(self.sampling.namespace.to_owned())
    }

    fn handler(&self) -> Handler<'_> {
        Handler::new(self.sampling.core, self.sampling.declarations)
            .with_policy(self.sampling.policy)
            .with_reading(Reading::Queries)
    }

    /// The first rows of a recorded type in key order, as a list by the
    /// plan's caller answers them; `None` for a type it may not list.
    fn listed(
        &self,
        store: &mut RuntimeStore,
        model: &Model,
    ) -> Result<Option<Vec<Sampled>>, Refusal> {
        let list = Request::List {
            type_name: model.name.clone(),
            filter: Value::Null,
            sort: vec![Sort {
                field: model.key.name.clone(),
                desc: false,
            }],
            limit: Some(self.sampling.rows),
            cursor: None,
            deleted: false,
        };
        let mut unwritten = Unwritten {
            store,
            types: Arc::clone(&self.recorded),
            type_name: &model.name,
            at: String::new(),
            settled: BTreeMap::new(),
            shown: BTreeSet::new(),
            hides: &|_, _| false,
            hidden: BTreeSet::new(),
        };
        let context = self.context(self.sampling.caller);
        let page =
            match serve_publishing(&self.handler(), &mut unwritten, &list, &context)?.response {
                Ok(page) => page,
                Err(refusal) if refusal.code == Code::Forbidden => return Ok(None),
                Err(refusal) => return Err(refusal),
            };
        let items = page.get("items").and_then(Value::as_array);
        Ok(Some(
            items
                .into_iter()
                .flatten()
                .filter_map(|item| {
                    Some(Sampled {
                        id: item.get(&model.key.name)?.as_str()?.to_owned(),
                        was: item.clone(),
                        computed: BTreeSet::new(),
                        hidden: BTreeSet::new(),
                    })
                })
                .collect(),
        ))
    }

    /// The rows of a type of the draft settled by its sources, each `{key,
    /// fields}`, by the recorded type that holds them now; `None` for a type
    /// the caller may not list.
    fn rows(
        &self,
        store: &mut RuntimeStore,
        model: &Model,
        recorded: &Model,
    ) -> Result<Option<Value>, Refusal> {
        let (Some((config, fields)), Some(formulas)) = (formulas_of(model), self.sampling.formulas)
        else {
            return Ok(None);
        };
        let Some(mut rows) = self.listed(store, recorded)? else {
            return Ok(None);
        };
        let reaches: BTreeMap<&str, Reach> = fields
            .keys()
            .map(|field| (field.as_str(), self.reach(model, config, field)))
            .collect();
        let hides = |type_name: &str, row: &StoredRow| self.hides(type_name, row);
        let mut unwritten = Unwritten {
            store,
            types: Arc::clone(&self.draft),
            type_name: &model.name,
            at: String::new(),
            settled: BTreeMap::new(),
            shown: BTreeSet::new(),
            hides: &hides,
            hidden: BTreeSet::new(),
        };
        let handler = self.handler().with_formulas(formulas, self.sampling.runner);
        let running = config
            .get("before")
            .and_then(Value::as_object)
            .is_some_and(|before| !before.is_empty());
        // A row that reads the row before it settles again once that one
        // has, however the keys order them, so a running total runs down the
        // rows of the sample: at most a row further each time around.
        for _ in 0..=rows.len() {
            let mut moved = false;
            for row in &mut rows {
                unwritten.at.clone_from(&row.id);
                let answer = settle_sources(
                    &handler,
                    &mut unwritten,
                    (&model.name, &row.id),
                    &self.context(self.sampling.runner),
                )?;
                row.hidden.append(&mut unwritten.hidden);
                let Some(answer) = answer else {
                    continue;
                };
                let computed = computed_by(&answer);
                moved |= !computed.is_empty();
                row.computed.extend(computed);
                let withheld = withheld(fields, &reaches, row);
                if withheld.is_empty() {
                    unwritten.shown.insert(row.id.clone());
                } else {
                    unwritten.shown.remove(&row.id);
                }
            }
            if !(running && moved) {
                break;
            }
        }
        let sampled = rows.iter().map(|row| {
            let withheld = withheld(fields, &reaches, row);
            let computed: Map<String, Value> = fields
                .keys()
                .filter(|field| {
                    gives_source(fields, field)
                        && row.computed.contains(*field)
                        && !withheld.contains(field.as_str())
                })
                .filter_map(|field| {
                    let settled = unwritten.settled.get(&row.id);
                    Some((field.clone(), outcome(settled?, field, row.was.get(field))))
                })
                .collect();
            json!({"key": row.id, "fields": computed})
        });
        Ok(Some(sampled.collect()))
    }
}

/// The fields a settle computed: the ones it settled or failed, and the ones
/// whose value it was offered and found settled by the same inputs.
fn computed_by(answer: &Value) -> BTreeSet<String> {
    let listed = |member: &str| {
        answer
            .get(member)
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
    };
    let fresh = listed("skipped")
        .filter(|skipped| {
            skipped
                .get("reason")
                .is_some_and(|reason| reason == "fresh")
        })
        .filter_map(|skipped| skipped.get("field"));
    listed("settled")
        .chain(listed("failed"))
        .chain(fresh)
        .filter_map(Value::as_str)
        .map(str::to_owned)
        .collect()
}

/// The fields computed of a row that its caller is not shown: each that
/// reads a secret, a type or a row it may not, and each computed from one of
/// them.
fn withheld<'c>(
    fields: &'c Map<String, Value>,
    reaches: &BTreeMap<&str, Reach>,
    row: &Sampled,
) -> BTreeSet<&'c str> {
    let mut withheld: BTreeSet<&str> = BTreeSet::new();
    loop {
        let more: Vec<&str> = fields
            .keys()
            .map(String::as_str)
            .filter(|field| row.computed.contains(*field) && !withheld.contains(field))
            .filter(|field| {
                reaches
                    .get(field)
                    .is_none_or(|reach| reach.withheld || !reach.linked.is_disjoint(&row.hidden))
                    || own_formulas(fields, field).any(|input| withheld.contains(input))
            })
            .collect();
        if more.is_empty() {
            return withheld;
        }
        withheld.extend(more);
    }
}

/// What a settle left of a formula field: the error it recorded, or the
/// value, null for none, beside the one the row holds now.
fn outcome(row: &StoredRow, field: &str, was: Option<&Value>) -> Value {
    let error = row
        .owned
        .get(FORMULAS)
        .and_then(|owned| owned.get("settled")?.get(field)?.get("error"))
        .filter(|error| !error.is_null());
    if let Some(error) = error {
        return json!({ "error": error });
    }
    let mut given = Map::new();
    let value = row.data.get(field).cloned().unwrap_or(Value::Null);
    given.insert("value".into(), value);
    if let Some(was) = was.filter(|was| !was.is_null()) {
        given.insert("was".into(), was.clone());
    }
    Value::Object(given)
}

/// Adds to each of a plan's `stale` entries whose formulas give a source,
/// or read one that does, what the draft computes of the type's first rows
/// (`samples`), or why it computes none (`samplesSkipped`). An entry of a
/// type the caller may not list stays as it is.
///
/// It holds no lock, so a deploy of the compiled service beside the
/// published one may land while it reads, and it then reads again.
pub(crate) fn sample(
    store: &mut RuntimeStore,
    sampling: &Sampling<'_>,
    drafted: &Drafted<'_>,
    entries: &mut Value,
) -> Result<(), Refusal> {
    let sampled = store.overtaking(|store| {
        let mut sampled = entries.clone();
        add_samples(store, sampling, drafted, &mut sampled)?;
        Ok(store.beside_holds()?.then_some(sampled))
    })?;
    *entries = sampled;
    Ok(())
}

fn add_samples(
    store: &mut RuntimeStore,
    sampling: &Sampling<'_>,
    drafted: &Drafted<'_>,
    entries: &mut Value,
) -> Result<(), Refusal> {
    let wanted = |rows: &StaleRows, models: &BTreeMap<String, Model>| {
        rows.used.use_id == FORMULAS
            && models
                .get(&rows.type_name)
                .and_then(formulas_of)
                .is_some_and(|(_, fields)| draws_on_a_source(fields, &rows.used.fields))
    };
    if !drafted
        .stale
        .iter()
        .any(|rows| rows.used.use_id == FORMULAS)
    {
        return Ok(());
    }
    store.refresh()?;
    // The draft is served as its publish serves it, and refused as that is.
    let sources = match sampling.formulas {
        Some(formulas) => Sources::Checked(formulas),
        None => Sources::Refused,
    };
    let beside = store.beside(drafted.record.layout.borrowed.as_ref())?;
    let draft = record::serve(
        &drafted.record,
        sampling.core,
        sampling.declarations,
        sources,
        beside,
    )?;
    let trial = Trial {
        sampling,
        recorded: store.types(),
        draft: Arc::new(draft),
        reader: Reader::of(sampling.caller),
    };
    let changed: BTreeSet<&str> = drafted
        .subjects
        .iter()
        .filter_map(|subject| table_of(subject))
        .collect();
    for (at, rows) in drafted.stale.iter().enumerate() {
        if !wanted(rows, &trial.draft.models) {
            continue;
        }
        let Some(served) = trial.draft.types.get(&rows.type_name) else {
            continue;
        };
        let model = &served.model;
        let (member, answer) = match skipped(&trial, model, &rows.table, &changed) {
            Some(why) => ("samplesSkipped", Value::from(why)),
            None => {
                let Some(recorded) = trial.recorded_of(&model.name) else {
                    continue;
                };
                match trial.rows(store, model, &recorded.model) {
                    Ok(Some(samples)) => ("samples", samples),
                    Ok(None) => continue,
                    // A settle runs the type's other behaviors too, which
                    // may read what a step of the plan makes.
                    Err(refusal)
                        if refusal.code == Code::Internal && !drafted.subjects.is_empty() =>
                    {
                        (
                            "samplesSkipped",
                            Value::from("the draft does not run before the plan's steps do"),
                        )
                    }
                    Err(refusal) => return Err(refusal),
                }
            }
        };
        if let Some(Value::Object(entry)) = entries.get_mut(at) {
            entry.insert(member.into(), answer);
        }
    }
    Ok(())
}

/// Why the draft of a type runs over no row before its plan is applied: a
/// step changes the type's own table, or one its formulas read.
fn skipped(
    trial: &Trial<'_>,
    model: &Model,
    recorded: &str,
    changed: &BTreeSet<&str>,
) -> Option<String> {
    let table = |type_name: &str| {
        let served = trial.draft.types.get(type_name)?;
        Some(served.table.table.as_str())
    };
    let own = [Some(recorded), table(&model.name)];
    if let Some(table) = own
        .into_iter()
        .flatten()
        .find(|table| changed.contains(table))
    {
        return Some(format!("the plan changes the table {table}"));
    }
    let (config, fields) = formulas_of(model)?;
    fields
        .keys()
        .flat_map(|field| formula_reads(&trial.draft.models, model, config, field))
        .filter_map(|read| table(&read.type_name))
        .find(|table| changed.contains(table))
        .map(|table| format!("the plan changes the table {table}, which a formula reads"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_steps_subject_names_the_table_it_changes() {
        for (subject, table) in [
            ("table/line", Some("line")),
            ("table/line/column/total", Some("line")),
            ("table/line/index/line_total", Some("line")),
            ("trigger/line/line_version", Some("line")),
            ("role/line/reader", Some("line")),
            ("row/line/1", Some("line")),
            ("rls:line", Some("line")),
            ("function/line", None),
            ("enum/Line", None),
            ("rawSql/line", None),
            ("view/reports.line", None),
        ] {
            assert_eq!(table_of(subject), table, "{subject}");
        }
    }

    #[test]
    fn a_field_draws_on_a_source_it_gives_or_reads_down_its_chain() {
        let fields = json!({
            "subtotal": {"from": ["quantity"], "source": "row => row.quantity"},
            "taxed": {"from": ["subtotal"], "function": "lines.taxed"},
            "total": {"from": ["taxed", "total"], "function": "lines.total"},
            "margin": {"from": ["cost"], "function": "lines.margin"}
        });
        let fields = fields.as_object().expect("the fields");
        let draws = |names: &[&str]| {
            let names: Vec<String> = names.iter().map(|name| (*name).to_owned()).collect();
            draws_on_a_source(fields, &names)
        };
        assert!(draws(&["subtotal"]));
        assert!(draws(&["total"]));
        assert!(draws(&["margin", "taxed"]));
        assert!(!draws(&["margin"]));
        assert!(!draws(&[]));
    }
}
