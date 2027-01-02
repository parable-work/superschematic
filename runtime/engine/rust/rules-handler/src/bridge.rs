//! The development layout as a host of the core reads it (D117): one
//! command of the core run over the store's rows, its reads answered from
//! the reads the bridge asks of the store, its locks held, and its change
//! set written as the store's writes. It is the reference host's mapping
//! (`superschematic-rules-testkit`'s `Store`), pure: a row is its id, its
//! version, its own fields as one JSON object and its owned fields as
//! another; a sub-table row sits in its behavior's shared sub-table, keyed
//! by type, id, use, table and key; a row of a use's shared table, kept for
//! the type's table as a whole (D103's step 4), sits in the store's shared
//! table, keyed by type, use, table and key, with a version of its own; a
//! deadline, an event and a heard write are rows of the store's deadlines,
//! event queue and change queue.
//!
//! The bridge asks a store for a row by its id, every row of a type, a
//! row's rows of a sub-table, every row's rows of a sub-table, a shared
//! table's row by its key and a deadline's arming; it answers the core's linked, holding and table reads
//! from every row of the type, in id order by code point, so a store learns
//! no rule. A host runs each command in one transaction that holds the
//! store's one writer from its start, so every lock the core asks for is
//! held as it asks, and the core's answers are its reads.

use std::borrow::Cow;
use std::collections::{BTreeMap, BTreeSet};

use serde_json::{Map, Value};
use superschematic_rules::ids::UUID_TYPES;
use superschematic_rules::{
    key_of, merge_patch, Action, Answer, Answers, Caller, ChangeSet, Command, Core, DeadlineChange,
    IndexedReads, KeyedRow, LinkedRows, Outcome, ReadRequest, Refusal, Row, RowChange, RowImage,
    RowWrite, SharedRowChange, Step, SubRowChange, TableRef, TypeSpec, WriteKind, MAX_ROUNDS,
};
use superschematic_rules_behaviors::subjects::canonical_subject;

use crate::access::DEFAULT_NAMESPACE;
use crate::audience::{self, Need, Reach, Reader};
use crate::document::Model;
use crate::store::{Reading, StoreAnswer, StoreAnswers, StoreRead, StoreWrite, StoredRow};
use crate::values::same;
use crate::walk;

/// The own fields a delete stamps on the row it keeps, and a restore clears
/// (#1360).
pub const DELETE_STAMPS: [&str; 2] = ["deletedAt", "deletedBy"];

/// What one run of a command over the store came to.
#[derive(Clone, Debug, PartialEq)]
pub enum Ran {
    /// The store reads it needs before it goes on.
    Read(Vec<StoreRead>),
    /// The core's refusal, or the host's own (a deadline no longer armed).
    Refused(Refusal),
    /// The change set and the writes that apply it.
    Changed(Box<Changed>),
}

/// A change set as the store applies it.
#[derive(Clone, Debug, PartialEq)]
pub struct Changed {
    /// The core's change set, each create's key filled in.
    pub changes: ChangeSet,
    /// The writes that apply it, in the order the store applies them.
    pub writes: Vec<StoreWrite>,
    /// Each row it writes as the writes leave it, by type and id, in the
    /// change set's order: `None` for a row it deletes or finds gone.
    pub rows: Vec<(String, String, Option<StoredRow>)>,
}

/// How a host holds a row's own fields to its type when a row write of
/// the change set sets them: the type, the own fields as the row held them
/// (`None` for a create, `Some` for an update), and the fields or merge
/// patch the core wrote; the fields as the write leaves them, in their
/// stored form, or its refusal. A create (`Cx::create_row`, D149), an
/// update's patch, and an operation's write of its row's own fields
/// (`Cx::update`, D103's step 4) all come through it.
pub type OwnFields<'a> = dyn Fn(
        &str,
        Option<&Map<String, Value>>,
        &Map<String, Value>,
    ) -> Result<Map<String, Value>, Refusal>
    + 'a;

/// A command's run over the store: the core, every type's live version by
/// name (what a call on another type's row binds), the types whose writes
/// a behavior hears, each of whose writes queues a change, and how a row
/// write's own fields are held to their type ([`OwnFields`]; `None` merges
/// each patch as the core wrote it).
pub struct Bridge<'a> {
    pub core: &'a Core,
    pub specs: &'a BTreeMap<String, TypeSpec>,
    pub hearing: &'a BTreeSet<String>,
    pub own: Option<&'a OwnFields<'a>>,
    /// Whether the command's caller may read a type, which cross-type
    /// behavior reads (`Row`, `Linked`, `Holding`, `Rows`, `HasRows`,
    /// `SubRows`) and namespace operations (`Composing`) are held to; every
    /// type when `None`.
    pub readable: Option<&'a Readable<'a>>,
    /// How the bridge asks the store for linked, holding, and matching row
    /// reads: full-table scans (`Reading::Rows`) or targeted store queries
    /// (`Reading::Queries`).
    pub reading: Reading,
    /// The types whose deleted rows the store keeps, for a restore or a
    /// purge (#1360): none for a store that removes what a delete deletes.
    pub keeps: &'a BTreeSet<String>,
    /// The active namespace for refusals; empty reads as `default`.
    pub namespace: &'a str,
    /// Which of the core's reads are held to the caller's audience (D156);
    /// none when `None`, as a store whose types declare no audience and the
    /// `system` caller have it.
    pub holds: Option<Holds<'a>>,
}

/// How the core's reads are held to the audience of the rows they read. The
/// core reads every row, as it does on a compiled server, so a behavior's
/// own rules see what they decide on; a read it makes as the caller
/// (`as_caller`: Rollups' values, a Comments block's reference, what
/// Evidence cites; `RowsAsCaller`: Pool's `pick`) answers the rows the
/// caller may read, and so do the reads of a command whose answer names
/// rows it was not asked about ([`Held`]).
pub struct Holds<'a> {
    pub reader: &'a Reader,
    /// Every type's live version, whose audience a read of it is held to.
    pub models: &'a BTreeMap<String, Model>,
    pub held: Held,
}

/// Which reads of a command are held to the caller, beside those it makes
/// as the caller.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Held {
    /// No other: a command on one row, which the caller was held to first.
    AsCaller,
    /// Those of the command's own type: an operation of the table, whose
    /// answer names its rows (Aliased's `resolve`, Calendar's
    /// `findAvailability`).
    Table,
    /// Every one: an operation of the namespace.
    Every,
}

impl Holds<'_> {
    // of is the reader a read of a type is held to, if it is.
    fn of(&self, own: &TypeSpec, type_name: &str, as_caller: bool) -> Option<&Reader> {
        let held = as_caller
            || match self.held {
                Held::AsCaller => false,
                Held::Table => own.name == type_name,
                Held::Every => true,
            };
        (held && self.model(type_name).is_some()).then_some(self.reader)
    }

    // model is a type's version, when its rows are held to the reader.
    fn model(&self, type_name: &str) -> Option<&Model> {
        self.models
            .get(type_name)
            .filter(|model| audience::holds(model, Some(self.reader)))
    }

    // reaches is whether the caller reaches a row of a type as a read needs.
    fn reaches(&self, type_name: &str, row: &StoredRow, need: &Need) -> bool {
        self.model(type_name).is_none_or(|model| {
            audience::reach(model, &row.data, Some(self.reader), need) == Reach::Held
        })
    }
}

/// Whether the command's caller may read a type, by its name.
pub type Readable<'a> = dyn Fn(&str) -> bool + 'a;

/// A stored row as the core reads it.
pub fn core_row(row: &StoredRow) -> Row {
    Row {
        own: row.data.clone(),
        owned: row.owned.clone(),
        version: row.version,
    }
}

/// A stored row's image as a change trigger writes it: its own and owned
/// fields, a field with no value absent.
pub fn image(row: &StoredRow) -> RowImage {
    let present = |fields: &Map<String, Value>| -> Map<String, Value> {
        fields
            .iter()
            .filter(|(_, value)| !value.is_null())
            .map(|(name, value)| (name.clone(), value.clone()))
            .collect()
    };
    RowImage {
        own: present(&row.data),
        owned: row
            .owned
            .iter()
            .map(|(use_id, fields)| (use_id.clone(), present(fields)))
            .filter(|(_, fields)| !fields.is_empty())
            .collect(),
    }
}

/// Owned fields with others set on them, a null clearing one, and a use
/// left with none dropped.
pub fn set_owned(
    held: &BTreeMap<String, Map<String, Value>>,
    owned: &BTreeMap<String, Map<String, Value>>,
) -> BTreeMap<String, Map<String, Value>> {
    let mut out = held.clone();
    for (use_id, fields) in owned {
        let slot = out.entry(use_id.clone()).or_default();
        for (field, value) in fields {
            if value.is_null() {
                slot.shift_remove(field);
            } else {
                slot.insert(field.clone(), value.clone());
            }
        }
    }
    out.retain(|_, fields| !fields.is_empty());
    out
}

/// The stored row of a type by its id, from a read of it or of every row
/// of the type: `Some(None)` when the store has none of the id, `None` when
/// the bridge has asked neither.
pub fn row_of<'b>(
    answers: &'b StoreAnswers,
    type_name: &str,
    id: &str,
) -> Option<Option<&'b StoredRow>> {
    let read = StoreRead::Row {
        type_name: type_name.to_owned(),
        id: id.to_owned(),
    };
    if let Some(StoreAnswer::Row(row)) = answers.get(&read) {
        return Some(row.as_ref());
    }
    rows_of(answers, type_name).map(|rows| rows.iter().find(|row| row.id == id))
}

// Only the live rows shown by this view can answer point reads of the
// command's type. A page says nothing about keys it did not include, or
// about reads of the whole table.
fn view_row<'a>(
    answers: &'a StoreAnswers,
    shown: &BTreeMap<&str, &'a StoredRow>,
    own: &TypeSpec,
    type_name: &str,
    id: &str,
) -> Option<Option<&'a StoredRow>> {
    if type_name == own.name {
        if let Some(row) = shown.get(id) {
            return Some(Some(*row));
        }
    }
    row_of(answers, type_name, id)
}

/// Every stored row of a type, when the bridge has asked for them.
pub fn rows_of<'b>(answers: &'b StoreAnswers, type_name: &str) -> Option<&'b [StoredRow]> {
    match answers.get(&StoreRead::Rows {
        type_name: type_name.to_owned(),
    }) {
        Some(StoreAnswer::Rows(rows)) => Some(rows),
        _ => None,
    }
}

/// The deleted row of a type the store keeps, by its id, from a read of it
/// or from a walk that reached it: `Some(None)` when the store keeps none,
/// `None` when no answer says (#1360).
pub(crate) fn kept_row_of<'b>(
    answers: &'b StoreAnswers,
    type_name: &str,
    id: &str,
) -> Option<Option<&'b StoredRow>> {
    let read = StoreRead::Deleted {
        type_name: type_name.to_owned(),
        id: id.to_owned(),
    };
    match answers.get(&read) {
        Some(StoreAnswer::Row(row)) => Some(row.as_ref()),
        _ => None,
    }
}

/// The rows the walks of a run reached, by type and id: the live ones, or
/// the ones a delete kept. A row a command takes along (#1360) was read by a
/// walk alone.
pub(crate) fn walked(answers: &StoreAnswers, kept: bool) -> BTreeMap<(&str, &str), &StoredRow> {
    let mut rows = BTreeMap::new();
    for (read, answer) in &answers.reads {
        let type_name = match read {
            StoreRead::Above { type_name, .. } if !kept => type_name,
            StoreRead::Below {
                type_name, deleted, ..
            } if *deleted == kept => type_name,
            _ => continue,
        };
        if let StoreAnswer::Walked(found) = answer {
            rows.extend(
                found
                    .iter()
                    .map(|walked| ((type_name.as_str(), walked.row.id.as_str()), &walked.row)),
            );
        }
    }
    rows
}

/// A deleted row as a restore starts from it, its delete's stamps gone.
pub(crate) fn unstamped(row: &StoredRow) -> StoredRow {
    let mut live = row.clone();
    for stamp in DELETE_STAMPS {
        live.data.shift_remove(stamp);
    }
    live
}

// held_equal is whether an own field holds a value as a read across a
// table compares it: an absent field and a null are one value, two numbers
// equal by value, a UUID field's strings in either form, anything else by
// its JSON.
fn held_equal(held: Option<&Value>, value: &Value, uuid: bool) -> bool {
    let held = held.filter(|held| !held.is_null());
    match (held, value) {
        (None, Value::Null) => true,
        (None, _) | (Some(_), Value::Null) => false,
        (Some(Value::String(held)), Value::String(value)) if uuid => {
            canonical_subject(held) == canonical_subject(value)
        }
        (Some(held), value) => same(held, value),
    }
}

// same_key is whether two keys name one row: the same text, or one UUID in
// its two written forms.
fn same_key(a: &str, b: &str) -> bool {
    a == b
        || matches!(
            (crate::values::uuid_of(a), crate::values::uuid_of(b)),
            (Some(a), Some(b)) if a == b
        )
}

// page is one page of keyed rows past `after`, at most `limit`, and whether
// more follow.
fn page(rows: Vec<KeyedRow>, after: Option<&str>, limit: usize) -> LinkedRows {
    let mut rows: Vec<KeyedRow> = rows
        .into_iter()
        .filter(|row| after.is_none_or(|after| row.key.as_str() > after))
        .take(limit.saturating_add(1))
        .collect();
    let more = rows.len() > limit;
    rows.truncate(limit);
    LinkedRows { rows, more }
}

impl Bridge<'_> {
    // reader is who a read of a type's rows is held to, for the store's
    // query; none for a read of every row.
    fn reader(&self, own: &TypeSpec, type_name: &str, as_caller: bool) -> Option<Reader> {
        self.holds
            .as_ref()
            .and_then(|holds| holds.of(own, type_name, as_caller))
            .cloned()
    }

    // sees is whether a read of a type answers a row: every one for a read
    // that is held to no one.
    fn sees(&self, own: &TypeSpec, type_name: &str, as_caller: bool, row: &StoredRow) -> bool {
        self.reaches(own, type_name, (as_caller, false), row)
    }

    // reaches is whether a read of a type answers a row, `write` a read of
    // the rows the caller may write (#1360).
    fn reaches(
        &self,
        own: &TypeSpec,
        type_name: &str,
        (as_caller, write): (bool, bool),
        row: &StoredRow,
    ) -> bool {
        let need = if write { Need::Write } else { Need::Read };
        self.holds.as_ref().is_none_or(|holds| {
            holds.of(own, type_name, as_caller).is_none() || holds.reaches(type_name, row, &need)
        })
    }

    // walk answers a walk of a type's rows (#1360): from every live row for
    // a store that reads rows, and by the store's own statement for one that
    // answers queries. A store that keeps no deleted row has none to walk.
    fn walk(
        &self,
        own: &TypeSpec,
        request: &ReadRequest,
        answers: &StoreAnswers,
        ask: &mut dyn FnMut(StoreRead),
    ) -> Option<LinkedRows> {
        let (type_name, field, key, depth) = match request {
            ReadRequest::Above {
                type_name,
                field,
                key,
                depth,
                ..
            }
            | ReadRequest::Below {
                type_name,
                field,
                key,
                depth,
                ..
            } => (type_name, field, key, *depth),
            _ => return None,
        };
        let (after, limit, as_caller, write, deleted) = match request {
            ReadRequest::Below {
                after,
                limit,
                as_caller,
                write,
                deleted,
                ..
            } => (after.as_ref(), Some(*limit), *as_caller, *write, *deleted),
            ReadRequest::Above { as_caller, .. } => (None, None, *as_caller, false, false),
            _ => return None,
        };
        if self.spec_of(own, type_name).is_none() || (deleted && !self.keeps.contains(type_name)) {
            return Some(LinkedRows::default());
        }
        let found: Vec<(u32, &StoredRow)> = match self.reading {
            Reading::Rows => {
                let Some(rows) = rows_of(answers, type_name) else {
                    ask(StoreRead::Rows {
                        type_name: type_name.clone(),
                    });
                    return None;
                };
                let walked = match limit {
                    Some(_) => walk::below(rows, field, key, depth, after),
                    None => walk::above(rows, field, key, depth),
                };
                walked
                    .into_iter()
                    .filter(|(_, row)| self.reaches(own, type_name, (as_caller, write), row))
                    .collect()
            }
            Reading::Queries => {
                let reader = self.reader(own, type_name, as_caller);
                let read = match limit {
                    Some(limit) => StoreRead::Below {
                        type_name: type_name.clone(),
                        field: field.clone(),
                        key: key.clone(),
                        depth,
                        after: after.cloned(),
                        limit: limit.saturating_add(1),
                        reader,
                        write,
                        deleted,
                    },
                    None => StoreRead::Above {
                        type_name: type_name.clone(),
                        field: field.clone(),
                        key: key.clone(),
                        depth,
                        reader,
                    },
                };
                match answers.get(&read) {
                    Some(StoreAnswer::Walked(rows)) => rows
                        .iter()
                        .map(|walked| (walked.depth, &walked.row))
                        .collect(),
                    _ => {
                        ask(read);
                        return None;
                    }
                }
            }
        };
        let limit = limit.unwrap_or(usize::MAX);
        Some(LinkedRows {
            more: found.len() > limit,
            rows: found
                .into_iter()
                .take(limit)
                .map(|(depth, row)| KeyedRow::new(row.id.clone(), core_row(row)).at_depth(depth))
                .collect(),
        })
    }

    // hidden is whether the row a read of its sub-tables names is one the
    // read is not answered for; `None` while the store has not answered
    // the row, which `ask` then asks.
    fn hidden(
        &self,
        own: &TypeSpec,
        type_name: &str,
        id: &str,
        answers: &StoreAnswers,
        shown: &BTreeMap<&str, &StoredRow>,
        ask: &mut dyn FnMut(StoreRead),
    ) -> Option<bool> {
        if self.reader(own, type_name, false).is_none() {
            return Some(false);
        }
        match view_row(answers, shown, own, type_name, id) {
            Some(row) => Some(!row.is_some_and(|row| self.sees(own, type_name, false, row))),
            None => {
                ask(StoreRead::Row {
                    type_name: type_name.to_owned(),
                    id: id.to_owned(),
                });
                None
            }
        }
    }

    fn spec_of<'s>(&'s self, own: &'s TypeSpec, type_name: &str) -> Option<&'s TypeSpec> {
        if own.name == type_name {
            return Some(own);
        }
        self.specs.get(type_name)
    }

    fn check_readable(
        &self,
        own: &TypeSpec,
        caller: &Caller,
        type_name: &str,
    ) -> Result<(), Refusal> {
        if type_name != own.name && self.readable.is_some_and(|readable| !readable(type_name)) {
            let namespace = if self.namespace.is_empty() {
                DEFAULT_NAMESPACE
            } else {
                self.namespace
            };
            return Err(Refusal::forbidden(format!(
                "{} may not read {type_name} in namespace {namespace}",
                caller.subject
            )));
        }
        Ok(())
    }

    /// The core's answer to one of its reads, from the store's answers;
    /// `Ok(None)` with the store reads it needs pushed onto `need`.
    fn answer(
        &self,
        own: &TypeSpec,
        caller: &Caller,
        request: &ReadRequest,
        answers: &StoreAnswers,
        shown: &BTreeMap<&str, &StoredRow>,
        need: &mut IndexedReads<StoreRead>,
    ) -> Result<Option<Answer>, Refusal> {
        let mut ask = |read: StoreRead| need.push_unique(read);
        Ok(match request {
            ReadRequest::Row {
                type_name,
                key,
                as_caller,
                write,
                deleted,
            } => {
                if *as_caller {
                    // A caller-scoped reference cannot distinguish a hidden
                    // row from a missing one, even if a prior read cached it.
                    if self.readable.is_some_and(|readable| !readable(type_name)) {
                        return Ok(Some(Answer::Row(None)));
                    }
                } else {
                    self.check_readable(own, caller, type_name)?;
                }
                if *deleted && !self.keeps.contains(type_name) {
                    return Ok(Some(Answer::Row(None)));
                }
                let found = if *deleted {
                    kept_row_of(answers, type_name, key)
                } else {
                    view_row(answers, shown, own, type_name, key)
                };
                match found {
                    Some(row) => Some(Answer::Row(
                        row.filter(|row| self.reaches(own, type_name, (*as_caller, *write), row))
                            .map(core_row),
                    )),
                    None => {
                        let (type_name, id) = (type_name.clone(), key.clone());
                        ask(if *deleted {
                            StoreRead::Deleted { type_name, id }
                        } else {
                            StoreRead::Row { type_name, id }
                        });
                        None
                    }
                }
            }
            ReadRequest::HasRows { type_name } => {
                self.check_readable(own, caller, type_name)?;
                if let Some(rows) = rows_of(answers, type_name) {
                    return Ok(Some(Answer::HasRows(!rows.is_empty())));
                }
                match self.reading {
                    Reading::Rows => {
                        ask(StoreRead::Rows {
                            type_name: type_name.clone(),
                        });
                        None
                    }
                    Reading::Queries => {
                        let read = StoreRead::Matching {
                            type_name: type_name.clone(),
                            equal: Map::new(),
                            after: None,
                            limit: 1,
                            reader: self.reader(own, type_name, false),
                        };
                        match answers.get(&read) {
                            Some(StoreAnswer::Rows(rows)) => {
                                Some(Answer::HasRows(!rows.is_empty()))
                            }
                            _ => {
                                ask(read);
                                None
                            }
                        }
                    }
                }
            }
            // Another type's live version; the core never asks the command's
            // own type's.
            ReadRequest::Spec { type_name } => {
                Some(Answer::Spec(self.spec_of(own, type_name).cloned()))
            }
            // The store is asked for the page the core asks for (#1360), and
            // the core makes the page of whatever more it answers.
            ReadRequest::SubRows {
                type_name,
                key,
                use_id,
                table,
                condition,
                after,
                descending,
                limit,
                without,
            } => {
                self.check_readable(own, caller, type_name)?;
                match self.hidden(own, type_name, key, answers, shown, &mut ask) {
                    Some(false) => {}
                    Some(true) => return Ok(Some(Answer::SubRows(Vec::new()))),
                    None => return Ok(None),
                }
                let read = StoreRead::SubRows {
                    type_name: type_name.clone(),
                    id: key.clone(),
                    use_id: use_id.clone(),
                    table: table.clone(),
                    condition: condition.clone(),
                    after: after.clone(),
                    descending: *descending,
                    limit: *limit,
                    without: without.clone(),
                };
                match answers.get(&read) {
                    Some(StoreAnswer::SubRows(rows)) => Some(Answer::SubRows(rows.clone())),
                    _ => {
                        ask(read);
                        None
                    }
                }
            }
            // A count of a sub-table's rows (#587): the row's rows of the
            // table, as a sub-table read asks the store for them, counted
            // by the condition, which may test the table's key field.
            ReadRequest::Count {
                type_name,
                key,
                use_id,
                table,
                condition,
            } => {
                self.check_readable(own, caller, type_name)?;
                match self.hidden(own, type_name, key, answers, shown, &mut ask) {
                    Some(false) => {}
                    Some(true) => return Ok(Some(Answer::Count(0))),
                    None => return Ok(None),
                }
                let read = StoreRead::sub_rows(type_name, key, use_id, table);
                match answers.get(&read) {
                    Some(StoreAnswer::SubRows(rows)) => {
                        Some(Answer::Count(self.core.count_sub_rows(
                            self.spec_of(own, type_name),
                            use_id,
                            table,
                            condition.as_ref(),
                            rows,
                        )))
                    }
                    _ => {
                        ask(read);
                        None
                    }
                }
            }
            ReadRequest::Linked {
                type_name,
                field,
                key,
                after,
                limit,
                as_caller,
                ..
            } => {
                self.check_readable(own, caller, type_name)?;
                if self.spec_of(own, type_name).is_none() {
                    return Ok(Some(Answer::Linked(LinkedRows::default())));
                }
                match self.reading {
                    Reading::Rows => {
                        let Some(rows) = rows_of(answers, type_name) else {
                            ask(StoreRead::Rows {
                                type_name: type_name.clone(),
                            });
                            return Ok(None);
                        };
                        let keyed = rows
                            .iter()
                            .filter(|row| {
                                row.data.get(field).and_then(key_of).as_deref() == Some(key)
                            })
                            .map(|row| KeyedRow::new(row.id.clone(), core_row(row)))
                            .collect();
                        Some(Answer::Linked(page(keyed, after.as_deref(), *limit)))
                    }
                    Reading::Queries => {
                        let read = StoreRead::Linked {
                            type_name: type_name.clone(),
                            field: field.clone(),
                            key: key.clone(),
                            after: after.clone(),
                            limit: limit.saturating_add(1),
                            reader: self.reader(own, type_name, *as_caller),
                        };
                        match answers.get(&read) {
                            Some(StoreAnswer::Rows(rows)) => {
                                let more = rows.len() > *limit;
                                let keyed = rows
                                    .iter()
                                    .take(*limit)
                                    .map(|row| KeyedRow::new(row.id.clone(), core_row(row)))
                                    .collect();
                                Some(Answer::Linked(LinkedRows { rows: keyed, more }))
                            }
                            _ => {
                                ask(read);
                                None
                            }
                        }
                    }
                }
            }
            ReadRequest::Above { type_name, .. } | ReadRequest::Below { type_name, .. } => {
                self.check_readable(own, caller, type_name)?;
                self.walk(own, request, answers, &mut ask)
                    .map(Answer::Linked)
            }
            ReadRequest::Holding {
                type_name,
                use_id,
                field,
                value,
                after,
                limit,
            } => {
                self.check_readable(own, caller, type_name)?;
                if self.spec_of(own, type_name).is_none() {
                    return Ok(Some(Answer::Linked(LinkedRows::default())));
                }
                match self.reading {
                    Reading::Rows => {
                        let Some(rows) = rows_of(answers, type_name) else {
                            ask(StoreRead::Rows {
                                type_name: type_name.clone(),
                            });
                            return Ok(None);
                        };
                        let keyed = rows
                            .iter()
                            .filter(|row| {
                                row.owned
                                    .get(use_id)
                                    .and_then(|fields| fields.get(field))
                                    .is_some_and(|held| !held.is_null() && same(held, value))
                            })
                            .map(|row| KeyedRow::new(row.id.clone(), core_row(row)))
                            .collect();
                        Some(Answer::Linked(page(keyed, after.as_deref(), *limit)))
                    }
                    Reading::Queries => {
                        let read = StoreRead::Holding {
                            type_name: type_name.clone(),
                            use_id: use_id.clone(),
                            field: field.clone(),
                            value: value.clone(),
                            after: after.clone(),
                            limit: limit.saturating_add(1),
                            reader: self.reader(own, type_name, false),
                        };
                        match answers.get(&read) {
                            Some(StoreAnswer::Rows(rows)) => {
                                let more = rows.len() > *limit;
                                let keyed = rows
                                    .iter()
                                    .take(*limit)
                                    .map(|row| KeyedRow::new(row.id.clone(), core_row(row)))
                                    .collect();
                                Some(Answer::Linked(LinkedRows { rows: keyed, more }))
                            }
                            _ => {
                                ask(read);
                                None
                            }
                        }
                    }
                }
            }
            ReadRequest::Rows {
                type_name,
                equal,
                tables,
                after,
                limit,
            }
            | ReadRequest::RowsAsCaller {
                type_name,
                equal,
                tables,
                after,
                limit,
            } => {
                let as_caller = matches!(request, ReadRequest::RowsAsCaller { .. });
                self.check_readable(own, caller, type_name)?;
                let Some(spec) = self.spec_of(own, type_name) else {
                    return Ok(Some(Answer::Linked(LinkedRows::default())));
                };
                match self.reading {
                    Reading::Rows => {
                        let uuid_fields: BTreeSet<&str> = spec
                            .fields
                            .iter()
                            .filter(|field| UUID_TYPES.contains(&field.type_name.as_str()))
                            .map(|field| field.name.as_str())
                            .collect();
                        let mut ready = true;
                        let rows = rows_of(answers, type_name);
                        if rows.is_none() {
                            ask(StoreRead::Rows {
                                type_name: type_name.clone(),
                            });
                            ready = false;
                        }
                        let mut held: BTreeMap<&TableRef, &[crate::store::HeldSubRow]> =
                            BTreeMap::new();
                        for table in tables {
                            let read = StoreRead::TableSubRows {
                                type_name: type_name.clone(),
                                use_id: table.use_id.clone(),
                                table: table.table.clone(),
                            };
                            match answers.get(&read) {
                                Some(StoreAnswer::TableSubRows(rows)) => {
                                    held.insert(table, rows);
                                }
                                _ => {
                                    ask(read);
                                    ready = false;
                                }
                            }
                        }
                        let (Some(rows), true) = (rows, ready) else {
                            return Ok(None);
                        };
                        let keyed = rows
                            .iter()
                            .filter(|row| {
                                equal.iter().all(|(field, value)| {
                                    held_equal(
                                        row.data.get(field),
                                        value,
                                        uuid_fields.contains(field.as_str()),
                                    )
                                }) && self.sees(own, type_name, as_caller, row)
                            })
                            .map(|row| {
                                let mut keyed = KeyedRow::new(row.id.clone(), core_row(row));
                                for table in tables {
                                    let rows = held
                                        .get(table)
                                        .map(|rows| {
                                            rows.iter()
                                                .filter(|sub| sub.id == row.id)
                                                .map(|sub| sub.row.clone())
                                                .collect()
                                        })
                                        .unwrap_or_default();
                                    keyed
                                        .tables
                                        .entry(table.use_id.clone())
                                        .or_default()
                                        .insert(table.table.clone(), rows);
                                }
                                keyed
                            })
                            .collect();
                        Some(Answer::Linked(page(keyed, after.as_deref(), *limit)))
                    }
                    Reading::Queries => {
                        let read = StoreRead::Matching {
                            type_name: type_name.clone(),
                            equal: equal.clone(),
                            after: after.clone(),
                            limit: limit.saturating_add(1),
                            reader: self.reader(own, type_name, as_caller),
                        };
                        let Some(StoreAnswer::Rows(rows)) = answers.get(&read) else {
                            ask(read);
                            return Ok(None);
                        };
                        let more = rows.len() > *limit;
                        let kept = &rows[..rows.len().min(*limit)];
                        let mut ready = true;
                        let mut keyed = Vec::with_capacity(kept.len());
                        for row in kept {
                            let mut entry = KeyedRow::new(row.id.clone(), core_row(row));
                            for table in tables {
                                let sub_read = StoreRead::sub_rows(
                                    type_name,
                                    &row.id,
                                    &table.use_id,
                                    &table.table,
                                );
                                match answers.get(&sub_read) {
                                    Some(StoreAnswer::SubRows(sub_rows)) => {
                                        entry
                                            .tables
                                            .entry(table.use_id.clone())
                                            .or_default()
                                            .insert(table.table.clone(), sub_rows.clone());
                                    }
                                    _ => {
                                        ask(sub_read);
                                        ready = false;
                                    }
                                }
                            }
                            keyed.push(entry);
                        }
                        if !ready {
                            return Ok(None);
                        }
                        Some(Answer::Linked(LinkedRows { rows: keyed, more }))
                    }
                }
            }
            // The row next to a value in an owned field's order (#1316).
            // Development mode holds no index on an owned field, so it
            // finds the row among the rows of the type, which it reads to
            // answer a list too; runtime mode asks its table for the one
            // row, by the field's index.
            ReadRequest::Neighbor {
                type_name,
                use_id,
                field,
                equal,
                value,
                side,
                except,
            } => {
                self.check_readable(own, caller, type_name)?;
                let Some(spec) = self.spec_of(own, type_name) else {
                    return Ok(Some(Answer::Linked(LinkedRows::default())));
                };
                match self.reading {
                    Reading::Rows => {
                        let Some(rows) = rows_of(answers, type_name) else {
                            ask(StoreRead::Rows {
                                type_name: type_name.clone(),
                            });
                            return Ok(None);
                        };
                        let uuid_fields: BTreeSet<&str> = spec
                            .fields
                            .iter()
                            .filter(|field| UUID_TYPES.contains(&field.type_name.as_str()))
                            .map(|field| field.name.as_str())
                            .collect();
                        let candidates = rows
                            .iter()
                            .filter(|row| {
                                equal.iter().all(|(field, value)| {
                                    held_equal(
                                        row.data.get(field),
                                        value,
                                        uuid_fields.contains(field.as_str()),
                                    )
                                })
                            })
                            .filter(|row| !except.iter().any(|key| same_key(key, &row.id)))
                            .filter_map(|row| {
                                let held = row.owned.get(use_id)?.get(field)?;
                                (!held.is_null()).then_some((row.id.as_str(), held, row))
                            });
                        let found = superschematic_rules::nearest(candidates, value, *side);
                        Some(Answer::Linked(LinkedRows {
                            rows: found
                                .map(|row| KeyedRow::new(row.id.clone(), core_row(row)))
                                .into_iter()
                                .collect(),
                            more: false,
                        }))
                    }
                    Reading::Queries => {
                        let read = StoreRead::Neighbor {
                            type_name: type_name.clone(),
                            use_id: use_id.clone(),
                            field: field.clone(),
                            equal: equal.clone(),
                            value: value.clone(),
                            side: *side,
                            except: except.clone(),
                            reader: self.reader(own, type_name, false),
                        };
                        match answers.get(&read) {
                            Some(StoreAnswer::Rows(rows)) => Some(Answer::Linked(LinkedRows {
                                rows: rows
                                    .iter()
                                    .take(1)
                                    .map(|row| KeyedRow::new(row.id.clone(), core_row(row)))
                                    .collect(),
                                more: false,
                            })),
                            _ => {
                                ask(read);
                                None
                            }
                        }
                    }
                }
            }
            // A row of a use's shared table (D103's step 4): each write of
            // it is held to the version read here, so the read needs no lock.
            ReadRequest::SharedRow {
                type_name,
                use_id,
                table,
                key,
            } => {
                // A row of a shared table is no one row's, so no audience
                // says who may read it.
                if self.holds.as_ref().is_some_and(|holds| {
                    holds.held == Held::Every && holds.of(own, type_name, false).is_some()
                }) {
                    return Err(Refusal::forbidden(format!(
                        "{} may not read what {use_id} keeps of {type_name} as a whole: its rows are held to an audience",
                        caller.subject
                    )));
                }
                let read = StoreRead::SharedRow {
                    type_name: type_name.clone(),
                    use_id: use_id.clone(),
                    table: table.clone(),
                    key: key.clone(),
                };
                match answers.get(&read) {
                    Some(StoreAnswer::SharedRow(row)) => Some(Answer::SharedRow(row.clone())),
                    _ => {
                        ask(read);
                        None
                    }
                }
            }
            // The live types that compose the behavior and that the caller
            // may read, in name order (D77's primitive 3): the policy is
            // asked of each, as the engine's readable() is.
            ReadRequest::Composing { behavior } => Some(Answer::Specs(
                self.specs
                    .values()
                    .filter(|spec| spec.uses.iter().any(|entry| entry.behavior == *behavior))
                    .filter(|spec| self.readable.is_none_or(|readable| readable(&spec.name)))
                    .cloned()
                    .collect(),
            )),
            other => {
                return Err(Refusal::internal(format!(
                    "the development store answers no read of this kind: {}",
                    serde_json::to_string(other).unwrap_or_default()
                )))
            }
        })
    }

    /// Runs a command on a type, at the version `spec` is, over the store's
    /// answers: the reads it needs, its refusal, or its change set and the
    /// writes that apply it. A deadline command runs only while its
    /// deadline is armed at the time it names and not after the command's
    /// time, which it reads first, and its writes spend that arming right
    /// after the row writes (D103).
    pub fn run(&self, spec: &TypeSpec, command: &Command, answers: &StoreAnswers) -> Ran {
        let type_name = spec.name.as_str();
        if let Action::Deadline {
            key,
            use_id,
            name,
            at,
            payload,
        } = &command.action
        {
            let read = StoreRead::Armed {
                type_name: type_name.to_owned(),
                id: key.clone(),
                use_id: use_id.clone(),
                name: name.clone(),
            };
            let armed = match answers.get(&read) {
                Some(StoreAnswer::Armed(armed)) => armed,
                _ => return Ran::Read(vec![read]),
            };
            // A replacement can keep the same due time and change the payload.
            if !armed
                .as_ref()
                .is_some_and(|current| current.at == *at && current.payload == *payload)
            {
                return Ran::Refused(Refusal::not_found(format!(
                    "{type_name} {key} has no deadline {use_id}.{name} armed at {at}"
                )));
            }
            if *at > command.now {
                return Ran::Refused(Refusal::invalid_argument(format!(
                    "deadline {use_id}.{name} of {type_name} {key} falls due at {at}, after {}",
                    command.now
                )));
            }
        }
        let effective = self.effective_spec(spec);
        let bound = self.core.command(&effective, command);
        self.run_with_rows(spec, command, answers, &BTreeMap::new(), |reads| {
            bound.run(reads)
        })
    }

    /// Drive a bound command or one row of a page. A page can share parsed
    /// configs and source rows. Each row starts with fresh core answers,
    /// and the usual permissions and audience checks apply to every read.
    pub(crate) fn run_with_rows(
        &self,
        spec: &TypeSpec,
        command: &Command,
        answers: &StoreAnswers,
        shown: &BTreeMap<&str, &StoredRow>,
        round: impl Fn(&Answers) -> Step,
    ) -> Ran {
        let type_name = spec.name.as_str();
        let mut core_answers = Answers::new();
        for _ in 0..MAX_ROUNDS {
            match round(&core_answers) {
                Step::Lock(keys) => {
                    // The request's transaction holds the store's one
                    // writer from its start: every lock is held as asked,
                    // and the reads the core asks again are answered again
                    // from the same state.
                    for key in keys {
                        core_answers.hold(key);
                    }
                }
                Step::Read(requests) => {
                    let mut need = IndexedReads::default();
                    for request in requests {
                        match self.answer(
                            spec,
                            &command.caller,
                            &request,
                            answers,
                            shown,
                            &mut need,
                        ) {
                            Ok(Some(answer)) => core_answers.answer(request, answer),
                            Ok(None) => {}
                            Err(refusal) => return Ran::Refused(refusal),
                        }
                    }
                    if !need.is_empty() {
                        return Ran::Read(need.into());
                    }
                }
                Step::Done(Outcome::Refused(refusal)) => return Ran::Refused(refusal),
                Step::Done(Outcome::Changed(changes)) => {
                    return self.written(spec, command, *changes, answers)
                }
            }
        }
        Ran::Refused(Refusal::internal(format!(
            "{} of {type_name}: the run still asked for reads or locks after {MAX_ROUNDS} rounds",
            command.action.name()
        )))
    }

    /// Include the owners of approval gates that read this type.
    pub(crate) fn effective_spec<'s>(&self, spec: &'s TypeSpec) -> Cow<'s, TypeSpec> {
        let mut effective = Cow::Borrowed(spec);
        for owner in self.specs.values() {
            if owner.name == spec.name || effective.validated_by.contains(&owner.name) {
                continue;
            }
            let targets = owner.uses.iter().any(|used| {
                used.behavior == "Approvals"
                    && used
                        .config
                        .as_ref()
                        .and_then(|cfg| cfg.get("gates"))
                        .and_then(Value::as_object)
                        .is_some_and(|gates| {
                            gates.values().any(|gate| {
                                gate.get("requirementsFrom")
                                    .and_then(|from| from.get("schema"))
                                    .and_then(Value::as_str)
                                    == Some(spec.name.as_str())
                            })
                        })
            });
            if targets {
                effective.to_mut().validated_by.push(owner.name.clone());
            }
        }
        effective
    }

    fn behavior_of(&self, own: &TypeSpec, type_name: &str, use_id: &str) -> Option<String> {
        self.spec_of(own, type_name)?
            .use_of(use_id)
            .map(|(_, used)| used.behavior.clone())
    }

    // written maps a change set onto the store's writes: the rows of the
    // uses' shared tables first, so a writer that moved one moves the unit
    // before any row write; each row write, each a queued change when its
    // type's writes are heard, an operation's write of its row's own fields
    // (Cx::update, D103's step 4) merged into the row as an update's patch
    // is; a deadline command's spend of its arming; the sub-table rows, the
    // events and the deadline changes, a deleted row's sub-table rows and
    // deadlines left out, since they go with it. A row's delete leaves the
    // shared tables' rows. A deleted row the store keeps (#1360) may be armed
    // still: its delete clears its deadlines, and the arm that purges it
    // comes after. A command that removes the row whose deadline it runs
    // spends the arming first, before the row's deadlines go.
    fn written(
        &self,
        spec: &TypeSpec,
        command: &Command,
        mut changes: ChangeSet,
        answers: &StoreAnswers,
    ) -> Ran {
        name_created(spec, command, &mut changes);
        let mut writes = Vec::new();
        for shared in &changes.shared_rows {
            let change = match &shared.change {
                SharedRowChange::Insert { values } => SharedRowChange::Insert {
                    values: values
                        .iter()
                        .filter(|(_, value)| !value.is_null())
                        .map(|(name, value)| (name.clone(), value.clone()))
                        .collect(),
                },
                SharedRowChange::Update { .. } | SharedRowChange::Delete { .. } => {
                    shared.change.clone()
                }
                other => {
                    return Ran::Refused(Refusal::internal(format!(
                        "the development store takes no shared-table change of this kind: {other:?}"
                    )))
                }
            };
            writes.push(StoreWrite::SharedRow {
                type_name: shared.type_name.clone(),
                use_id: shared.use_id.clone(),
                table: shared.table.clone(),
                key: shared.key.clone(),
                change,
            });
        }
        let mut queued = Vec::new();
        let mut need = Vec::new();
        let mut now_rows: Vec<(String, String, Option<StoredRow>)> = Vec::new();
        let mut deleted: BTreeSet<(String, String)> = BTreeSet::new();
        // The deleted rows that are not there to arm a deadline on.
        let mut removed: BTreeSet<(String, String)> = BTreeSet::new();
        // Where each row's last write is among now_rows.
        let mut latest: BTreeMap<(String, String), usize> = BTreeMap::new();
        let (live, kept) = (walked(answers, false), walked(answers, true));
        let mut spend = match &command.action {
            Action::Deadline {
                key,
                use_id,
                name,
                at,
                ..
            } => Some(StoreWrite::Spend {
                type_name: spec.name.clone(),
                id: key.clone(),
                use_id: use_id.clone(),
                name: name.clone(),
                at: *at,
            }),
            _ => None,
        };
        let removes = |write: &RowWrite| {
            matches!(write, RowWrite::Delete { .. } | RowWrite::Purge { .. })
                && write.type_name() == spec.name
                && write.key() == command.action.key()
        };
        if changes.rows.iter().any(removes) {
            writes.extend(spend.take());
        }
        let actor = (!command.caller.subject.is_empty()).then(|| command.caller.subject.clone());
        let at = command.now;
        for write in &changes.rows {
            let type_name = write.type_name().to_owned();
            let Some(id) = write.key().map(str::to_owned) else {
                return Ran::Refused(Refusal::invalid_argument(format!(
                    "a create of {type_name} reached the store without a key"
                )));
            };
            let place = (type_name.clone(), id.clone());
            let held: Option<StoredRow> = match latest.get(&place) {
                Some(index) => now_rows.get(*index).and_then(|(_, _, row)| row.clone()),
                None => row_of(answers, &type_name, &id)
                    .flatten()
                    .or_else(|| live.get(&(type_name.as_str(), id.as_str())).copied())
                    .cloned(),
            };
            latest.insert(place, now_rows.len());
            let hears = self.hearing.contains(&type_name);
            match write {
                RowWrite::Create { own, owned, .. } => {
                    let data: Map<String, Value> = match self.own {
                        Some(hold) => match hold(&type_name, None, own) {
                            Ok(data) => data,
                            Err(refusal) => return Ran::Refused(refusal),
                        },
                        None => own
                            .iter()
                            .filter(|(_, value)| !value.is_null())
                            .map(|(name, value)| (name.clone(), value.clone()))
                            .collect(),
                    };
                    let owned = set_owned(&BTreeMap::new(), owned);
                    let after = StoredRow {
                        id: id.clone(),
                        version: 1,
                        data: data.clone(),
                        owned: owned.clone(),
                    };
                    writes.push(StoreWrite::Insert {
                        type_name: type_name.clone(),
                        id: id.clone(),
                        data,
                        owned,
                        by: actor.clone(),
                    });
                    if hears {
                        queued.push(change_of(&type_name, &id, at, None, Some(&after)));
                    }
                    now_rows.push((type_name, id, Some(after)));
                }
                RowWrite::Update {
                    expected_version,
                    own,
                    owned,
                    ..
                } => {
                    let Some(before) = held else {
                        let read = StoreRead::Row {
                            type_name: type_name.clone(),
                            id: id.clone(),
                        };
                        if answers.get(&read).is_none() {
                            need.push(read);
                            continue;
                        }
                        // The row is gone since the core read it: the
                        // fence moves the command.
                        writes.push(StoreWrite::Update {
                            type_name: type_name.clone(),
                            id: id.clone(),
                            expected: *expected_version,
                            data: own.clone(),
                            owned: owned.clone(),
                        });
                        continue;
                    };
                    let patch = write.patch_over(&before.data);
                    let data = match self.own.filter(|_| !own.is_empty()) {
                        Some(hold) => match hold(&type_name, Some(&before.data), &patch) {
                            Ok(data) => data,
                            Err(refusal) => return Ran::Refused(refusal),
                        },
                        None => merge_patch(&before.data, &patch),
                    };
                    let owned = set_owned(&before.owned, owned);
                    let after = StoredRow {
                        id: id.clone(),
                        version: expected_version + 1,
                        data: data.clone(),
                        owned: owned.clone(),
                    };
                    writes.push(StoreWrite::Update {
                        type_name: type_name.clone(),
                        id: id.clone(),
                        expected: *expected_version,
                        data,
                        owned,
                    });
                    if hears && image(&before) != image(&after) {
                        queued.push(change_of(&type_name, &id, at, Some(&before), Some(&after)));
                    }
                    now_rows.push((type_name, id, Some(after)));
                }
                RowWrite::Delete {
                    expected_version,
                    owned,
                    ..
                } => {
                    writes.push(StoreWrite::Delete {
                        type_name: type_name.clone(),
                        id: id.clone(),
                        expected: Some(*expected_version),
                        by: actor.clone(),
                        owned: owned.clone(),
                    });
                    if hears {
                        queued.push(change_of(&type_name, &id, at, held.as_ref(), None));
                    }
                    deleted.insert((type_name.clone(), id.clone()));
                    if !self.keeps.contains(&type_name) {
                        removed.insert((type_name.clone(), id.clone()));
                    }
                    now_rows.push((type_name, id, None));
                }
                RowWrite::Restore {
                    expected_version,
                    own,
                    owned,
                    ..
                } => {
                    let found = match kept_row_of(answers, &type_name, &id) {
                        Some(row) => row,
                        None => match kept.get(&(type_name.as_str(), id.as_str())) {
                            Some(row) => Some(*row),
                            None => {
                                latest.remove(&(type_name.clone(), id.clone()));
                                need.push(StoreRead::Deleted { type_name, id });
                                continue;
                            }
                        },
                    };
                    // A row the store keeps no more moves the command, by
                    // the fence.
                    let before = found.map(unstamped).unwrap_or_default();
                    let patch = write.patch_over(&before.data);
                    let data = match self.own.filter(|_| !own.is_empty()) {
                        Some(hold) => match hold(&type_name, Some(&before.data), &patch) {
                            Ok(data) => data,
                            Err(refusal) => return Ran::Refused(refusal),
                        },
                        None => merge_patch(&before.data, &patch),
                    };
                    let after = StoredRow {
                        id: id.clone(),
                        version: expected_version + 1,
                        data,
                        owned: set_owned(&before.owned, owned),
                    };
                    writes.push(StoreWrite::Restore {
                        type_name: type_name.clone(),
                        id: id.clone(),
                        expected: *expected_version,
                        data: after.data.clone(),
                        owned: after.owned.clone(),
                    });
                    // A restore is heard as an update, as the change trigger
                    // of its table writes it.
                    if hears {
                        queued.push(change_of(&type_name, &id, at, Some(&before), Some(&after)));
                    }
                    now_rows.push((type_name, id, Some(after)));
                }
                // The delete was heard; a purge of the row is not.
                RowWrite::Purge {
                    expected_version, ..
                } => {
                    writes.push(StoreWrite::Purge {
                        type_name: type_name.clone(),
                        id: id.clone(),
                        expected: *expected_version,
                    });
                    deleted.insert((type_name.clone(), id.clone()));
                    removed.insert((type_name.clone(), id.clone()));
                    now_rows.push((type_name, id, None));
                }
                RowWrite::Gone { keeps, .. } => {
                    writes.push(StoreWrite::Gone {
                        type_name: type_name.clone(),
                        id: id.clone(),
                        keeps: keeps.clone(),
                    });
                    now_rows.push((type_name, id, None));
                }
                other => {
                    return Ran::Refused(Refusal::internal(format!(
                        "the development store takes no row write of this kind: {other:?}"
                    )))
                }
            }
        }
        if !need.is_empty() {
            return Ran::Read(need);
        }
        writes.extend(spend);
        let gone =
            |type_name: &str, id: &str| deleted.contains(&(type_name.to_owned(), id.to_owned()));
        for sub in &changes.sub_rows {
            let Some(id) = sub.row.key.clone() else {
                return Ran::Refused(Refusal::invalid_argument(format!(
                    "a create of {} reached the store without a key",
                    sub.row.type_name
                )));
            };
            if gone(&sub.row.type_name, &id) {
                continue;
            }
            let Some(behavior) = self.behavior_of(spec, &sub.row.type_name, &sub.use_id) else {
                return Ran::Refused(Refusal::internal(format!(
                    "{} has no use {} whose sub-table {} the change set writes",
                    sub.row.type_name, sub.use_id, sub.table
                )));
            };
            let change = match &sub.change {
                SubRowChange::Insert { values } => SubRowChange::Insert {
                    values: values
                        .iter()
                        .filter(|(_, value)| !value.is_null())
                        .map(|(name, value)| (name.clone(), value.clone()))
                        .collect(),
                },
                other => other.clone(),
            };
            writes.push(StoreWrite::SubRow {
                type_name: sub.row.type_name.clone(),
                id,
                behavior,
                use_id: sub.use_id.clone(),
                table: sub.table.clone(),
                key: sub.key.clone(),
                change,
            });
        }
        for event in &changes.events {
            let Some(id) = event.row.key.clone() else {
                return Ran::Refused(Refusal::invalid_argument(format!(
                    "a create of {} reached the store without a key",
                    event.row.type_name
                )));
            };
            writes.push(StoreWrite::Event {
                type_name: event.row.type_name.clone(),
                id,
                use_id: event.use_id.clone(),
                kind: event.kind.clone(),
                at,
                payload: event.payload.clone(),
            });
        }
        for change in &changes.deadlines {
            let row = change.row();
            let Some(id) = row.key.clone() else {
                return Ran::Refused(Refusal::invalid_argument(format!(
                    "a create of {} reached the store without a key",
                    row.type_name
                )));
            };
            let spared = matches!(change, DeadlineChange::Arm { .. })
                && !removed.contains(&(row.type_name.clone(), id.clone()));
            if gone(&row.type_name, &id) && !spared {
                continue;
            }
            writes.push(match change {
                DeadlineChange::Arm {
                    use_id,
                    name,
                    at,
                    payload,
                    ..
                } => StoreWrite::Arm {
                    type_name: row.type_name.clone(),
                    id,
                    use_id: use_id.clone(),
                    name: name.clone(),
                    at: *at,
                    payload: payload.clone(),
                },
                DeadlineChange::Clear { use_id, name, .. } => StoreWrite::Clear {
                    type_name: row.type_name.clone(),
                    id,
                    use_id: use_id.clone(),
                    name: name.clone(),
                },
                other => {
                    return Ran::Refused(Refusal::internal(format!(
                        "the development store takes no deadline change of this kind: {other:?}"
                    )))
                }
            });
        }
        writes.extend(queued);
        Ran::Changed(Box::new(Changed {
            changes,
            writes,
            rows: now_rows,
        }))
    }
}

/// A write of a row as its change queue holds it (D103): an insert with no
/// row before, a delete with none after, an update otherwise.
pub fn change_of(
    type_name: &str,
    id: &str,
    at: i64,
    before: Option<&StoredRow>,
    after: Option<&StoredRow>,
) -> StoreWrite {
    let write = match (before, after) {
        (None, _) => WriteKind::Insert,
        (Some(_), None) => WriteKind::Delete,
        (Some(_), Some(_)) => WriteKind::Update,
    };
    StoreWrite::Change {
        type_name: type_name.to_owned(),
        id: id.to_owned(),
        change: RowChange {
            write,
            at,
            before: before.map(image),
            after: after.map(image),
            resume: None,
        },
    }
}

/// The types whose writes are heard, as the core's behaviors say from the
/// types' live versions: a type one of whose uses' behaviors hears its
/// row's writes, and a type a listener of another type names
/// ([`Core::listeners`]) through a relation of it to that type, or whose
/// writes it hears on the rows they concern ([`Core::hears`]), as the
/// reference host computes them.
pub fn hearing(core: &Core, specs: &BTreeMap<String, TypeSpec>) -> BTreeSet<String> {
    let mut hearing = BTreeSet::new();
    for (name, spec) in specs {
        let hears = spec.uses.iter().any(|entry| {
            core.declaration(&entry.behavior)
                .is_some_and(|declaration| declaration.hears_changes)
        });
        if hears {
            hearing.insert(name.clone());
        }
        for listen in core.listeners(spec).unwrap_or_default() {
            let points_here = specs
                .get(&listen.type_name)
                .and_then(|heard| heard.relation(&listen.link))
                .and_then(|field| field.relation.as_ref())
                .is_some_and(|relation| relation.type_name == *name);
            if points_here {
                hearing.insert(listen.type_name);
            }
        }
        for heard in core.hears(spec).unwrap_or_default() {
            if specs.contains_key(&heard) {
                hearing.insert(heard);
            }
        }
    }
    hearing
}

// name_created gives the row a create makes without an id the key the
// command holds, wherever the change set names the row.
fn name_created(spec: &TypeSpec, command: &Command, changes: &mut ChangeSet) {
    let create_key = match &command.action {
        Action::Create { id, .. } => id.clone(),
        _ => None,
    };
    let fill = |row: &mut superschematic_rules::RowRef| {
        if row.key.is_none() && row.type_name == spec.name {
            row.key.clone_from(&create_key);
        }
    };
    for write in &mut changes.rows {
        if let RowWrite::Create { type_name, key, .. } = write {
            if key.is_none() && *type_name == spec.name {
                key.clone_from(&create_key);
            }
        }
    }
    for sub in &mut changes.sub_rows {
        fill(&mut sub.row);
    }
    for event in &mut changes.events {
        fill(&mut event.row);
    }
    for change in &mut changes.deadlines {
        match change {
            DeadlineChange::Arm { row, .. } | DeadlineChange::Clear { row, .. } => fill(row),
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn shown_rows_only_answer_known_live_keys_on_their_own_type() {
        let row = StoredRow {
            id: "a".into(),
            version: 7,
            ..Default::default()
        };
        let shown = BTreeMap::from([("a", &row)]);
        let mut answers = StoreAnswers::new();
        let spec = TypeSpec::new("Item");
        let resolve = |answers, name, id| view_row(answers, &shown, &spec, name, id);
        assert_eq!(resolve(&answers, "Item", "a"), Some(Some(&row)));
        assert_eq!(resolve(&answers, "Item", "b"), None);
        assert_eq!(resolve(&answers, "Another", "a"), None);
        assert_eq!(rows_of(&answers, "Item"), None);
        assert_eq!(kept_row_of(&answers, "Item", "a"), None);

        // A read through a relation can still find a row beyond this page.
        answers.answer(
            StoreRead::Row {
                type_name: "Item".into(),
                id: "b".into(),
            },
            StoreAnswer::Row(Some(StoredRow {
                id: "b".into(),
                ..Default::default()
            })),
        );
        assert_eq!(
            view_row(&answers, &shown, &spec, "Item", "b")
                .flatten()
                .map(|row| row.id.as_str()),
            Some("b")
        );
    }

    #[test]
    fn a_denied_caller_read_hides_even_a_cached_source() {
        let bridge = Bridge {
            core: &Core::new(),
            specs: &BTreeMap::new(),
            hearing: &BTreeSet::new(),
            own: None,
            readable: Some(&|name| name != "Source"),
            reading: Reading::Rows,
            keeps: &BTreeSet::new(),
            namespace: "",
            holds: None,
        };
        let mut answers = StoreAnswers::new();
        answers.answer(
            StoreRead::Row {
                type_name: "Source".into(),
                id: "s".into(),
            },
            StoreAnswer::Row(Some(StoredRow::default())),
        );
        let ask = |request| {
            bridge.answer(
                &TypeSpec::new("Decision"),
                &Caller::default(),
                &request,
                &answers,
                &BTreeMap::new(),
                &mut IndexedReads::default(),
            )
        };
        assert_eq!(
            ask(ReadRequest::row_as_caller("Source", "s")).unwrap(),
            Some(Answer::Row(None))
        );
        assert_eq!(
            ask(ReadRequest::row("Source", "s")).unwrap_err().status,
            403
        );
    }

    // A store that answers a type's rows gives a read across the table as
    // the caller those alone that its caller may read, kept before the page
    // is cut, as one that answers queries does (#1260). A plain read answers
    // every row, but to an operation of the table, whose answer names rows.
    #[test]
    fn a_read_as_the_caller_over_the_rows_in_memory_keeps_those_it_may_read() {
        const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
        const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";
        let document = serde_json::json!({"name": "Page", "role": "DBTable",
            "audience": {"owner": "owner"},
            "fields": [{"name": "owner", "typeRef": {"name": "Identity.UUID"}}]});
        let model = crate::document::read(&document, &crate::Declarations::ported())
            .expect("a type of an audience");
        let own = model.spec();
        let specs = BTreeMap::from([("Page".to_owned(), own.clone())]);
        let models = BTreeMap::from([("Page".to_owned(), model)]);
        let row = |id: &str, seen_by: Option<&str>| {
            let mut data = Map::new();
            data.insert("effectiveAgents".into(), Value::from("followRole"));
            if let Some(id) = seen_by {
                data.insert("effectiveAudience".into(), Value::from(vec![id]));
            }
            StoredRow {
                id: id.into(),
                data,
                ..StoredRow::default()
            }
        };
        let mut answers = StoreAnswers::new();
        answers.answer(
            StoreRead::Rows {
                type_name: "Page".into(),
            },
            StoreAnswer::Rows(vec![
                row("p1", Some(ALICE)),
                row("p2", None),
                row("p3", Some(BOB)),
            ]),
        );
        let bob = Caller::new(BOB, Vec::<String>::new());
        let reader = Reader::of(&bob).expect("a reader");
        let read = |request: &ReadRequest, held: Option<Held>| {
            let bridge = Bridge {
                core: &Core::new(),
                specs: &specs,
                hearing: &BTreeSet::new(),
                own: None,
                readable: None,
                reading: Reading::Rows,
                keeps: &BTreeSet::new(),
                namespace: "",
                holds: held.map(|held| Holds {
                    reader: &reader,
                    models: &models,
                    held,
                }),
            };
            match bridge.answer(
                &own,
                &bob,
                request,
                &answers,
                &BTreeMap::new(),
                &mut IndexedReads::default(),
            ) {
                Ok(Some(Answer::Linked(page))) => (
                    page.rows.into_iter().map(|row| row.key).collect::<Vec<_>>(),
                    page.more,
                ),
                answer => panic!("{request:?} answered {answer:?}"),
            }
        };
        let plain = |limit| ReadRequest::Rows {
            type_name: "Page".into(),
            equal: Map::new(),
            tables: Vec::new(),
            after: None,
            limit,
        };
        let as_caller = |limit| ReadRequest::RowsAsCaller {
            type_name: "Page".into(),
            equal: Map::new(),
            tables: Vec::new(),
            after: None,
            limit,
        };
        let page = |keys: &[&str], more| {
            let keys: Vec<String> = keys.iter().map(|key| (*key).to_owned()).collect();
            (keys, more)
        };
        for held in [Held::AsCaller, Held::Table, Held::Every] {
            assert_eq!(read(&as_caller(9), Some(held)), page(&["p2", "p3"], false));
            assert_eq!(read(&as_caller(1), Some(held)), page(&["p2"], true));
        }
        assert_eq!(read(&plain(9), Some(Held::AsCaller)).0.len(), 3);
        assert_eq!(
            read(&plain(9), Some(Held::Table)),
            page(&["p2", "p3"], false)
        );
        // The background's caller is held to nothing.
        assert_eq!(read(&as_caller(9), None).0.len(), 3);
    }
}
