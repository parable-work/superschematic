//! One run of a command (D103): the type's uses bound to their parsed
//! configs, each row the run reaches as the run has it, the change set it
//! builds, and the reads and locks it asked for that the host has not
//! answered. Each round starts again from the top. Only the bindings of
//! the command's own type can live across rounds ([crate::BoundCommand]).
//!
//! A command composes across the type's uses in list order: validation of
//! own fields (every use's issues together), then the guards (the first
//! veto wins), then the initializers or the operation's handler, then the
//! after-change hooks. Every effect lands in one change set; the first
//! refusal ends the run. The command's own operation may say it writes
//! nothing (`Cx::unchanged`): its change set then holds no write and no
//! after-change hook runs. An operation's own use may answer it before any
//! guard is asked ([`crate::Behavior::settle`], D104), after its parameter
//! check: the call then runs no guard and no handler and writes nothing,
//! and the command's own operation's change set holds no write, as an
//! operation that says it writes nothing.
//!
//! A writing operation beside its row ([`crate::OperationDecl::beside`],
//! D77's primitive 1) asks its own use's guard alone, writes no row and
//! runs no after-change hook: its change set holds its use's sub-table and
//! shared-table rows, and a write of anything else (an own or owned field,
//! another row, an event, a deadline) is a defect. It takes no precondition
//! but its own use's.
//!
//! An update, a delete, a restore and an operation may carry the caller's
//! preconditions, each use's entry by its id (D16, D104): the run holds
//! them to the type's uses and their behaviors' checks before it reads the
//! row, and hands each use's guard its entry when the guard is asked about
//! the command's own write, never about a call a behavior's code makes. Any
//! other action that carries them is refused.
//!
//! A hook runs in a frame: a type, its bound uses and one row. The
//! command's frame is its own type on its own row; a use reaches another
//! row through [`crate::Cx::call_on`] and [`crate::Cx::create_row`], which
//! bind that row's type (read with [`ReadRequest::Spec`] when it is not the
//! command's) and run its parameter checks, guards, handlers and
//! after-change hooks in a frame of its own, so a row of any type is held to
//! its own type's rules. Every row the run writes is in the change set,
//! each held to its own version.
//!
//! An operation of the table as a whole ([`Action::TableOperation`], D104)
//! runs on a frame that is no row: a placeholder of the type ([`Write::Table`])
//! whose own and owned fields are empty, which the change set never writes.
//! Its parameter check and its use's settle run as for any operation, then
//! every use's guard in list order, asked with [`GuardRequest::Table`], then
//! its handler; no validation, no after-change hook and no precondition. It
//! reads rows through the reads across a table and the linked and holding
//! reads, and reaches them only through [`crate::Cx::call_on`] and
//! [`crate::Cx::create_row`], each row's guards, version and hooks running
//! as for any call; a write of the frame's own state (an owned field, a
//! sub-table row, an event, a deadline, a call on its row) is a defect. It
//! takes no lock of its own. A run whose calls wrote nothing writes no row.
//!
//! A delete, a restore of a soft-deleted row ([`Action::Restore`]) and a
//! purge of one (a deadline its declaration says purges,
//! [`crate::Declaration::purges`]) ask each use once which rows of the type
//! they take along ([`crate::Behavior::along`], #1360), after the guards of
//! the command's own row. Each row taken joins the run as the walk read it,
//! in a frame of its own: its guards run (a purge asks none), with no
//! precondition, then the after-change hooks of the command's row and of
//! each row taken, nearest first. A hook that waits on a read or a lock does
//! not hold up the rows after it: every row's is run and all they ask for is
//! asked at once, so a thousand rows cost the rounds of one. A refusal stops
//! the loop, and the reads the rows before it lack are answered first, so
//! the refusal the caller is told is the first row's in order.
//!
//! A change command ([`Action::Change`]) runs on a write of a row the outbox
//! hands the core (D103): the uses of the row's type whose declaration hears
//! changes, on the row as it is now, and then each listener a relation of
//! the row reaches: for each own field that holds the key of a to-one
//! relation's target, the uses of the target's type that listen to the row's
//! type through that relation ([`crate::Behavior::listens`]), on the row the
//! field holds now, held after the write and held before it. A row the
//! command finds gone runs no hook of its own type and comes out as a
//! [`RowWrite::Gone`], which takes its deadlines and, when no row of the key
//! is left, its sub-table rows.

use std::cell::{Cell, RefCell};
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::rc::Rc;

use serde_json::{Map, Value};

use crate::behavior::{
    Along, AlongOf, Change, ConfigError, ConfigTarget, ContractQuery, Declaration, GuardRequest,
    Heard, Hook, Listen, OperationCall, OperationDecl, Stop, TableDecl, ValidationRequest, Written,
    CONCERNED_PAGE,
};
use crate::changes::{
    ChangeSet, DeadlineChange, DeadlineRef, DecisionReceiptRecord, OutboxEvent, RowChange,
    RowImage, RowRef, RowWrite, SharedRowChange, SharedRowWrite, Signal, SubRowChange, SubRowWrite,
    MAX_SIGNAL_DATA_BYTES,
};
use crate::command::{Action, Command, ListOp};
use crate::context::{listed, ConfigCx};
use crate::core::{Core, Outcome, Registered, Step};
use crate::erased::{AnyConfig, Scope};
use crate::indexed::IndexedReads;
use crate::patch::{merge_patch, takes_away};
use crate::reads::{
    key_of, Answer, Answers, Condition, KeyedRow, LinkedRows, LockKey, ReadRequest, Row, SharedRow,
    SubRow, SubRowsPage, TableRef,
};
use crate::refusal::{
    Code, ConfigIssue, ConfigIssueKind, Refusal, SchemaChange, SchemaIssue, ValidationIssue, Veto,
};
use crate::spec::{Anchor, TypeSpec, UseSpec};

/// How deep operations, the calls they make and the rows they create nest,
/// the engine's limit.
pub const MAX_CALL_DEPTH: usize = 16;

/// One use of the type with its behavior and its parsed config.
pub(crate) struct Bound<'a> {
    pub spec: &'a UseSpec,
    pub registered: &'a Registered,
    pub config: AnyConfig,
}

/// Where hooks run: a type, its uses bound, and the row they run on.
#[derive(Clone, Copy)]
pub(crate) struct Frame<'a> {
    pub spec: &'a TypeSpec,
    pub uses: &'a [Bound<'a>],
    /// The row's place in the run's rows.
    pub row: usize,
    /// The row's key; `None` for a create the host keys, and for the
    /// define and publish checks, which run on no row.
    pub key: Option<&'a str>,
}

impl Frame<'_> {
    /// The row as a change set names it.
    pub fn row_ref(&self) -> RowRef {
        RowRef::new(&self.spec.name, self.key)
    }
}

/// What the change set writes of a row the run reached.
#[derive(Clone, Debug, PartialEq)]
pub(crate) enum Write {
    /// Nothing: the run read it.
    Read,
    Create,
    /// An update, with the merge patch of its own fields.
    Update(Map<String, Value>),
    Delete,
    /// A restore of a soft-deleted row (#1360), with the merge patch of its
    /// own fields. The run has the row as live from here on.
    Restore(Map<String, Value>),
    /// A delete for good of a soft-deleted row (#1360).
    Purge,
    /// A change command's row the host does not have, with the deadlines a
    /// soft-deleted one keeps.
    Gone(Vec<DeadlineRef>),
    /// The table as a whole, which an operation of the table runs on
    /// (D104): no row, and nothing the change set writes.
    Table,
}

impl Write {
    /// Whether the run has no row any more: it deleted it, or found it gone.
    fn is_gone(&self) -> bool {
        matches!(self, Write::Delete | Write::Purge | Write::Gone(_))
    }
}

/// The action a change command's hooks run under, as a veto names it.
const CHANGE: &str = "change";

/// A row the run reached: what the host read (or the create's own fields),
/// with the run's writes, and what the change set writes of it.
#[derive(Clone)]
pub(crate) struct Touched {
    pub type_name: String,
    pub key: Option<String>,
    pub own: Map<String, Value>,
    pub owned: BTreeMap<String, Map<String, Value>>,
    /// The version the host read it at; `None` for a row the run creates.
    pub version: Option<i64>,
    pub write: Write,
    /// The owned fields the run set, by use id.
    pub set: BTreeMap<String, Map<String, Value>>,
    /// The owned fields a delete writes with its stamp, by use id
    /// ([`crate::Along::set`], #1360), kept from the ones a hook set, which
    /// a deleted row takes none of.
    pub stamped: BTreeMap<String, Map<String, Value>>,
    /// The own fields as the run reached the row, once an operation wrote
    /// them ([`crate::Cx::update`]): what its after-change hooks hear as
    /// the fields before it.
    pub initial: Option<Map<String, Value>>,
    /// Where each own field an operation wrote came from, by field, the
    /// last write's: `{ behavior, confidence? }`, the behavior whose
    /// handler wrote it and the confidence its update gave
    /// ([`crate::Cx::update_attributed`], D73): what its after-change hooks
    /// hear as the operation's attribution.
    pub attribution: Map<String, Value>,
    /// The own fields the write gives whole ([`RowWrite::Update`]'s
    /// `whole`, #1360).
    pub whole: BTreeSet<String>,
}

impl Touched {
    // write_after makes the row's own fields those a patch left, and its
    // write each field the patch names at its value after it. One that lost
    // a member, or that the command's own patch wrote already, is given
    // whole: a host that merges it would keep what is gone.
    fn write_after(&mut self, patch: &Map<String, Value>, after: Map<String, Value>) {
        let written: Map<String, Value> = patch
            .keys()
            .map(|field| {
                let value = after.get(field).cloned().unwrap_or(Value::Null);
                (field.clone(), value)
            })
            .collect();
        if matches!(self.write, Write::Read) {
            self.write = Write::Update(Map::new());
        }
        if let Write::Update(own) | Write::Restore(own) = &mut self.write {
            for (field, value) in &written {
                let held = self.own.get(field);
                let patched = own
                    .get(field)
                    .is_some_and(|own| value.is_object() && Some(own) != held);
                if patched || takes_away(held, value) {
                    self.whole.insert(field.clone());
                }
            }
            own.extend(written);
        }
        self.own = after;
    }

    fn read(type_name: &str, key: &str, row: &Row) -> Self {
        Touched {
            type_name: type_name.to_owned(),
            key: Some(key.to_owned()),
            own: row.own.clone(),
            owned: row.owned.clone(),
            version: Some(row.version),
            write: Write::Read,
            set: BTreeMap::new(),
            stamped: BTreeMap::new(),
            initial: None,
            attribution: Map::new(),
            whole: BTreeSet::new(),
        }
    }

    fn created(type_name: &str, key: Option<&str>, own: &Map<String, Value>) -> Self {
        Touched {
            type_name: type_name.to_owned(),
            key: key.map(str::to_owned),
            own: own.clone(),
            owned: BTreeMap::new(),
            version: None,
            write: Write::Create,
            set: BTreeMap::new(),
            stamped: BTreeMap::new(),
            initial: None,
            attribution: Map::new(),
            whole: BTreeSet::new(),
        }
    }

    fn gone(type_name: &str, key: &str, keeps: Vec<DeadlineRef>) -> Self {
        Touched {
            type_name: type_name.to_owned(),
            key: Some(key.to_owned()),
            own: Map::new(),
            owned: BTreeMap::new(),
            version: None,
            write: Write::Gone(keeps),
            set: BTreeMap::new(),
            stamped: BTreeMap::new(),
            initial: None,
            attribution: Map::new(),
            whole: BTreeSet::new(),
        }
    }

    // table is the placeholder of a type's table as a whole, which an
    // operation of the table runs on: no key, no fields, no version.
    fn table(type_name: &str) -> Self {
        Touched {
            type_name: type_name.to_owned(),
            key: None,
            own: Map::new(),
            owned: BTreeMap::new(),
            version: None,
            write: Write::Table,
            set: BTreeMap::new(),
            stamped: BTreeMap::new(),
            initial: None,
            attribution: Map::new(),
            whole: BTreeSet::new(),
        }
    }

    fn row_ref(&self) -> RowRef {
        RowRef::new(&self.type_name, self.key.as_deref())
    }

    // into_write is the row's write in the change set; `None` for a row the
    // run only read. Only a create's row may have no key, and only a row
    // the run read has a version.
    fn into_write(self) -> Option<RowWrite> {
        let expected_version = self.version.unwrap_or_default();
        match self.write {
            Write::Read | Write::Table => None,
            Write::Create => Some(RowWrite::Create {
                type_name: self.type_name,
                key: self.key,
                own: self.own,
                owned: self.set,
            }),
            Write::Update(patch) => Some(RowWrite::Update {
                type_name: self.type_name,
                key: self.key.unwrap_or_default(),
                expected_version,
                own: patch,
                whole: self.whole.into_iter().collect(),
                owned: self.set,
            }),
            Write::Delete => Some(RowWrite::Delete {
                type_name: self.type_name,
                key: self.key.unwrap_or_default(),
                expected_version,
                owned: self.stamped,
            }),
            Write::Restore(patch) => Some(RowWrite::Restore {
                type_name: self.type_name,
                key: self.key.unwrap_or_default(),
                expected_version,
                own: patch,
                whole: self.whole.into_iter().collect(),
                owned: self.set,
            }),
            Write::Purge => Some(RowWrite::Purge {
                type_name: self.type_name,
                key: self.key.unwrap_or_default(),
                expected_version,
            }),
            Write::Gone(keeps) => Some(RowWrite::Gone {
                type_name: self.type_name,
                key: self.key.unwrap_or_default(),
                keeps,
            }),
        }
    }
}

/// What an invoked operation came to: its result, and whether its use's
/// settle answered it before any guard, so nothing ran and nothing was
/// written.
pub(crate) struct Invoked {
    pub result: Value,
    pub settled: bool,
}

/// The sub-table rows, events and deadlines the run builds, each naming its
/// row, and the rows of the uses' shared tables it writes, each naming its
/// type and use.
#[derive(Clone, Default)]
pub(crate) struct Pending {
    pub sub_rows: Vec<SubRowWrite>,
    pub shared_rows: Vec<SharedRowWrite>,
    pub events: Vec<OutboxEvent>,
    pub deadlines: Vec<DeadlineChange>,
    pub signals: Vec<Signal>,
    pub receipts: Vec<DecisionReceiptRecord>,
}

/// The reads and locks the run asked for that the host has not answered.
/// The run returns them even when a hook went on past the stop.
#[derive(Default)]
pub(crate) struct Missing {
    pub reads: IndexedReads<ReadRequest>,
    pub locks: Vec<LockKey>,
}

/// What a call undoes when it is refused: the rows as they were, and how
/// long each list of the pending writes was, which only grow. A run holds
/// thousands of rows when a command takes them along (#1360) and each may
/// make a call, so a save copies no row's fields and no write.
struct Saved {
    rows: Vec<Rc<Touched>>,
    sub_rows: usize,
    shared_rows: usize,
    events: usize,
    deadlines: usize,
    signals: usize,
    receipts: usize,
}

/// The rows a command took along ([`Run::take_along`], #1360): each one's
/// place in the run's rows and its key, nearest first, and whether the
/// command's own row stays as it is.
struct Taken {
    rows: Vec<(usize, String)>,
    stays: bool,
}

impl Taken {
    // frames are the rows' frames, of the command's own type.
    fn frames<'t>(&'t self, top: Frame<'t>) -> Vec<Frame<'t>> {
        self.rows
            .iter()
            .map(|(row, key)| Frame {
                row: *row,
                key: Some(key),
                ..top
            })
            .collect()
    }
}

// A secondary type's spec comes from an answer. Bind it once for this
// round only, even when a nested call reaches another row of the same
// type. Return a shared slice so no map borrow spans a hook. The trait
// keeps the cache's longer input lifetime separate from a hook's short
// borrow of the run and its frame.
trait OtherBindings {
    fn bind(&self, type_name: &str) -> Result<Rc<[Bound<'_>]>, Refusal>;
}

struct RoundBindings<'a> {
    core: &'a Core,
    answers: &'a Answers,
    uses: RefCell<HashMap<String, Rc<[Bound<'a>]>>>,
}

impl OtherBindings for RoundBindings<'_> {
    fn bind(&self, type_name: &str) -> Result<Rc<[Bound<'_>]>, Refusal> {
        if let Some(uses) = self.uses.borrow().get(type_name) {
            return Ok(Rc::clone(uses));
        }
        // The caller has already requested this exact spec through read_spec.
        let Some(Answer::Spec(Some(spec))) = self.answers.get(&ReadRequest::spec(type_name)) else {
            return Err(Refusal::internal("cannot bind an unanswered spec"));
        };
        let bound: Rc<[_]> = Run::bind(self.core, spec)?.into();
        self.uses
            .borrow_mut()
            .insert(type_name.to_owned(), Rc::clone(&bound));
        Ok(bound)
    }
}

pub(crate) struct Run<'a> {
    pub core: &'a Core,
    pub command: &'a Command,
    pub answers: &'a Answers,
    /// The command's frame: its type, on its row, which is the first the
    /// run reaches.
    pub top: Frame<'a>,
    pub rows: RefCell<Vec<Rc<Touched>>>,
    // Row identity never changes. Keep the earliest position even when a
    // hook creates two rows with the same identity.
    by_key: RefCell<HashMap<String, HashMap<String, usize>>>,
    others: &'a dyn OtherBindings,
    pub pending: RefCell<Pending>,
    pub missing: RefCell<Missing>,
    /// How many keys each use has made, by type, use and label.
    keys: RefCell<BTreeMap<(String, String, String), u64>>,
    depth: Cell<usize>,
    // Whether the command is an operation beside its row that makes new
    // ones (OperationDecl::creates, #1360).
    creates: Cell<bool>,
    /// Set once the command's own operation said it writes nothing.
    pub unchanged: Cell<bool>,
    /// The places of the rows the command took along, nearest first (#1360).
    taken: RefCell<Vec<usize>>,
}

impl<'a> Run<'a> {
    /// Binds each use of a type to a behavior the core runs and its parsed
    /// config: the define check. Every use it refuses is an issue: the uses
    /// themselves and the configs' shapes first, and the configs' rules
    /// only when every use and every shape is sound, as a schema
    /// document's validation runs before its behaviors' checks.
    pub fn bind(core: &'a Core, spec: &'a TypeSpec) -> Result<Vec<Bound<'a>>, Refusal> {
        let mut shapes = Vec::new();
        let mut rules = Vec::new();
        let mut bound = Vec::new();
        for (index, entry) in spec.uses.iter().enumerate() {
            let id = entry.id();
            let issue = |kind: ConfigIssueKind, path: String, message: String| ConfigIssue {
                use_id: id.to_owned(),
                index,
                behavior: entry.behavior.clone(),
                kind,
                path,
                message,
            };
            if id.is_empty() {
                shapes.push(issue(
                    ConfigIssueKind::Use,
                    String::new(),
                    format!(
                        "type {}: the use of behavior {} on a field names no field",
                        spec.name, entry.behavior
                    ),
                ));
                continue;
            }
            if spec.uses[..index].iter().any(|earlier| earlier.id() == id) {
                shapes.push(issue(
                    ConfigIssueKind::Use,
                    String::new(),
                    format!(
                        "type {}: two uses have the id {id}; a behavior is anchored on the type once, and each field carries one",
                        spec.name
                    ),
                ));
                continue;
            }
            let Some(registered) = core.find(&entry.behavior) else {
                shapes.push(issue(
                    ConfigIssueKind::Use,
                    String::new(),
                    format!(
                        "type {}: behavior {} is not one this core runs ({})",
                        spec.name,
                        entry.behavior,
                        listed(&core.names())
                    ),
                ));
                continue;
            };
            // A field anchor's field is the behavior's value, which the
            // layout maps to the field's own column: a behavior that names
            // no value field has nothing to put there.
            if let Some(field) = entry.field() {
                let declaration = &registered.declaration;
                let value = declaration
                    .value
                    .as_deref()
                    .filter(|value| declaration.has_field(value));
                if value.is_none() {
                    shapes.push(issue(
                        ConfigIssueKind::Use,
                        String::new(),
                        format!(
                            "type {}: behavior {} declares no value field, so it cannot be anchored on field {field}",
                            spec.name, entry.behavior
                        ),
                    ));
                    continue;
                }
            }
            let missing = core.unmet_requirements(spec, &registered.declaration);
            if !missing.is_empty() {
                for required in missing {
                    shapes.push(issue(
                        ConfigIssueKind::Use,
                        String::new(),
                        format!(
                            "type {}: behavior {} requires behavior {required}, which the type does not list",
                            spec.name, entry.behavior
                        ),
                    ));
                }
                continue;
            }
            match parse_use(core, registered, spec, index) {
                Parsed::Config(config) => bound.push(Bound {
                    spec: entry,
                    registered,
                    config,
                }),
                Parsed::Missing => shapes.push(issue(
                    ConfigIssueKind::Schema,
                    String::new(),
                    MISSING_CONFIG.to_owned(),
                )),
                Parsed::Refused(ConfigError::Schema(found)) if found.is_empty() => {
                    shapes.push(issue(
                        ConfigIssueKind::Schema,
                        "/config".to_owned(),
                        "must match its behavior's config schema".to_owned(),
                    ));
                }
                Parsed::Refused(ConfigError::Schema(found)) => {
                    shapes.extend(found.into_iter().map(|found| {
                        issue(
                            ConfigIssueKind::Schema,
                            format!("/config{}", found.path),
                            found.message,
                        )
                    }));
                }
                Parsed::Refused(ConfigError::Rule(reason)) => rules.push(issue(
                    ConfigIssueKind::Rule,
                    "/config".to_owned(),
                    format!(
                        "{}behavior {} config: {reason}",
                        subject_prefix(spec, entry),
                        entry.behavior
                    ),
                )),
            }
        }
        if !shapes.is_empty() {
            Err(Refusal::invalid_config(&spec.name, shapes))
        } else if !rules.is_empty() {
            Err(Refusal::invalid_config(&spec.name, rules))
        } else {
            Ok(bound)
        }
    }

    pub fn round(
        core: &Core,
        spec: &TypeSpec,
        command: &Command,
        answers: &Answers,
        uses: &[Bound<'_>],
    ) -> Step {
        let others = RoundBindings {
            core,
            answers,
            uses: RefCell::default(),
        };
        let run = Run::new(core, spec, command, answers, uses, &others);
        let result = run.execute();
        run.finish(result)
    }

    fn new(
        core: &'a Core,
        spec: &'a TypeSpec,
        command: &'a Command,
        answers: &'a Answers,
        uses: &'a [Bound<'a>],
        others: &'a dyn OtherBindings,
    ) -> Self {
        Run {
            core,
            command,
            answers,
            top: Frame {
                spec,
                uses,
                row: 0,
                key: command.action.key(),
            },
            rows: RefCell::new(Vec::new()),
            by_key: RefCell::default(),
            others,
            pending: RefCell::new(Pending::default()),
            missing: RefCell::new(Missing::default()),
            keys: RefCell::new(BTreeMap::new()),
            depth: Cell::new(0),
            creates: Cell::new(false),
            unchanged: Cell::new(false),
            taken: RefCell::new(Vec::new()),
        }
    }

    /// The run's step: the locks it still needs, else the reads, else its
    /// outcome.
    pub fn finish(self, result: Hook<ChangeSet>) -> Step {
        let missing = self.missing.into_inner();
        if !missing.locks.is_empty() {
            return Step::Lock(missing.locks);
        }
        if !missing.reads.is_empty() {
            return Step::Read(missing.reads.into());
        }
        match result {
            Ok(changes) => Step::Done(Outcome::Changed(Box::new(changes))),
            Err(Stop::Refuse(refusal)) => Step::Done(Outcome::Refused(*refusal)),
            Err(Stop::Read(reads)) => Step::Read(reads),
            Err(Stop::Lock(locks)) => Step::Lock(locks),
        }
    }

    // ---- what the contexts reach ----

    pub fn declaration<'f>(&self, frame: Frame<'f>, index: usize) -> &'f Declaration {
        &frame.uses[index].registered.declaration
    }

    /// Whether a frame is the table as a whole, which an operation of the
    /// table runs on (D104), rather than a row.
    pub fn on_table(&self, frame: Frame<'_>) -> bool {
        self.rows
            .borrow()
            .get(frame.row)
            .is_some_and(|row| row.write == Write::Table)
    }

    /// Refuses a write of a frame's own state on the table as a whole, which
    /// has none: what the hook names (`set(availability)`, `emit(recheck)`)
    /// is a defect of its use's.
    pub fn off_table(&self, frame: Frame<'_>, index: usize, what: &str) -> Hook<()> {
        if self.on_table(frame) {
            return Err(self.defect_of(
                frame,
                index,
                format!(
                    "{what}: a table operation runs on no row: it reaches rows through call_on and create_row"
                ),
            ));
        }
        Ok(())
    }

    pub fn read(&self, request: &ReadRequest) -> Hook<&'a Answer> {
        if let Some(answer) = self.answers.get(request) {
            return Ok(answer);
        }
        self.missing.borrow_mut().reads.ask(request);
        Err(Stop::Read(vec![request.clone()]))
    }

    pub fn read_many(&self, requests: &[ReadRequest]) -> Hook<Vec<&'a Answer>> {
        let mut found = Vec::new();
        let mut lacking = Vec::new();
        for request in requests {
            match self.answers.get(request) {
                Some(answer) => found.push(answer),
                None => lacking.push(request.clone()),
            }
        }
        if lacking.is_empty() {
            return Ok(found);
        }
        let mut missing = self.missing.borrow_mut();
        for request in &lacking {
            missing.reads.ask(request);
        }
        Err(Stop::Read(lacking))
    }

    pub fn read_row(&self, request: &ReadRequest) -> Hook<Option<&'a Row>> {
        match self.read(request)? {
            Answer::Row(row) => Ok(row.as_ref()),
            _ => Err(mismatched(request)),
        }
    }

    pub fn read_linked(&self, request: &ReadRequest) -> Hook<&'a LinkedRows> {
        match self.read(request)? {
            Answer::Linked(rows) => Ok(rows),
            _ => Err(mismatched(request)),
        }
    }

    pub fn read_permissions(
        &self,
        request: &ReadRequest,
    ) -> Hook<&'a BTreeMap<String, Vec<String>>> {
        match self.read(request)? {
            Answer::Permissions(held) => Ok(held),
            _ => Err(mismatched(request)),
        }
    }

    /// A row of any type as the run has it: the one the run reached, its
    /// writes applied, else the host's; `None` when the type has none of the
    /// key, or the run deleted it or found it gone.
    pub fn row_of(&self, type_name: &str, key: &str) -> Hook<Option<Row>> {
        if let Some(at) = self.find_row(type_name, key) {
            let rows = self.rows.borrow();
            let touched = &rows[at];
            if touched.write.is_gone() {
                return Ok(None);
            }
            return Ok(Some(Row {
                own: touched.own.clone(),
                owned: touched.owned.clone(),
                version: touched.version.unwrap_or_default(),
            }));
        }
        Ok(self.read_row(&ReadRequest::row(type_name, key))?.cloned())
    }

    /// A row of any type as the command's caller may read it: a row the run
    /// reached as [`Run::row_of`] has it, and any other the host's when its
    /// caller reads it ([`ReadRequest::row_as_caller`]); `None` when the
    /// type has none of the key the caller may read.
    pub fn row_of_as_caller(&self, type_name: &str, key: &str) -> Hook<Option<Row>> {
        if self.find_row(type_name, key).is_some() {
            return self.row_of(type_name, key);
        }
        Ok(self
            .read_row(&ReadRequest::row_as_caller(type_name, key))?
            .cloned())
    }

    /// A row of any type as the run has it, when the command's caller may
    /// write it (#1360): the host is asked about one the run reached too.
    pub fn row_of_to_write(&self, type_name: &str, key: &str) -> Hook<Option<Row>> {
        let writable = self.read_row(&ReadRequest::row_to_write(type_name, key))?;
        match writable {
            Some(_) if self.find_row(type_name, key).is_some() => self.row_of(type_name, key),
            row => Ok(row.cloned()),
        }
    }

    pub fn read_sub_rows(&self, request: &ReadRequest) -> Hook<&'a [SubRow]> {
        match self.read(request)? {
            Answer::SubRows(rows) => Ok(rows.as_slice()),
            _ => Err(mismatched(request)),
        }
    }

    /// The rows of one of a use's sub-tables on its frame's row: the
    /// host's, with the run's writes of them so far applied in order, in
    /// key order. A row the run creates reads no host.
    pub fn sub_rows(&self, frame: Frame<'_>, index: usize, table: &str) -> Hook<Vec<SubRow>> {
        self.sub_rows_where(frame, index, table, None)
    }

    /// [`Run::sub_rows`] that meet a condition, when one is given (#588):
    /// the host is asked for those alone ([`ReadRequest::sub_rows_where`])
    /// while the run has written none of the table's rows of the row, and
    /// for every row once it has, since a write may make a row the host
    /// would leave out meet it; the core keeps the rows that meet it either
    /// way. A condition the table's fields do not fit is a defect.
    pub fn sub_rows_where(
        &self,
        frame: Frame<'_>,
        index: usize,
        table: &str,
        condition: Option<&Condition>,
    ) -> Hook<Vec<SubRow>> {
        self.sub_rows_page(
            frame,
            index,
            table,
            &SubRowsPage {
                condition: condition.cloned(),
                ..SubRowsPage::default()
            },
        )
    }

    /// A page of the rows of one of a use's sub-tables on its frame's row, as
    /// the run has them (#1360): the host is asked for the page, and the
    /// run's own writes are applied over it as over the whole table. The
    /// core orders, cuts and strips what it is answered, so a host that
    /// knows nothing of a page answers the whole table and the page is
    /// right. A condition the table's fields do not fit, and a field to
    /// leave out that the table does not declare, is a defect.
    pub fn sub_rows_page(
        &self,
        frame: Frame<'_>,
        index: usize,
        table: &str,
        page: &SubRowsPage,
    ) -> Hook<Vec<SubRow>> {
        let key_field =
            self.own_sub_table(frame, index, table, page.condition.as_ref(), "sub_rows")?;
        let declared = self.declaration(frame, index).find_table(table);
        if let Some(field) = page.without.iter().find(|field| {
            key_field.as_deref() == Some(field.as_str())
                || declared.is_some_and(|table| table.is_checked() && !table.fields.contains(field))
        }) {
            return Err(self.defect_of(
                frame,
                index,
                format!("sub_rows_page({table}): {field} is not a field of the table a page can leave out"),
            ));
        }
        // Two pages that hold no row are never asked for, since a host may
        // read a limit of 0 and an empty key as none given: one of no rows,
        // and one before the first key there can be.
        let nothing_before = page.descending && page.after.as_deref() == Some("");
        if page.limit == Some(0) || nothing_before {
            return Ok(Vec::new());
        }
        let use_id = frame.uses[index].spec.id();
        let created = self.rows.borrow()[frame.row].version.is_none();
        let mut rows: BTreeMap<String, Map<String, Value>> = BTreeMap::new();
        if let (false, Some(key)) = (created, frame.key) {
            let request = ReadRequest::sub_rows_page(
                &frame.spec.name,
                key,
                use_id,
                table,
                self.page_to_ask(frame.row_ref(), use_id, table, page),
            );
            for row in self.read_sub_rows(&request)? {
                rows.insert(row.key.clone(), present(&row.values));
            }
        }
        let rows = self.with_pending(frame.row_ref(), use_id, table, rows);
        Ok(page.of(key_field.as_deref(), rows))
    }

    // page_to_ask is the page of a sub-table the host is asked for, so that
    // the run's writes applied over its answer make the page asked of the
    // run (#1360).
    //
    // A row the run deleted leaves the host's page, so one more is asked
    // for each. A row it updated under a condition may meet it now where
    // the host's did not, and the host would leave it out with the values
    // the update keeps, so every row is asked for: no number is enough. (A
    // read by a condition with no limit asks for every row after any write
    // of the table, as it did before there were pages, so that one answer
    // serves each such read of the run.) A row it inserted has all its
    // values here, and an update that no condition judges moves no row:
    // both need no more. A field a condition
    // tests is read though the page leaves it out, since the core tests it
    // again.
    fn page_to_ask(
        &self,
        at: RowRef,
        use_id: &str,
        table: &str,
        page: &SubRowsPage,
    ) -> SubRowsPage {
        let mut ask = page.clone();
        ask.condition = ask.condition.filter(|condition| !condition.is_empty());
        if let Some(condition) = &ask.condition {
            ask.without.retain(|field| !condition.0.contains_key(field));
        }
        ask.without.sort_unstable();
        ask.without.dedup();
        ask.after = ask.after.filter(|after| !after.is_empty());
        let pending = self.pending.borrow();
        let mut made: BTreeSet<&str> = BTreeSet::new();
        let mut deleted: BTreeSet<&str> = BTreeSet::new();
        let mut updated = false;
        let mut written = false;
        for write in pending
            .sub_rows
            .iter()
            .filter(|write| write.row == at && write.use_id == use_id && write.table == table)
        {
            written = true;
            match &write.change {
                SubRowChange::Insert { .. } => {
                    made.insert(&write.key);
                }
                SubRowChange::Update { .. } => updated |= !made.contains(write.key.as_str()),
                SubRowChange::Delete => {
                    deleted.insert(&write.key);
                }
            }
        }
        if ask.condition.is_some() && (updated || written && ask.limit.is_none()) {
            ask.condition = None;
            ask.limit = None;
        }
        ask.limit = ask.limit.map(|limit| limit.saturating_add(deleted.len()));
        // An order says nothing of every row, and a request that asks for
        // no more than one before it is that one.
        ask.descending &= ask.after.is_some() || ask.limit.is_some();
        ask
    }

    /// How many rows of one of a use's sub-tables on its frame's row meet a
    /// condition, when one is given, or how many it holds (#587): the
    /// host's count ([`ReadRequest::count`]) while the run has written none
    /// of the table's rows of the row, so a rule that needs the number reads
    /// no row's values; once it has, or for a row the run creates, the rows
    /// as the run has them ([`Run::sub_rows_where`]), counted. The checks
    /// are [`Run::sub_rows_where`]'s.
    pub fn count_sub_rows_where(
        &self,
        frame: Frame<'_>,
        index: usize,
        table: &str,
        condition: Option<&Condition>,
    ) -> Hook<u64> {
        self.own_sub_table(frame, index, table, condition, "count_sub_rows")?;
        let condition = condition.filter(|condition| !condition.is_empty());
        let use_id = frame.uses[index].spec.id();
        let created = self.rows.borrow()[frame.row].version.is_none();
        if let (false, Some(key)) = (created, frame.key) {
            if !self.has_pending(frame.row_ref(), use_id, table) {
                let request =
                    ReadRequest::count(&frame.spec.name, key, use_id, table, condition.cloned());
                return match self.read(&request)? {
                    Answer::Count(count) => Ok(*count),
                    _ => Err(mismatched(&request)),
                };
            }
        }
        let rows = self.sub_rows_where(frame, index, table, condition)?;
        Ok(rows.len() as u64)
    }

    // own_sub_table holds a read of one of a use's own sub-tables on its
    // frame's row to what the use may read: a row, not a table operation's
    // none; a sub-table its behavior declares, not a shared one; and a
    // condition the table's fields fit. It answers the table's key field,
    // which a condition may test. `what` names the read in a defect.
    fn own_sub_table(
        &self,
        frame: Frame<'_>,
        index: usize,
        table: &str,
        condition: Option<&Condition>,
        what: &str,
    ) -> Hook<Option<String>> {
        if self.on_table(frame) {
            return Err(self.defect_of(
                frame,
                index,
                format!("{what}({table}): a table operation runs on no row"),
            ));
        }
        let declaration = self.declaration(frame, index);
        if !declaration.has_table(table) {
            return Err(self.defect_of(
                frame,
                index,
                format!(
                    "{what}: {table} is not a sub-table it declares ({})",
                    listed(&declaration.table_names())
                ),
            ));
        }
        if declaration
            .find_table(table)
            .is_some_and(|table| table.shared)
        {
            return Err(self.defect_of(
                frame,
                index,
                format!("{what}: {table} is a shared table, read by key with shared_row"),
            ));
        }
        let declared = declaration.find_table(table);
        let key_field = declared.and_then(|table| table.key.as_deref());
        let condition = condition.filter(|condition| !condition.is_empty());
        let fields = declared
            .filter(|table| table.is_checked())
            .map(|table| table.fields.as_slice());
        if let Some(problem) = condition.and_then(|condition| condition.problem(key_field, fields))
        {
            return Err(self.defect_of(frame, index, format!("{what}_where({table}): {problem}")));
        }
        Ok(key_field.map(str::to_owned))
    }

    // has_pending reports whether the run has written a row of a use's
    // sub-table of a row.
    fn has_pending(&self, at: RowRef, use_id: &str, table: &str) -> bool {
        self.pending
            .borrow()
            .sub_rows
            .iter()
            .any(|write| write.row == at && write.use_id == use_id && write.table == table)
    }

    /// The rows of one sub-table of a use of any row, as the run has them:
    /// the host's, with the run's writes of them so far applied in order, in
    /// key order. A row the run creates reads no host, and one it deleted or
    /// found gone has none. The table is held to the declaration of the
    /// use's behavior when the core runs it; a use the row's type lacks is a
    /// defect of the reading use's.
    #[allow(clippy::too_many_arguments)]
    pub fn sub_rows_of(
        &self,
        frame: Frame<'_>,
        index: usize,
        type_name: &str,
        key: &str,
        use_id: &str,
        table: &str,
    ) -> Hook<Vec<SubRow>> {
        let Some(spec) = self.read_spec(type_name)? else {
            return Err(self.defect_of(
                frame,
                index,
                format!("sub_rows_of: no type has the name {type_name}"),
            ));
        };
        let Some((_, entry)) = spec.use_of(use_id) else {
            let ids: Vec<String> = spec.uses.iter().map(|u| u.id().to_owned()).collect();
            return Err(self.defect_of(
                frame,
                index,
                format!(
                    "sub_rows_of: {type_name} has no behavior use {use_id} (its uses: {})",
                    listed(&ids)
                ),
            ));
        };
        if let Some(declaration) = self.core.declaration(&entry.behavior) {
            if declaration
                .find_table(table)
                .is_some_and(|table| table.shared)
            {
                return Err(self.defect_of(
                    frame,
                    index,
                    format!(
                        "sub_rows_of: {table} is a shared table of {}, not a sub-table of a row",
                        entry.behavior
                    ),
                ));
            }
            if !declaration.has_table(table) {
                return Err(self.defect_of(
                    frame,
                    index,
                    format!(
                        "sub_rows_of: {table} is not a sub-table {} declares ({})",
                        entry.behavior,
                        listed(&declaration.table_names())
                    ),
                ));
            }
        }
        let reached = self.find_row(type_name, key).map(|at| {
            let rows = self.rows.borrow();
            (rows[at].version.is_none(), rows[at].write.is_gone())
        });
        let mut rows: BTreeMap<String, Map<String, Value>> = BTreeMap::new();
        match reached {
            Some((_, true)) => return Ok(Vec::new()),
            Some((true, false)) => {}
            _ => {
                let request = ReadRequest::sub_rows(type_name, key, use_id, table);
                for row in self.read_sub_rows(&request)? {
                    rows.insert(row.key.clone(), present(&row.values));
                }
            }
        }
        Ok(self.with_pending(RowRef::new(type_name, Some(key)), use_id, table, rows))
    }

    // with_pending applies the run's writes of one sub-table of a use on a
    // row, in order, to its rows as read: an insert adds, an update merges,
    // a delete removes, a null value is no value.
    pub(crate) fn with_pending(
        &self,
        at: RowRef,
        use_id: &str,
        table: &str,
        mut rows: BTreeMap<String, Map<String, Value>>,
    ) -> Vec<SubRow> {
        for write in self
            .pending
            .borrow()
            .sub_rows
            .iter()
            .filter(|write| write.row == at && write.use_id == use_id && write.table == table)
        {
            match &write.change {
                SubRowChange::Insert { values } => {
                    rows.insert(write.key.clone(), present(values));
                }
                SubRowChange::Update { values } => {
                    if let Some(row) = rows.get_mut(&write.key) {
                        for (name, value) in values {
                            if value.is_null() {
                                row.remove(name);
                            } else {
                                row.insert(name.clone(), value.clone());
                            }
                        }
                    }
                }
                SubRowChange::Delete => {
                    rows.remove(&write.key);
                }
            }
        }
        rows.into_iter()
            .map(|(key, values)| SubRow { key, values })
            .collect()
    }

    /// The row of a key of one of a use's shared tables (D103's step 4), as
    /// the run has it: the host's ([`ReadRequest::SharedRow`]), with the
    /// run's own writes of it applied in order, an insert at version 1 and
    /// each update one more, a null value no value. A table the use's
    /// behavior does not declare shared is a defect. A shared table is the
    /// type's table's as a whole, so an operation of the table reads it too.
    pub fn shared_row(
        &self,
        frame: Frame<'_>,
        index: usize,
        table: &str,
        key: &str,
    ) -> Hook<Option<SharedRow>> {
        self.shared_table(frame, index, "shared_row", table)?;
        let use_id = frame.uses[index].spec.id();
        self.shared_row_of(&frame.spec.name, use_id, table, key)
    }

    /// The row of a key of a use's shared table by the type and the use, as
    /// the run has it: the host's with the run's own writes applied. The
    /// caller holds the table to the use's declaration.
    pub(crate) fn shared_row_of(
        &self,
        type_name: &str,
        use_id: &str,
        table: &str,
        key: &str,
    ) -> Hook<Option<SharedRow>> {
        let request = ReadRequest::shared_row(type_name, use_id, table, key);
        let mut row = match self.read(&request)? {
            Answer::SharedRow(row) => row
                .as_ref()
                .map(|row| SharedRow::new(row.key.clone(), row.values.clone(), row.version)),
            _ => return Err(mismatched(&request)),
        };
        for write in self.pending.borrow().shared_rows.iter().filter(|write| {
            write.type_name == type_name
                && write.use_id == use_id
                && write.table == table
                && write.key == key
        }) {
            match &write.change {
                SharedRowChange::Insert { values } => {
                    row = Some(SharedRow::new(key, values.clone(), 1));
                }
                SharedRowChange::Update { values, .. } => {
                    if let Some(held) = row.as_mut() {
                        for (name, value) in values {
                            if value.is_null() {
                                held.values.remove(name);
                            } else {
                                held.values.insert(name.clone(), value.clone());
                            }
                        }
                        held.version += 1;
                    }
                }
                SharedRowChange::Delete { .. } => row = None,
            }
        }
        Ok(row)
    }

    /// Writes a row of one of a use's shared tables: an insert, or an update
    /// held to the version it was read at. Its values are held to the
    /// table's declared fields, as a sub-table row's are, and its key is a
    /// non-empty string.
    pub fn write_shared(
        &self,
        frame: Frame<'_>,
        index: usize,
        call: &str,
        table: &str,
        key: &str,
        change: SharedRowChange,
    ) -> Hook<()> {
        let declared = self.shared_table(frame, index, call, table)?;
        let none = Map::new();
        let values = match &change {
            SharedRowChange::Insert { values } | SharedRowChange::Update { values, .. } => values,
            SharedRowChange::Delete { .. } => &none,
        };
        if declared.is_checked() {
            for name in values.keys() {
                if declared.key.as_deref() == Some(name.as_str()) {
                    return Err(self.defect_of(
                        frame,
                        index,
                        format!("{call}: {name} is the row's key, which the write names"),
                    ));
                }
                if !declared.fields.contains(name) {
                    return Err(self.defect_of(
                        frame,
                        index,
                        format!(
                            "{call}: {table} has no field {name} (its fields: {})",
                            listed(&declared.values())
                        ),
                    ));
                }
            }
        }
        if key.is_empty() {
            return Err(self.defect_of(
                frame,
                index,
                format!("{call}: a row of {table} takes a key: a non-empty string"),
            ));
        }
        self.pending.borrow_mut().shared_rows.push(SharedRowWrite {
            type_name: frame.spec.name.clone(),
            use_id: frame.uses[index].spec.id().to_owned(),
            table: table.to_owned(),
            key: key.to_owned(),
            change,
        });
        Ok(())
    }

    // shared_table is a use's declared table of a name, which must be
    // shared; any other is the use's defect.
    fn shared_table<'f>(
        &self,
        frame: Frame<'f>,
        index: usize,
        call: &str,
        table: &str,
    ) -> Hook<&'f TableDecl> {
        let declaration = self.declaration(frame, index);
        match declaration.find_table(table) {
            Some(declared) if declared.shared => Ok(declared),
            Some(_) => Err(self.defect_of(
                frame,
                index,
                format!("{call}: {table} is a sub-table of each row, not a shared table"),
            )),
            None => Err(self.defect_of(
                frame,
                index,
                format!(
                    "{call}: {table} is not a table it declares ({})",
                    listed(&declaration.table_names())
                ),
            )),
        }
    }

    /// The first write the run has made, named for a defect's message;
    /// `None` when it has made none.
    pub fn written(&self) -> Option<String> {
        for row in self.rows.borrow().iter() {
            if let Some(field) = row.set.values().flat_map(|fields| fields.keys()).next() {
                return Some(format!("set({field})"));
            }
            if !matches!(row.write, Write::Read | Write::Table) {
                return Some(format!(
                    "a write of {} {}",
                    row.type_name,
                    row.key.as_deref().unwrap_or_default()
                ));
            }
        }
        let pending = self.pending.borrow();
        if let Some(write) = pending.sub_rows.first() {
            return Some(format!("a write of sub-table {}", write.table));
        }
        if let Some(write) = pending.shared_rows.first() {
            return Some(format!("a write of shared table {}", write.table));
        }
        if let Some(event) = pending.events.first() {
            return Some(format!("emit({})", event.kind));
        }
        pending.deadlines.first().map(|change| match change {
            DeadlineChange::Arm { name, .. } => format!("arm({name})"),
            DeadlineChange::Clear { name, .. } => format!("clear({name})"),
        })
    }

    // unchanged_write refuses a write the core makes for a hook (a writing
    // call on another row, a create) after the command's operation said it
    // writes nothing.
    fn unchanged_write(&self, frame: Frame<'_>, index: usize, what: &str) -> Hook<()> {
        if self.unchanged.get() {
            Err(self.defect_of(
                frame,
                index,
                format!("unchanged() and a write in one run: {what}"),
            ))
        } else {
            Ok(())
        }
    }

    /// The uses of a type whose behaviors' declarations implement a
    /// contract (D104), in the type's list order: each use's id. The
    /// command's own type reads no host; another's spec is read, and a type
    /// no host has implements none.
    pub fn implementers(&self, type_name: &str, contract: &str) -> Hook<Vec<String>> {
        let Some(spec) = self.read_spec(type_name)? else {
            return Ok(Vec::new());
        };
        Ok(spec
            .uses
            .iter()
            .filter(|entry| {
                self.core
                    .declaration(&entry.behavior)
                    .is_some_and(|declaration| declaration.implements(contract))
            })
            .map(|entry| entry.id().to_owned())
            .collect())
    }

    /// The sub-tables a read across a type takes with each row so its uses
    /// that implement a contract can answer about it: every sub-table each
    /// such use's behavior declares, in list order and declaration order.
    pub fn contract_tables(&self, type_name: &str, contract: &str) -> Hook<Vec<TableRef>> {
        let Some(spec) = self.read_spec(type_name)? else {
            return Ok(Vec::new());
        };
        let mut tables = Vec::new();
        for entry in &spec.uses {
            let Some(declaration) = self.core.declaration(&entry.behavior) else {
                continue;
            };
            if declaration.implements(contract) {
                tables.extend(
                    declaration
                        .tables
                        .iter()
                        .map(|table| TableRef::new(entry.id(), &table.name)),
                );
            }
        }
        Ok(tables)
    }

    /// Asks every use of a row's type that implements a contract a query
    /// about the row (D104), as a read across the table gave it, at the
    /// command's time: each implementer's use id and answer, in list order;
    /// none when no use implements it. The asking use's declaration lists
    /// the contract among those it asks, or the ask is its defect; an
    /// implementer that answers no such query is the implementer's.
    pub fn ask(
        &self,
        frame: Frame<'_>,
        index: usize,
        type_name: &str,
        row: &KeyedRow,
        query: &ContractQuery<'_>,
    ) -> Hook<Vec<(String, Value)>> {
        let asker = self.declaration(frame, index);
        if !asker.asks_contract(query.contract) {
            return Err(self.defect_of(
                frame,
                index,
                format!(
                    "ask({contract}): it declares no contract {contract} it asks (its contracts asked: {})",
                    listed(&asker.asks),
                    contract = query.contract
                ),
            ));
        }
        self.on_type(type_name, |_, uses| {
            let mut answers = Vec::new();
            for bound in uses {
                if !bound.registered.declaration.implements(query.contract) {
                    continue;
                }
                let empty = BTreeMap::new();
                let tables = row.tables.get(bound.spec.id()).unwrap_or(&empty);
                let answer = bound
                    .registered
                    .behavior
                    .answer(&*bound.config, query, &row.row, tables, self.command.now)
                    .ok_or_else(|| {
                        Stop::from(Refusal::defect(
                            &bound.spec.behavior,
                            CONFIG_OF_ANOTHER_TYPE,
                        ))
                    })?;
                let Some(answer) = answer else {
                    return Err(Refusal::defect(
                        &bound.spec.behavior,
                        format!(
                            "it implements contract {} and answers no query {}",
                            query.contract, query.query
                        ),
                    )
                    .into());
                };
                answers.push((bound.spec.id().to_owned(), answer));
            }
            Ok(answers)
        })
    }

    pub fn has_rows(&self, type_name: &str) -> Hook<bool> {
        let request = ReadRequest::has_rows(type_name);
        match self.read(&request)? {
            Answer::HasRows(found) => Ok(*found),
            _ => Err(mismatched(&request)),
        }
    }

    /// A type's live version: the command's own spec for its own type, so a
    /// run reads one version of it, and otherwise the host's answer.
    pub fn read_spec(&self, type_name: &str) -> Hook<Option<&'a TypeSpec>> {
        if type_name == self.top.spec.name {
            return Ok(Some(self.top.spec));
        }
        let request = ReadRequest::spec(type_name);
        match self.read(&request)? {
            Answer::Spec(spec) => Ok(spec.as_ref()),
            _ => Err(mismatched(&request)),
        }
    }

    pub fn lock(&self, key: LockKey) -> Hook<()> {
        if self.answers.holds(&key) {
            return Ok(());
        }
        let mut missing = self.missing.borrow_mut();
        if !missing.locks.contains(&key) {
            missing.locks.push(key.clone());
        }
        Err(Stop::Lock(vec![key]))
    }

    pub fn can(&self, frame: Frame<'_>, index: usize, permission: &str) -> Hook<bool> {
        if permission.is_empty() {
            return Err(self.defect_of(
                frame,
                index,
                "can() takes a permission: a non-empty string",
            ));
        }
        Ok(self.command.caller.holds(self.core.matcher(), permission))
    }

    // give sets each value a create gave a field anchor whose behavior
    // takes it from a create (given_at_create) on the row the create
    // makes, before any of its hooks run.
    fn give(&self, row: usize, given: Given) {
        for (use_id, field, value) in given {
            self.set_owned(row, &use_id, &field, value);
        }
    }

    pub fn set_owned(&self, row: usize, use_id: &str, field: &str, value: Value) {
        let mut rows = self.rows.borrow_mut();
        let touched = Rc::make_mut(&mut rows[row]);
        touched
            .owned
            .entry(use_id.to_owned())
            .or_default()
            .insert(field.to_owned(), value.clone());
        touched
            .set
            .entry(use_id.to_owned())
            .or_default()
            .insert(field.to_owned(), value);
    }

    /// An operation's write of its row's own fields ([`crate::Cx::update`]):
    /// the merge patch applied to the fields as the run has them, held to an
    /// update's validation, the core's own issue first (a field anchor's
    /// field), then to every use's guard, handed no precondition and told the
    /// `call` the operation's handler runs for. One that changes nothing asks
    /// no guard and writes nothing. The row's write carries each field the
    /// patch names at its value after it, and the row keeps its fields from
    /// before the first such write for its after-change hooks, and each field
    /// the patch names records where it came from: the writing use's
    /// behavior, with the entry `attribution` gives it (D73). Answers whether
    /// it changed the fields.
    pub fn update_own(
        &self,
        frame: Frame<'_>,
        index: usize,
        call: OperationCall<'_>,
        patch: &Map<String, Value>,
        attribution: &Map<String, Value>,
    ) -> Hook<bool> {
        self.creates_alone(frame, index, "update()")?;
        let (before, after) = self.validate_own(frame, index, patch)?;
        if after == before {
            return Ok(false);
        }
        self.guards_presenting(
            frame,
            &GuardRequest::Update {
                patch,
                after: &after,
                writer: Some(frame.uses[index].spec.id()),
                call: Some(call),
            },
            false,
            None,
        )?;
        let behavior = frame.uses[index].spec.behavior.as_str();
        let mut rows = self.rows.borrow_mut();
        let touched = Rc::make_mut(&mut rows[frame.row]);
        touched.initial.get_or_insert(before);
        for field in patch.keys() {
            let mut entry = Map::new();
            entry.insert("behavior".into(), Value::from(behavior));
            if let Some(Value::Object(given)) = attribution.get(field) {
                entry.extend(given.clone());
            }
            touched
                .attribution
                .insert(field.clone(), Value::Object(entry));
        }
        touched.write_after(patch, after);
        Ok(true)
    }

    /// The attribution of the own fields an operation changed on a row
    /// (D73): each field whose value differs from the row's own fields
    /// before the operation, with its last write's entry; `None` when the
    /// operation changed none.
    pub(crate) fn attribution_of(&self, row: usize) -> Option<Map<String, Value>> {
        let rows = self.rows.borrow();
        let touched = &rows[row];
        let initial = touched.initial.as_ref()?;
        let changed: Map<String, Value> = touched
            .attribution
            .iter()
            .filter(|(field, _)| initial.get(*field) != touched.own.get(*field))
            .map(|(field, entry)| (field.clone(), entry.clone()))
            .collect();
        (!changed.is_empty()).then_some(changed)
    }

    /// Holds a merge patch of a row's own fields to an update's validation
    /// ([`crate::Cx::validate_update`]), the core's own issue first, and
    /// answers the fields before and after it; it writes nothing.
    pub fn validate_own(
        &self,
        frame: Frame<'_>,
        index: usize,
        patch: &Map<String, Value>,
    ) -> Hook<(Map<String, Value>, Map<String, Value>)> {
        let before = {
            let rows = self.rows.borrow();
            let touched = &rows[frame.row];
            if !matches!(
                touched.write,
                Write::Read | Write::Create | Write::Update(_) | Write::Restore(_)
            ) {
                return Err(self.defect_of(
                    frame,
                    index,
                    "the row is deleted, so a patch of its own fields changes nothing",
                ));
            }
            touched.own.clone()
        };
        let after = merge_patch(&before, patch);
        self.validation(
            frame,
            &ValidationRequest::Update {
                before: &before,
                after: &after,
            },
            anchored_writes(frame, patch),
        )?;
        Ok((before, after))
    }

    /// A key for a row a use makes: derived from the command's request id,
    /// the use and a label, and counted, so each key of a run is new and a
    /// run again makes the same ones.
    pub fn new_key(&self, frame: Frame<'_>, index: usize, label: &str) -> Hook<String> {
        if label.is_empty() {
            return Err(self.defect_of(frame, index, "new_key takes a label: a non-empty string"));
        }
        let request = &self.command.request;
        if request.is_empty() {
            return Err(self.defect_of(
                frame,
                index,
                "new_key: the command carries no request id to derive a key from, which the host gives with each command",
            ));
        }
        let use_id = frame.uses[index].spec.id();
        let mut keys = self.keys.borrow_mut();
        let count = keys
            .entry((frame.spec.name.clone(), use_id.to_owned(), label.to_owned()))
            .or_default();
        *count += 1;
        Ok(format!("{request}:{use_id}:{label}:{count}"))
    }

    /// A key an operation of the namespace makes (D77's primitive 3), as
    /// [`Run::new_key`] makes a use's: by the behavior in place of the use.
    pub fn namespace_key(&self, behavior: &str, label: &str) -> Hook<String> {
        if label.is_empty() {
            return Err(
                Refusal::defect(behavior, "new_key takes a label: a non-empty string").into(),
            );
        }
        let request = &self.command.request;
        if request.is_empty() {
            return Err(Refusal::defect(
                behavior,
                "new_key: the command carries no request id to derive a key from, which the host gives with each command",
            )
            .into());
        }
        let mut keys = self.keys.borrow_mut();
        let count = keys
            .entry((String::new(), behavior.to_owned(), label.to_owned()))
            .or_default();
        *count += 1;
        Ok(format!("{request}:{behavior}:{label}:{count}"))
    }

    pub fn defect_of(&self, frame: Frame<'_>, index: usize, message: impl Into<String>) -> Stop {
        Refusal::defect(&frame.uses[index].spec.behavior, message).into()
    }

    /// A use's veto of an action, its reason and code held to its
    /// declaration: one that breaks it is a defect instead.
    pub fn veto_refusal(&self, frame: Frame<'_>, index: usize, action: &str, veto: Veto) -> Stop {
        if let Err(stop) = self.check_veto(frame, index, "a veto", &veto) {
            return stop;
        }
        let entry = frame.uses[index].spec;
        // A row the command takes along may be one its caller cannot read,
        // so the core does not name it (#1360); the behavior may.
        let key = frame
            .key
            .filter(|_| !self.taken.borrow().contains(&frame.row));
        Refusal::veto(
            &entry.behavior,
            entry.id(),
            action,
            &frame.spec.name,
            key,
            veto,
        )
        .into()
    }

    fn check_veto(&self, frame: Frame<'_>, index: usize, what: &str, veto: &Veto) -> Hook<()> {
        if veto.reason.is_empty() {
            return Err(self.defect_of(
                frame,
                index,
                format!("{what} has a reason: a non-empty string"),
            ));
        }
        let Some(code) = &veto.code else {
            return Ok(());
        };
        let declared = &self.declaration(frame, index).vetoes;
        if declared.contains(code) {
            return Ok(());
        }
        Err(self.defect_of(
            frame,
            index,
            format!(
                "a veto's code {} is not one its declaration lists ({})",
                quoted(code),
                listed(declared)
            ),
        ))
    }

    // save is what a refused call undoes; undo undoes it.
    fn save(&self) -> Saved {
        let pending = self.pending.borrow();
        Saved {
            rows: self.rows.borrow().clone(),
            sub_rows: pending.sub_rows.len(),
            shared_rows: pending.shared_rows.len(),
            events: pending.events.len(),
            deadlines: pending.deadlines.len(),
            signals: pending.signals.len(),
            receipts: pending.receipts.len(),
        }
    }

    fn undo(&self, saved: Saved) {
        // Only newly reached rows need removing. A duplicate whose first
        // occurrence predates this save must keep its original position.
        let mut rows = self.rows.borrow_mut();
        let mut index = self.by_key.borrow_mut();
        for row in &rows[saved.rows.len()..] {
            if let Some(key) = &row.key {
                if let Some(entries) = index.get_mut(&row.type_name) {
                    if entries.get(key).is_some_and(|&at| at >= saved.rows.len()) {
                        entries.remove(key);
                    }
                    if entries.is_empty() {
                        index.remove(&row.type_name);
                    }
                }
            }
        }
        *rows = saved.rows;
        let mut pending = self.pending.borrow_mut();
        pending.sub_rows.truncate(saved.sub_rows);
        pending.shared_rows.truncate(saved.shared_rows);
        pending.events.truncate(saved.events);
        pending.deadlines.truncate(saved.deadlines);
        pending.signals.truncate(saved.signals);
        pending.receipts.truncate(saved.receipts);
    }

    // undoing runs a call and undoes its effects when it stops: refused, or
    // waiting on a read or a lock, so a hook that goes on past it (D104,
    // Stop::is_waiting) goes on from the state before it. The reads and
    // locks it asked for stay asked for (missing). Cx::together runs several
    // as one.
    pub(crate) fn undoing<T>(&self, call: impl FnOnce() -> Hook<T>) -> Hook<T> {
        let saved = self.save();
        let result = call();
        if result.is_err() {
            self.undo(saved);
        }
        result
    }

    // creates_alone refuses, as a defect, a write the handler of an operation
    // that only makes rows (OperationDecl::creates, #1360) asks of a row that
    // was there. The command's own operation is the first level of the calls,
    // so what a create of a row goes on to write, deeper, is the create's.
    fn creates_alone(&self, from: Frame<'_>, index: usize, what: &str) -> Hook<()> {
        if self.creates.get() && self.depth.get() == 1 {
            return Err(self.defect_of(
                from,
                index,
                format!("an operation beside its row that creates rows writes no other: {what}"),
            ));
        }
        Ok(())
    }

    // creates_alone_on is creates_alone for a write of a row by its type and
    // key, which one the run created may take.
    fn creates_alone_on(
        &self,
        from: Frame<'_>,
        index: usize,
        (type_name, key): (&str, &str),
        what: &str,
    ) -> Hook<()> {
        let created = self
            .find_row(type_name, key)
            .is_some_and(|row| self.rows.borrow()[row].write == Write::Create);
        if created {
            return Ok(());
        }
        self.creates_alone(from, index, what)
    }

    // nested runs a call one level deeper, refusing one past the limit.
    fn nested<T>(
        &self,
        frame: Frame<'_>,
        index: usize,
        what: &str,
        call: impl FnOnce() -> Hook<T>,
    ) -> Hook<T> {
        let depth = self.depth.get();
        if depth >= MAX_CALL_DEPTH {
            return Err(self.defect_of(
                frame,
                index,
                format!("{what}: calls nest more than {MAX_CALL_DEPTH} deep"),
            ));
        }
        self.depth.set(depth + 1);
        let result = call();
        self.depth.set(depth);
        result
    }

    /// A call of an operation of a use of the calling use's row; `fired`
    /// for one a deadline's handler makes, `as_caller` for one the calling
    /// use makes as the command's caller's own request
    /// ([`crate::Cx::call_as_caller`], D104).
    #[allow(clippy::too_many_arguments)]
    pub fn call(
        &self,
        from: Frame<'_>,
        from_index: usize,
        writable: bool,
        fired: bool,
        as_caller: bool,
        precondition: Option<(&str, &Value)>,
        use_id: &str,
        operation: &str,
        params: &Value,
    ) -> Hook<Value> {
        self.off_table(from, from_index, &format!("call({use_id}.{operation})"))?;
        let (index, declared) = self.find_operation(from, use_id, operation)?;
        if let Some(entry) = precondition {
            self.check_entries(from, [entry], declared.beside.then_some((index, operation)))?;
        }
        if declared.writes && !writable {
            return Err(self.defect_of(
                from,
                from_index,
                format!("a read-only operation cannot call {use_id}.{operation}, which writes"),
            ));
        }
        if declared.writes && !declared.beside {
            self.creates_alone(from, from_index, &format!("call({use_id}.{operation})"))?;
        }
        let caller = from.uses[from_index].spec.id();
        self.undoing(|| {
            let calling = Calling {
                caller: Some(caller),
                caller_type: None,
                fired,
                as_caller,
                precondition,
            };
            self.invoke(from, index, declared, params, calling, writable)
                .map(|invoked| invoked.result)
        })
    }

    /// A call of an operation of a use of another row, of any type: its
    /// parameter check, every guard of that row's type, its handler, and
    /// for a writing operation that row's after-change hooks, the row's
    /// update held to the version the host read it at. A call on the
    /// calling use's own row is a [`Run::call`], `fired` as it was made.
    #[allow(clippy::too_many_arguments)]
    pub fn call_on(
        &self,
        from: Frame<'_>,
        from_index: usize,
        writable: bool,
        fired: bool,
        type_name: &str,
        key: &str,
        use_id: &str,
        operation: &str,
        params: &Value,
    ) -> Hook<Value> {
        if type_name.is_empty() || key.is_empty() {
            return Err(self.defect_of(
                from,
                from_index,
                "call_on takes a type's name and a row's key: non-empty strings",
            ));
        }
        if from.spec.name == type_name && from.key == Some(key) {
            return self.call(
                from, from_index, writable, fired, false, None, use_id, operation, params,
            );
        }
        let caller = from.uses[from_index].spec.id();
        let caller_type = from.spec.name.as_str();
        self.undoing(|| {
            self.on_type(type_name, |spec, uses| {
                let row = self.reach(type_name, key)?;
                let frame = Frame {
                    spec,
                    uses,
                    row,
                    key: Some(key),
                };
                let (index, declared) = self.find_operation(frame, use_id, operation)?;
                if declared.writes && !writable {
                    return Err(self.defect_of(
                        from,
                        from_index,
                        format!(
                            "a read-only operation cannot call {use_id}.{operation} of {type_name} {key}, which writes"
                        ),
                    ));
                }
                if declared.writes && !declared.beside {
                    self.creates_alone_on(
                        from,
                        from_index,
                        (type_name, key),
                        &format!("{use_id}.{operation} of {type_name} {key}"),
                    )?;
                }
                let calling = Calling {
                    caller: Some(caller),
                    caller_type: Some(caller_type),
                    fired: false,
                    as_caller: false,
                    precondition: None,
                };
                let invoked = self.invoke(frame, index, declared, params, calling, writable)?;
                // A call its use settled wrote nothing: the row is not
                // written and its after-change hooks do not run. Nor is
                // one beside the row, which writes its use's tables alone.
                if declared.writes && !declared.beside && !invoked.settled {
                    self.unchanged_write(
                        from,
                        from_index,
                        &format!("{use_id}.{operation} of {type_name} {key}"),
                    )?;
                    self.mark_updated(row);
                    let initial = self.rows.borrow()[row].initial.clone();
                    let attribution = self.attribution_of(row);
                    self.after_change(
                        frame,
                        &Change::Operation {
                            use_id,
                            operation,
                            params,
                            before: initial.as_ref(),
                            attribution: attribution.as_ref(),
                        },
                        operation,
                    )?;
                }
                Ok(invoked.result)
            })
        })
    }

    /// A create of a row of any type, by its key: its create parameters,
    /// its type's validation, guards, initializers and after-change hooks,
    /// as a caller's create runs them.
    #[allow(clippy::too_many_arguments)]
    pub fn create_row(
        &self,
        from: Frame<'_>,
        from_index: usize,
        writable: bool,
        type_name: &str,
        key: &str,
        own: &Map<String, Value>,
        params: &Map<String, Value>,
    ) -> Hook<()> {
        if !writable {
            return Err(self.defect_of(
                from,
                from_index,
                format!("create_row({type_name} {key}): a read-only operation writes nothing"),
            ));
        }
        if type_name.is_empty() || key.is_empty() {
            return Err(self.defect_of(
                from,
                from_index,
                "create_row takes a type's name and a row's key: non-empty strings",
            ));
        }
        self.unchanged_write(from, from_index, &format!("create_row({type_name} {key})"))?;
        if self.find_row(type_name, key).is_some() {
            return Err(
                Refusal::new(Code::Conflict, format!("{type_name} {key} already exists")).into(),
            );
        }
        self.nested(from, from_index, &format!("create of {type_name}"), || {
            self.undoing(|| {
                self.on_type(type_name, |spec, uses| {
                    let (own, given) = given_at_create(uses, own);
                    let row = self.touch(Touched::created(type_name, Some(key), &own));
                    self.give(row, given);
                    let frame = Frame {
                        spec,
                        uses,
                        row,
                        key: Some(key),
                    };
                    self.create_on(frame, &own, params)
                })
            })
        })
    }

    /// A use's update of a row's own fields, the calling use's row or
    /// another of any type ([`crate::Cx::update_on`], #818), as a caller's
    /// update runs: the merge patch applied to the fields as the run has
    /// them, held to an update's validation, the core's own issue first (a
    /// field anchor's field), then to every guard of the row's type, each
    /// asked about a caller's update and handed no precondition, then the
    /// row's after-change hooks, which hear an update. One that changes
    /// nothing asks no guard and writes nothing. Another row's update is
    /// held to the version the host read it at. Answers whether it changed
    /// the fields; a refused one is undone as a refused call is.
    pub fn update_on(
        &self,
        from: Frame<'_>,
        from_index: usize,
        writable: bool,
        type_name: &str,
        key: &str,
        patch: &Map<String, Value>,
    ) -> Hook<bool> {
        let what = format!("update_on({type_name} {key})");
        if !writable {
            return Err(self.defect_of(
                from,
                from_index,
                format!("{what}: a read-only operation writes nothing"),
            ));
        }
        if type_name.is_empty() || key.is_empty() {
            return Err(self.defect_of(
                from,
                from_index,
                "update_on takes a type's name and a row's key: non-empty strings",
            ));
        }
        self.unchanged_write(from, from_index, &what)?;
        self.creates_alone_on(from, from_index, (type_name, key), &what)?;
        let update = |frame: Frame<'_>| -> Hook<bool> {
            let before = {
                let rows = self.rows.borrow();
                let touched = &rows[frame.row];
                if !matches!(
                    touched.write,
                    Write::Read | Write::Create | Write::Update(_) | Write::Restore(_)
                ) {
                    return Err(self.defect_of(
                        from,
                        from_index,
                        format!(
                            "{what}: the row is deleted, so a patch of its own fields changes nothing"
                        ),
                    ));
                }
                touched.own.clone()
            };
            let after = merge_patch(&before, patch);
            self.validation(
                frame,
                &ValidationRequest::Update {
                    before: &before,
                    after: &after,
                },
                anchored_writes(frame, patch),
            )?;
            if after == before {
                return Ok(false);
            }
            self.guards_presenting(
                frame,
                &GuardRequest::Update {
                    patch,
                    after: &after,
                    writer: None,
                    call: None,
                },
                false,
                None,
            )?;
            {
                let mut rows = self.rows.borrow_mut();
                let touched = Rc::make_mut(&mut rows[frame.row]);
                touched.write_after(patch, after);
            }
            self.after_change(
                frame,
                &Change::Update {
                    patch,
                    before: &before,
                },
                "update",
            )?;
            Ok(true)
        };
        self.nested(from, from_index, &what, || {
            self.undoing(|| {
                if from.spec.name == type_name && from.key == Some(key) {
                    return update(from);
                }
                self.on_type(type_name, |spec, uses| {
                    let row = self.reach(type_name, key)?;
                    update(Frame {
                        spec,
                        uses,
                        row,
                        key: Some(key),
                    })
                })
            })
        })
    }

    // on_type runs a call with a type's spec and its uses bound: the
    // command's own, or another type's, read and bound for the call.
    fn on_type<T>(
        &self,
        type_name: &str,
        call: impl FnOnce(&TypeSpec, &[Bound<'_>]) -> Hook<T>,
    ) -> Hook<T> {
        if type_name == self.top.spec.name {
            return call(self.top.spec, self.top.uses);
        }
        let Some(spec) = self.read_spec(type_name)? else {
            return Err(Refusal::not_found(format!("type {type_name} does not exist")).into());
        };
        let uses = self.others.bind(type_name)?;
        call(spec, &uses)
    }

    // touch adds a row the run reached and returns its place.
    fn touch(&self, touched: Touched) -> usize {
        let mut rows = self.rows.borrow_mut();
        let at = rows.len();
        if let Some(key) = &touched.key {
            self.by_key
                .borrow_mut()
                .entry(touched.type_name.clone())
                .or_default()
                .entry(key.clone())
                .or_insert(at);
        }
        rows.push(Rc::new(touched));
        at
    }

    fn find_row(&self, type_name: &str, key: &str) -> Option<usize> {
        self.by_key.borrow().get(type_name)?.get(key).copied()
    }

    // reach is the place of a row of any type: one the run reached, or one
    // it reads now. A row the type has none of, or the run deleted, is not
    // found.
    fn reach(&self, type_name: &str, key: &str) -> Hook<usize> {
        let gone =
            || -> Stop { Refusal::not_found(format!("{type_name} {key} does not exist")).into() };
        if let Some(at) = self.find_row(type_name, key) {
            if self.rows.borrow()[at].write.is_gone() {
                return Err(gone());
            }
            return Ok(at);
        }
        let Some(row) = self.read_row(&ReadRequest::row(type_name, key))? else {
            return Err(gone());
        };
        Ok(self.touch(Touched::read(type_name, key, row)))
    }

    // mark_updated makes a row the run read an update with no own patch;
    // one it creates or updates already stays so.
    fn mark_updated(&self, row: usize) {
        let mut rows = self.rows.borrow_mut();
        if rows[row].write == Write::Read {
            Rc::make_mut(&mut rows[row]).write = Write::Update(Map::new());
        }
    }

    // ---- the command's flow ----

    pub fn execute(&self) -> Hook<ChangeSet> {
        let action = &self.command.action;
        if !matches!(
            action,
            Action::Update { .. }
                | Action::Delete { .. }
                | Action::Restore { .. }
                | Action::Operation { .. }
        ) && !self.command.preconditions.is_empty()
        {
            return Err(Refusal::preconditions(
                &self.top.spec.name,
                vec![SchemaIssue::new(
                    "",
                    format!(
                        "a {} takes no preconditions: an update, a delete, a restore or an operation of a row presents them",
                        action.kind()
                    ),
                )],
            )
            .into());
        }
        match action {
            Action::Define => Ok(ChangeSet::default()),
            Action::Publish { from } => {
                self.publish(from.as_ref())?;
                Ok(ChangeSet::default())
            }
            Action::Create { id, own, params } => {
                let (own, given) = given_at_create(self.top.uses, own);
                let row = self.touch(Touched::created(&self.top.spec.name, id.as_deref(), &own));
                self.give(row, given);
                self.create_on(self.top, &own, params)?;
                Ok(self.changes(Value::Null))
            }
            Action::Update {
                key,
                patch,
                list_ops,
            } => self.update(key, patch, list_ops),
            Action::Delete { key } => self.delete(key),
            Action::Restore { key, patch } => self.restore(key, patch),
            Action::Operation {
                key,
                use_id,
                operation,
                params,
            } => self.operation(key, use_id, operation, params),
            Action::TableOperation {
                use_id,
                operation,
                params,
            } => self.table_operation(use_id, operation, params),
            Action::Deadline {
                key,
                use_id,
                name,
                payload,
                ..
            } => self.deadline(key, use_id, name, payload),
            Action::Change { key, change } => self.change(key, change),
            Action::Read { key } => self.read_view(key),
            Action::Signal {
                key,
                use_id,
                name,
                data,
            } => self.signal(key, use_id, name, data),
            Action::NamespaceOperation {
                behavior,
                operation,
                params,
            } => self.namespace_operation(behavior, operation, params),
        }
    }

    // signal runs a caller's signal about a row (D77's primitive 2): the row
    // and its use, the signal declared and a caller's to send, its data
    // within the size and the behavior's check. It writes nothing; the
    // change set's signals hold the one sent.
    fn signal(&self, key: &str, use_id: &str, name: &str, data: &Value) -> Hook<ChangeSet> {
        self.load(key)?;
        let Some((index, entry)) = self.top.spec.use_of(use_id) else {
            return Err(self.no_use(self.top, use_id));
        };
        let behavior = &entry.behavior;
        let Some(declared) = self.declaration(self.top, index).find_signal(name) else {
            return Err(Refusal::not_found(format!(
                "behavior {behavior} declares no signal {name}"
            ))
            .into());
        };
        if declared.access == crate::behavior::SignalAccess::Operation {
            return Err(Refusal::forbidden(format!(
                "signal {name} of {behavior} is sent by {behavior}'s operations alone"
            ))
            .into());
        }
        let bytes = serde_json::to_vec(data).map_or(0, |text| text.len());
        if bytes > MAX_SIGNAL_DATA_BYTES {
            return Err(Refusal::invalid_argument(format!(
                "signal {name} of {behavior}: its data is {bytes} bytes of JSON, more than {MAX_SIGNAL_DATA_BYTES}"
            ))
            .into());
        }
        let bound = &self.top.uses[index];
        let issues = bound
            .registered
            .behavior
            .check_signal(&*bound.config, name, data)
            .ok_or_else(|| self.defect_of(self.top, index, CONFIG_OF_ANOTHER_TYPE))?;
        if !issues.is_empty() {
            let listed: Vec<String> = issues
                .iter()
                .map(|issue| {
                    if issue.path.is_empty() {
                        issue.message.clone()
                    } else {
                        format!("{} {}", issue.path, issue.message)
                    }
                })
                .collect();
            return Err(Refusal::invalid_argument(format!(
                "signal {name} of {behavior}: its data does not match its paramsSchema: {}",
                listed.join("; ")
            ))
            .into());
        }
        self.pending.borrow_mut().signals.push(Signal {
            row: self.top.row_ref(),
            use_id: use_id.to_owned(),
            name: name.to_owned(),
            data: data.clone(),
        });
        Ok(self.changes(Value::Null))
    }

    // namespace_operation runs an operation of the namespace as a whole
    // (D77's primitive 3): its behavior's declared operation, its parameter
    // check, and its handler, on no type and no row. Its writes are its
    // behavior's sub-table and shared rows of the types that compose it.
    fn namespace_operation(
        &self,
        behavior: &str,
        operation: &str,
        params: &Value,
    ) -> Hook<ChangeSet> {
        let Some(registered) = self.core.find(behavior) else {
            return Err(Refusal::not_found(format!(
                "behavior {behavior} is not one this core runs ({})",
                listed(&self.core.names())
            ))
            .into());
        };
        let Some(declared) = registered.declaration.find_namespace_operation(operation) else {
            let names: Vec<String> = registered
                .declaration
                .operations
                .iter()
                .filter(|op| op.namespace)
                .map(|op| op.name.clone())
                .collect();
            return Err(Refusal::not_found(format!(
                "behavior {behavior} has no operation {operation} of the namespace (its operations of the namespace: {})",
                listed(&names)
            ))
            .into());
        };
        let issues = registered
            .behavior
            .check_namespace_params(&declared.name, params);
        if !issues.is_empty() {
            return Err(
                Refusal::operation_params(behavior, behavior, &declared.name, issues).into(),
            );
        }
        let cx = match self.command.namespace.as_deref() {
            Some(namespace) if !namespace.is_empty() => {
                crate::namespace::NamespaceCx::in_namespace(
                    self,
                    &registered.declaration.name,
                    &declared.name,
                    declared.writes,
                    namespace,
                )
            }
            _ => crate::namespace::NamespaceCx::new(
                self,
                &registered.declaration.name,
                &declared.name,
                declared.writes,
            ),
        };
        let result = registered.behavior.namespace(&cx, &declared.name, params)?;
        Ok(self.changes(result))
    }

    // read_view runs a read of a row (D104's step 4): each use's fields, by
    // use id, a use with none left out, as the change set's result. A use
    // whose declaration computes a field at a read gives the ones it
    // computes from the row and its own sub-tables at the command's time
    // (Behavior::read_fields_at: Revisions' pendingProposals, Derived's
    // fields and stale), its sub-tables read through the exchange (#587);
    // and every use the ones it computes through reads (Behavior::read_view:
    // Rollups' values), which win a field both give. It runs no guard and
    // writes nothing.
    fn read_view(&self, key: &str) -> Hook<ChangeSet> {
        let row = self.load(key)?;
        let mut fields = Map::new();
        for (index, bound) in self.top.uses.iter().enumerate() {
            let mut read = self.read_fields_of(index, &row)?;
            read.extend(
                bound
                    .registered
                    .behavior
                    .read_view(self.scope(self.top, index, "read", false))?,
            );
            if !read.is_empty() {
                fields.insert(bound.spec.id().to_owned(), Value::Object(read));
            }
        }
        Ok(self.changes(Value::Object(fields)))
    }

    // read_fields_of is what the use at index of the command's row computes
    // from the row and its own sub-tables at the command's time, as a host
    // asks Core::read_fields_at of a row it read; none, and no read, for a
    // use whose declaration computes no field at a read.
    fn read_fields_of(&self, index: usize, row: &Row) -> Hook<Map<String, Value>> {
        let bound = &self.top.uses[index];
        let declaration = &bound.registered.declaration;
        if declaration.computed.is_empty() {
            return Ok(Map::new());
        }
        let mut tables = BTreeMap::new();
        for table in declaration.tables.iter().filter(|table| !table.shared) {
            tables.insert(
                table.name.clone(),
                self.sub_rows(self.top, index, &table.name)?,
            );
        }
        bound
            .registered
            .behavior
            .read_fields_at(&*bound.config, row, &tables, self.command.now)
            .ok_or_else(|| Refusal::defect(&bound.spec.behavior, CONFIG_OF_ANOTHER_TYPE).into())
    }

    // create_on runs a create on a frame whose row the run just added: the
    // create parameters, validation, guards, initializers and after-change
    // hooks.
    fn create_on(
        &self,
        frame: Frame<'_>,
        own: &Map<String, Value>,
        params: &Map<String, Value>,
    ) -> Hook<()> {
        self.check_create_params(frame, params)?;
        self.validation(
            frame,
            &ValidationRequest::Create { own },
            anchored_writes(frame, own),
        )?;
        self.guards(frame, &GuardRequest::Create { own, params })?;
        let empty = Value::Object(Map::new());
        for (index, bound) in frame.uses.iter().enumerate() {
            let entry = params.get(bound.spec.id()).unwrap_or(&empty);
            bound
                .registered
                .behavior
                .initialize(self.scope(frame, index, "create", true), entry)?;
        }
        self.after_change(frame, &Change::Create, "create")
    }

    fn update(
        &self,
        key: &str,
        patch: &Map<String, Value>,
        list_ops: &BTreeMap<String, ListOp>,
    ) -> Hook<ChangeSet> {
        self.check_preconditions()?;
        let row = self.load(key)?;
        if list_ops.is_empty() {
            return self.apply_update(&row, patch, anchored_writes(self.top, patch));
        }
        let (effective_patch, any_list_changed) = resolve_list_ops(&row.own, patch, list_ops)?;
        let anchored = anchored_writes_with_list_ops(self.top, &effective_patch, list_ops);
        if patch.is_empty() && !any_list_changed {
            if !anchored.is_empty() {
                return Err(Refusal::invalid_instance(&self.top.spec.name, anchored).into());
            }
            self.guards(
                self.top,
                &GuardRequest::Update {
                    patch: &effective_patch,
                    after: &row.own,
                    writer: None,
                    call: None,
                },
            )?;
            return Ok(self.changes(Value::Null));
        }
        self.apply_update(&row, &effective_patch, anchored)
    }

    fn apply_update(
        &self,
        row: &Row,
        patch: &Map<String, Value>,
        anchored: Vec<ValidationIssue>,
    ) -> Hook<ChangeSet> {
        let after = merge_patch(&row.own, patch);
        self.validation(
            self.top,
            &ValidationRequest::Update {
                before: &row.own,
                after: &after,
            },
            anchored,
        )?;
        self.guards(
            self.top,
            &GuardRequest::Update {
                patch,
                after: &after,
                writer: None,
                call: None,
            },
        )?;
        {
            let mut rows = self.rows.borrow_mut();
            let touched = Rc::make_mut(&mut rows[self.top.row]);
            touched.own = after;
            touched.write = Write::Update(patch.clone());
        }
        self.after_change(
            self.top,
            &Change::Update {
                patch,
                before: &row.own,
            },
            "update",
        )?;
        Ok(self.changes(Value::Null))
    }

    fn delete(&self, key: &str) -> Hook<ChangeSet> {
        self.check_preconditions()?;
        self.load(key)?;
        self.guards(self.top, &GuardRequest::Delete)?;
        self.remove(AlongOf::Delete, false)?;
        Ok(self.changes(Value::Null))
    }

    // purge runs a deadline that purges a deleted row (#1360): the row and
    // what its uses have it take along, deleted for good. A row that is not
    // soft-deleted, restored or gone since, writes nothing: the message is
    // spent all the same, as the change set's host spends any.
    fn purge(&self, key: &str) -> Hook<ChangeSet> {
        let type_name = &self.top.spec.name;
        let Some(row) = self.read_row(&ReadRequest::row_deleted(type_name, key))? else {
            return Ok(self.changes(Value::Null));
        };
        self.touch(Touched::read(type_name, key, row));
        self.remove(AlongOf::Purge, true)?;
        Ok(self.changes(Value::Null))
    }

    // remove takes the command's own row away with the rows its uses have
    // it take along (#1360), a delete's or a purge's: the guards of each row
    // taken (a purge asks none), the writes, the after-change hooks of every
    // row, and the check that no hook wrote to one of them.
    fn remove(&self, what: AlongOf, fired: bool) -> Hook<()> {
        let taken = self.take_along(what, fired)?;
        let frames = taken.frames(self.top);
        let (write, change) = match what {
            AlongOf::Purge => (Write::Purge, Change::Purge),
            _ => {
                self.each(&frames, |_, frame| {
                    self.guards_presenting(frame, &GuardRequest::Delete, false, None)
                })?;
                (Write::Delete, Change::Delete)
            }
        };
        let mut removed = Vec::with_capacity(frames.len() + 1);
        if !taken.stays {
            removed.push(self.top);
        }
        removed.extend(&frames);
        {
            let mut rows = self.rows.borrow_mut();
            for frame in &removed {
                Rc::make_mut(&mut rows[frame.row]).write = write.clone();
            }
        }
        self.each(&removed, |_, frame| {
            self.after_change(frame, &change, what.as_str())
        })?;
        // A row that stays is a deleted row still.
        if taken.stays {
            removed.push(self.top);
        }
        self.deleted_writes(&removed, what)
    }

    // restore makes a soft-deleted row live again with the rows its uses
    // bring back (#1360).
    fn restore(&self, key: &str, patch: &Map<String, Value>) -> Hook<ChangeSet> {
        self.check_preconditions()?;
        let type_name = &self.top.spec.name;
        let Some(row) = self.read_row(&ReadRequest::row_deleted(type_name, key))? else {
            return Err(
                Refusal::not_found(format!("{type_name} {key} is not a deleted row")).into(),
            );
        };
        self.touch(Touched {
            write: Write::Restore(Map::new()),
            ..Touched::read(type_name, key, row)
        });
        let after = merge_patch(&row.own, patch);
        if !patch.is_empty() {
            self.validation(
                self.top,
                &ValidationRequest::Update {
                    before: &row.own,
                    after: &after,
                },
                anchored_writes(self.top, patch),
            )?;
        }
        self.guards(
            self.top,
            &GuardRequest::Restore {
                patch,
                after: &after,
            },
        )?;
        {
            let mut rows = self.rows.borrow_mut();
            let touched = Rc::make_mut(&mut rows[self.top.row]);
            touched.own = after;
            touched.write = Write::Restore(patch.clone());
        }
        let taken = self.take_along(AlongOf::Restore, false)?;
        let mut restored = vec![self.top];
        restored.extend(taken.frames(self.top));
        // The own fields each row had before the restore, which a row taken
        // along keeps: it has no patch.
        let before: Vec<Map<String, Value>> = {
            let rows = self.rows.borrow();
            std::iter::once(row.own.clone())
                .chain(taken.rows.iter().map(|(at, _)| rows[*at].own.clone()))
                .collect()
        };
        let none = Map::new();
        self.each(&restored[1..], |at, frame| {
            self.guards_presenting(
                frame,
                &GuardRequest::Restore {
                    patch: &none,
                    after: &before[at + 1],
                },
                false,
                None,
            )
        })?;
        self.clear_purges(&restored);
        self.each(&restored, |at, frame| {
            self.after_change(
                frame,
                &Change::Restore {
                    before: &before[at],
                },
                "restore",
            )
        })?;
        Ok(self.changes(Value::Null))
    }

    // clear_purges clears the deadlines that would purge a row the command
    // restores: the arming a deleted row keeps goes when it is live again.
    fn clear_purges(&self, restored: &[Frame<'_>]) {
        let purges = self.purges(self.top);
        let mut pending = self.pending.borrow_mut();
        for frame in restored {
            for purge in &purges {
                pending.deadlines.push(DeadlineChange::Clear {
                    row: frame.row_ref(),
                    use_id: purge.use_id.clone(),
                    name: purge.name.clone(),
                });
            }
        }
    }

    // purges are the deadlines of a type's uses that purge a deleted row.
    fn purges(&self, frame: Frame<'_>) -> Vec<DeadlineRef> {
        frame
            .uses
            .iter()
            .flat_map(|bound| {
                bound
                    .registered
                    .declaration
                    .purges
                    .iter()
                    .map(|name| DeadlineRef::new(bound.spec.id(), name))
            })
            .collect()
    }

    // each runs a step on every row of a list, past the ones that wait on a
    // read or a lock, so all they ask for is asked in one round, and stops
    // at the first that refuses. A refusal after a row that waits is not the
    // run's outcome yet: finish asks for what is missing first, and the run
    // with the answers may refuse on the earlier row.
    fn each(&self, frames: &[Frame<'_>], step: impl Fn(usize, Frame<'_>) -> Hook<()>) -> Hook<()> {
        let mut waiting = None;
        for (at, frame) in frames.iter().enumerate() {
            match step(at, *frame) {
                Ok(()) => {}
                Err(stop) if stop.is_waiting() => {
                    waiting.get_or_insert(stop);
                }
                Err(stop) => return Err(stop),
            }
        }
        waiting.map_or(Ok(()), Err)
    }

    // take_along asks every use what the command's delete, restore or purge
    // takes along (#1360), and adds each row to the run as the walk read it,
    // with the fields the use sets on it. Every use is asked before any
    // answer is applied, so no use's rows depend on another's.
    fn take_along(&self, what: AlongOf, fired: bool) -> Hook<Taken> {
        let top = self.top;
        let mut asked: Vec<(usize, Along)> = Vec::new();
        let mut waiting = None;
        for (index, bound) in top.uses.iter().enumerate() {
            let scope = Scope {
                fired,
                ..self.scope(top, index, what.as_str(), true)
            };
            match bound.registered.behavior.along(scope, what) {
                Ok(along) => asked.push((index, along)),
                Err(stop) if stop.is_waiting() => {
                    waiting.get_or_insert(stop);
                }
                Err(stop) => return Err(stop),
            }
        }
        if let Some(stop) = waiting {
            return Err(stop);
        }
        let mut places: BTreeMap<String, usize> = self
            .rows
            .borrow()
            .iter()
            .enumerate()
            .filter(|(_, row)| row.type_name == top.spec.name)
            .filter_map(|(at, row)| Some((row.key.clone()?, at)))
            .collect();
        let mut taken = Taken {
            rows: Vec::new(),
            stays: false,
        };
        let mut seen = BTreeSet::from([top.row]);
        for (index, along) in asked {
            self.check_along(index, what, &along)?;
            taken.stays |= along.stays;
            for row in along.rows {
                let at = match places.get(&row.key) {
                    Some(at) => *at,
                    None => {
                        let at = self.touch(Touched::read(&top.spec.name, &row.key, &row.row));
                        places.insert(row.key.clone(), at);
                        at
                    }
                };
                if seen.insert(at) {
                    if what == AlongOf::Restore {
                        let mut rows = self.rows.borrow_mut();
                        Rc::make_mut(&mut rows[at]).write = Write::Restore(Map::new());
                    }
                    taken.rows.push((at, row.key));
                }
                self.set_along(at, index, what, row.set);
            }
            self.set_along(top.row, index, what, along.set);
            self.patch_along(&along.patch)?;
        }
        *self.taken.borrow_mut() = taken.rows.iter().map(|(at, _)| *at).collect();
        Ok(taken)
    }

    /// Whether the run wrote an owned field of a use of the row at a place.
    pub(crate) fn wrote(&self, row: usize, use_id: &str, field: &str) -> bool {
        self.rows.borrow()[row]
            .set
            .get(use_id)
            .is_some_and(|fields| fields.contains_key(field))
    }

    /// Whether a use had the command take the row at a place along.
    pub(crate) fn is_taken(&self, row: usize) -> bool {
        self.taken.borrow().contains(&row)
    }

    // check_along holds what a use takes along to what it may ask for: rows
    // of other keys than the command's, fields it declares, and only what
    // the action writes.
    fn check_along(&self, index: usize, what: AlongOf, along: &Along) -> Hook<()> {
        let top = self.top;
        let name = what.as_str();
        let defect = |message: String| Err(self.defect_of(top, index, message));
        if what != AlongOf::Restore && !along.patch.is_empty() {
            return defect(format!(
                "along({name}): only a restore patches the row's own fields"
            ));
        }
        if what != AlongOf::Purge && along.stays {
            return defect(format!("along({name}): only a purge leaves the row"));
        }
        let declaration = self.declaration(top, index);
        for set in std::iter::once(&along.set).chain(along.rows.iter().map(|row| &row.set)) {
            let Some(field) = set.keys().next() else {
                continue;
            };
            if what == AlongOf::Purge {
                return defect(format!(
                    "along({name}): a row deleted for good takes no field ({field})"
                ));
            }
            if let Some(field) = set.keys().find(|field| !declaration.has_field(field)) {
                return defect(format!(
                    "along({name}): {field} is not a field it declares ({})",
                    listed(&declaration.fields)
                ));
            }
        }
        for row in &along.rows {
            if row.key.is_empty() || top.key == Some(row.key.as_str()) {
                return defect(format!(
                    "along({name}) takes other rows than the command's own, each by a non-empty key"
                ));
            }
        }
        Ok(())
    }

    // set_along sets the fields a use writes on a row it has the command
    // take along, or on the command's own: with a delete's stamp, or as any
    // owned field of a row that comes back.
    fn set_along(&self, row: usize, index: usize, what: AlongOf, set: Map<String, Value>) {
        if set.is_empty() {
            return;
        }
        let use_id = self.top.uses[index].spec.id();
        if what == AlongOf::Restore {
            for (field, value) in set {
                self.set_owned(row, use_id, &field, value);
            }
            return;
        }
        let mut rows = self.rows.borrow_mut();
        let touched = Rc::make_mut(&mut rows[row]);
        touched
            .owned
            .entry(use_id.to_owned())
            .or_default()
            .extend(set.clone());
        touched
            .stamped
            .entry(use_id.to_owned())
            .or_default()
            .extend(set);
    }

    // patch_along applies a use's patch of the restored row's own fields
    // after the caller's, held to an update's validation as the caller's is.
    fn patch_along(&self, patch: &Map<String, Value>) -> Hook<()> {
        if patch.is_empty() {
            return Ok(());
        }
        let before = self.rows.borrow()[self.top.row].own.clone();
        let after = merge_patch(&before, patch);
        self.validation(
            self.top,
            &ValidationRequest::Update {
                before: &before,
                after: &after,
            },
            anchored_writes(self.top, patch),
        )?;
        let mut rows = self.rows.borrow_mut();
        let touched = Rc::make_mut(&mut rows[self.top.row]);
        touched.write_after(patch, after);
        Ok(())
    }

    // deleted_writes refuses writes recorded on a deleted row during a
    // delete's or a purge's hooks (owned fields, sub-table rows, or
    // deadlines) instead of silently dropping them when building the change
    // set. Events, signals, shared-table writes, and writes on other rows
    // remain allowed, and so is arming a deadline that purges the row: a
    // soft delete keeps it (#1360).
    fn deleted_writes(&self, frames: &[Frame<'_>], what: AlongOf) -> Hook<()> {
        let deleted: BTreeSet<RowRef> = frames.iter().map(Frame::row_ref).collect();
        let purges = self.purges(self.top);
        let found: Option<(String, String)> = {
            let rows = self.rows.borrow();
            let pending = self.pending.borrow();
            frames
                .iter()
                .flat_map(|frame| &rows[frame.row].set)
                .find_map(|(use_id, fields)| {
                    fields
                        .keys()
                        .next()
                        .map(|field| (use_id.clone(), format!("set({field})")))
                })
                .or_else(|| {
                    pending
                        .sub_rows
                        .iter()
                        .find(|write| deleted.contains(&write.row))
                        .map(|write| {
                            (
                                write.use_id.clone(),
                                format!("a write of sub-table {}", write.table),
                            )
                        })
                })
                .or_else(|| {
                    pending
                        .deadlines
                        .iter()
                        .filter(|change| deleted.contains(change.row()))
                        .find_map(|change| {
                            let what = match change {
                                DeadlineChange::Arm { use_id, name, .. } => {
                                    if purges.contains(&DeadlineRef::new(use_id, name)) {
                                        return None;
                                    }
                                    format!("arm({name})")
                                }
                                DeadlineChange::Clear { name, .. } => format!("clear({name})"),
                            };
                            Some((change.use_id().to_owned(), what))
                        })
                })
        };
        match found {
            Some((use_id, wrote)) => {
                let behavior = self
                    .top
                    .spec
                    .use_of(&use_id)
                    .map_or(use_id.as_str(), |(_, entry)| entry.behavior.as_str());
                Err(Refusal::defect(
                    behavior,
                    format!(
                        "after_change of {} cannot write to the deleted row ({wrote})",
                        what.as_str()
                    ),
                )
                .into())
            }
            None => Ok(()),
        }
    }

    fn operation(
        &self,
        key: &str,
        use_id: &str,
        operation: &str,
        params: &Value,
    ) -> Hook<ChangeSet> {
        self.check_preconditions()?;
        self.load(key)?;
        let (index, declared) = self.find_operation(self.top, use_id, operation)?;
        self.creates.set(declared.beside && declared.creates);
        let invoked = self.invoke(self.top, index, declared, params, Calling::default(), true)?;
        // One beside the row writes its use's tables alone: no row, and no
        // after-change hook (D77's primitive 1). One that creates rows
        // writes those too (#1360).
        if declared.beside {
            self.beside_writes(self.top, index, &declared.name)?;
            return Ok(self.changes(invoked.result));
        }
        // An operation that said it writes nothing, or that its use settled,
        // writes no row and runs no after-change hook.
        if declared.writes && !self.unchanged.get() {
            self.mark_updated(self.top.row);
            let initial = self.rows.borrow()[self.top.row].initial.clone();
            let attribution = self.attribution_of(self.top.row);
            self.after_change(
                self.top,
                &Change::Operation {
                    use_id,
                    operation,
                    params,
                    before: initial.as_ref(),
                    attribution: attribution.as_ref(),
                },
                operation,
            )?;
        }
        Ok(self.changes(invoked.result))
    }

    // beside_writes holds an operation beside its row to what it may write:
    // sub-table rows of its row and shared-table rows, never a row's own or
    // owned fields, another row, an event or a deadline, each a defect. Of one
    // that creates rows (OperationDecl::creates, #1360) this holds what its
    // own use wrote of the row itself: creates_alone has held each write it
    // asked of a row that was there, and what the rows it made wrote, of this
    // row too, is theirs.
    fn beside_writes(&self, frame: Frame<'_>, index: usize, operation: &str) -> Hook<()> {
        let own = frame.row_ref();
        let found = if self.creates.get() {
            self.rows.borrow()[frame.row]
                .set
                .get(frame.uses[index].spec.id())
                .and_then(|fields| fields.keys().next())
                .map(|field| format!("set({field})"))
        } else {
            let rows = self.rows.borrow();
            let pending = self.pending.borrow();
            rows.iter()
                .find_map(|row| {
                    if let Some(field) = row.set.values().flat_map(|fields| fields.keys()).next() {
                        return Some(format!("set({field})"));
                    }
                    (!matches!(row.write, Write::Read | Write::Table)).then(|| {
                        format!(
                            "a write of {} {}",
                            row.type_name,
                            row.key.as_deref().unwrap_or_default()
                        )
                    })
                })
                .or_else(|| {
                    pending
                        .sub_rows
                        .iter()
                        .find(|write| write.row != own)
                        .map(|write| {
                            format!(
                                "a write of sub-table {} of {} {}",
                                write.table,
                                write.row.type_name,
                                write.row.key.as_deref().unwrap_or_default()
                            )
                        })
                })
                .or_else(|| {
                    // Its own use's events about its row move no version of
                    // it: the host writes them to the table's event queue in
                    // the change set's transaction (Comments' mentioned and
                    // replied, #713); another row's or another use's are
                    // not its own.
                    let use_id = frame.uses[index].spec.id();
                    pending
                        .events
                        .iter()
                        .find(|event| event.row != own || event.use_id != use_id)
                        .map(|event| format!("emit({})", event.kind))
                })
                .or_else(|| {
                    // Its own use's deadlines on its row are its own state,
                    // which a beside write arms and clears (a draft's idle
                    // time); another row's or another use's are not.
                    let use_id = frame.uses[index].spec.id();
                    pending
                        .deadlines
                        .iter()
                        .find(|change| *change.row() != own || change.use_id() != use_id)
                        .map(|change| match change {
                            DeadlineChange::Arm { name, .. } => format!("arm({name})"),
                            DeadlineChange::Clear { name, .. } => format!("clear({name})"),
                        })
                })
        };
        match found {
            Some(what) => Err(self.defect_of(
                frame,
                index,
                format!(
                    "operation {operation} writes beside its row, its use's own tables alone, and made {what}"
                ),
            )),
            None => Ok(()),
        }
    }

    // table_operation runs an operation of the table as a whole on the
    // table's placeholder frame: no row is read, and the change set holds the
    // rows its calls wrote.
    fn table_operation(&self, use_id: &str, operation: &str, params: &Value) -> Hook<ChangeSet> {
        self.touch(Touched::table(&self.top.spec.name));
        let (index, declared) = self.find_table_operation(self.top, use_id, operation)?;
        let invoked = self.invoke(self.top, index, declared, params, Calling::default(), true)?;
        Ok(self.changes(invoked.result))
    }

    fn deadline(&self, key: &str, use_id: &str, name: &str, payload: &Value) -> Hook<ChangeSet> {
        if let Some((index, _)) = self.top.spec.use_of(use_id) {
            if self.declaration(self.top, index).is_purge(name) {
                return self.purge(key);
            }
        }
        self.load(key)?;
        let Some((index, _)) = self.top.spec.use_of(use_id) else {
            return Err(self.no_use(self.top, use_id));
        };
        // The handler's calls are the worker's requests (`fired`).
        let scope = Scope {
            fired: true,
            ..self.scope(self.top, index, name, true)
        };
        self.top.uses[index]
            .registered
            .behavior
            .deadline(scope, name, payload)?;
        // A deadline of a behavior that writes beside its row alone fires
        // beside it (D77's primitive 1): it moves no version of the row and
        // runs no after-change hook, and its writes are held as a beside
        // operation's.
        if self.declaration(self.top, index).writes_beside_only() {
            self.beside_writes(self.top, index, &format!("deadline {name}"))?;
            return Ok(self.changes(Value::Null));
        }
        self.mark_updated(self.top.row);
        self.after_change(self.top, &Change::Deadline { use_id, name }, name)?;
        Ok(self.changes(Value::Null))
    }

    // change runs a write of a row the outbox handed the core: the uses of
    // the row's type that hear its writes, on the row as it is now, then the
    // listeners its relations reach, then the rows of the types that hear it
    // which it concerns, a page a command (concerned). A row the host does
    // not have runs no hook of its own type, and its write is Gone. A
    // command that resumes has the rest of those rows alone.
    fn change(&self, key: &str, change: &RowChange) -> Hook<ChangeSet> {
        let type_name = self.top.spec.name.as_str();
        let present = match self.read_row(&ReadRequest::row(type_name, key))? {
            Some(row) => {
                self.touch(Touched::read(type_name, key, row));
                true
            }
            None => {
                self.touch(Touched::gone(type_name, key, self.purges(self.top)));
                false
            }
        };
        if change.resume.is_some() {
            return self.concerned(key, change, present);
        }
        if present {
            let heard = Heard::Own { change };
            let before = self.writes_of(self.top.row);
            for (index, bound) in self.top.uses.iter().enumerate() {
                if bound.registered.declaration.hears_changes {
                    bound
                        .registered
                        .behavior
                        .heard(self.scope(self.top, index, CHANGE, true), &heard)?;
                }
            }
            self.settle_heard(self.top, &before)?;
        }
        for field in &self.top.spec.fields {
            let Some(relation) = &field.relation else {
                continue;
            };
            let targets = self.linked_keys(&field.name, change);
            if targets.is_empty() || self.read_spec(&relation.type_name)?.is_none() {
                continue;
            }
            let listen = Listen::new(type_name, &relation.name);
            let heard = Heard::Linked {
                type_name,
                key,
                link: &relation.name,
                change,
            };
            self.on_type(&relation.type_name, |spec, uses| {
                for (index, bound) in uses.iter().enumerate() {
                    let listens = bound
                        .registered
                        .behavior
                        .listens(&*bound.config)
                        .ok_or_else(|| {
                            Stop::from(Refusal::defect(
                                &bound.spec.behavior,
                                CONFIG_OF_ANOTHER_TYPE,
                            ))
                        })?;
                    if !listens.contains(&listen) {
                        continue;
                    }
                    for target in &targets {
                        let row = match self.reach(&relation.type_name, target) {
                            Ok(row) => row,
                            Err(Stop::Refuse(refusal)) if refusal.code == Code::NotFound => {
                                continue
                            }
                            Err(stop) => return Err(stop),
                        };
                        let frame = Frame {
                            spec,
                            uses,
                            row,
                            key: Some(target),
                        };
                        let before = self.writes_of(row);
                        bound
                            .registered
                            .behavior
                            .heard(self.scope(frame, index, CHANGE, true), &heard)?;
                        self.settle_heard(frame, &before)?;
                    }
                }
                Ok(())
            })?;
        }
        self.concerned(key, change, present)
    }

    // concerned runs a write on the rows it concerns (Behavior::concerns) of
    // each type that hears it, the spec's heard_by, from where the write's
    // resume says: a page of one use's rows at a time, until the command has
    // judged CONCERNED_PAGE rows or none are left. Its result says where a
    // next command goes on, and is null when none does.
    fn concerned(&self, key: &str, change: &RowChange, there: bool) -> Hook<ChangeSet> {
        let type_name = self.top.spec.name.as_str();
        let now = there.then(|| {
            let rows = self.rows.borrow();
            let row = &rows[self.top.row];
            RowImage {
                own: present(&row.own),
                owned: row
                    .owned
                    .iter()
                    .map(|(use_id, fields)| (use_id.clone(), present(fields)))
                    .collect(),
            }
        });
        let written = Written {
            type_name,
            key,
            change,
            now: now.as_ref(),
        };
        let from = change.resume.as_ref();
        let place = |member: &str| {
            from.and_then(|from| from.get(member))
                .and_then(Value::as_u64)
                .and_then(|at| usize::try_from(at).ok())
                .unwrap_or(0)
        };
        let (first_type, first_use) = (place("type"), place("use"));
        let mut after = from
            .and_then(|from| from.get("after"))
            .and_then(Value::as_str)
            .map(str::to_owned);
        let mut judged = 0;
        for (at, hearing) in self.top.spec.heard_by.iter().enumerate().skip(first_type) {
            if hearing != type_name && self.read_spec(hearing)?.is_none() {
                continue;
            }
            let skipped = if at == first_type { first_use } else { 0 };
            let left = self.on_type(hearing, |spec, uses| {
                for (index, bound) in uses.iter().enumerate().skip(skipped) {
                    let hears = bound
                        .registered
                        .behavior
                        .hears(hearing, &*bound.config)
                        .ok_or_else(|| {
                            Stop::from(Refusal::defect(
                                &bound.spec.behavior,
                                CONFIG_OF_ANOTHER_TYPE,
                            ))
                        })?;
                    if !hears.iter().any(|name| name == type_name) {
                        continue;
                    }
                    let table = Frame {
                        spec,
                        uses,
                        row: self.touch(Touched::table(hearing)),
                        key: None,
                    };
                    let resume = |after: Option<&str>| {
                        let mut from = Map::new();
                        from.insert("type".into(), Value::from(at));
                        from.insert("use".into(), Value::from(index));
                        if let Some(after) = after {
                            from.insert("after".into(), Value::from(after));
                        }
                        Some(Value::Object(from))
                    };
                    loop {
                        if judged >= CONCERNED_PAGE {
                            return Ok(resume(after.as_deref()));
                        }
                        let page = bound.registered.behavior.concerns(
                            self.scope(table, index, CHANGE, false),
                            &written,
                            after.as_deref(),
                        )?;
                        // A row that lacks a read does not keep the next
                        // from asking for its own: the page is asked for in
                        // as many rounds as its longest row.
                        let mut stopped = Ok(());
                        for concerned in &page.keys {
                            match self.hear_on(hearing, concerned, spec, uses, index, &written) {
                                Err(stop @ Stop::Read(_)) => {
                                    if stopped.is_ok() {
                                        stopped = Err(stop);
                                    }
                                }
                                heard => heard?,
                            }
                        }
                        stopped?;
                        judged += page.keys.len();
                        after = page.next;
                        if after.is_none() {
                            break;
                        }
                    }
                }
                Ok(None)
            })?;
            if let Some(resume) = left {
                let mut result = Map::new();
                result.insert("resume".into(), resume);
                return Ok(self.changes(Value::Object(result)));
            }
        }
        Ok(self.changes(Value::Null))
    }

    // hear_on runs one use's heard hook on a row a write concerns; a row
    // that is gone hears nothing.
    fn hear_on(
        &self,
        type_name: &str,
        key: &str,
        spec: &TypeSpec,
        uses: &[Bound<'_>],
        index: usize,
        written: &Written<'_>,
    ) -> Hook<()> {
        let row = match self.reach(type_name, key) {
            Ok(row) => row,
            Err(Stop::Refuse(refusal)) if refusal.code == Code::NotFound => return Ok(()),
            Err(stop) => return Err(stop),
        };
        let frame = Frame {
            spec,
            uses,
            row,
            key: Some(key),
        };
        let before = self.writes_of(row);
        uses[index].registered.behavior.heard(
            self.scope(frame, index, CHANGE, true),
            &Heard::Matched {
                type_name: written.type_name,
                key: written.key,
                change: written.change,
            },
        )?;
        self.settle_heard(frame, &before)
    }

    // linked_keys is the keys an own field of the command's row holds, each
    // once and in this order: on the row now, after the write and before it,
    // each a string or a whole number's text (key_of), a null passed over.
    fn linked_keys(&self, field: &str, change: &RowChange) -> Vec<String> {
        let now = self.rows.borrow()[self.top.row].own.get(field).cloned();
        let after = change
            .after
            .as_ref()
            .and_then(|image| image.own_field(field))
            .cloned();
        let before = change
            .before
            .as_ref()
            .and_then(|image| image.own_field(field))
            .cloned();
        let mut keys: Vec<String> = Vec::new();
        for value in [now, after, before].into_iter().flatten() {
            if let Some(key) = key_of(&value) {
                if !keys.contains(&key) {
                    keys.push(key);
                }
            }
        }
        keys
    }

    // writes_of is what the run has written of a row so far: its owned
    // fields set, and how many sub-table rows, events and deadlines name it.
    fn writes_of(&self, row: usize) -> (BTreeMap<String, Map<String, Value>>, usize) {
        let (set, at) = {
            let rows = self.rows.borrow();
            (rows[row].set.clone(), rows[row].row_ref())
        };
        let pending = self.pending.borrow();
        let named = pending
            .sub_rows
            .iter()
            .filter(|write| write.row == at)
            .count()
            + pending
                .events
                .iter()
                .filter(|event| event.row == at)
                .count()
            + pending
                .deadlines
                .iter()
                .filter(|change| change.row() == &at)
                .count();
        (set, named)
    }

    // settle_heard holds a row a hearing hook wrote to the version the run
    // read it at and runs its after-change hooks; a row it left as it was
    // stays unwritten.
    fn settle_heard(
        &self,
        frame: Frame<'_>,
        before: &(BTreeMap<String, Map<String, Value>>, usize),
    ) -> Hook<()> {
        if self.writes_of(frame.row) == *before {
            return Ok(());
        }
        self.mark_updated(frame.row);
        self.after_change(frame, &Change::Heard, CHANGE)
    }

    // changes is the run's change set: each row it writes, in the order it
    // reached them, the command's own first, and the rest it built. The rows
    // a delete, a restore or a purge took along come before the command's own,
    // the farthest first (#1360): no row goes before one that points at it, and
    // each row is written before a write above it has an audience's trigger
    // write it too, which would move the version it is held to.
    fn changes(&self, result: Value) -> ChangeSet {
        let mut rows = self.rows.take();
        let pending = self.pending.take();
        let taken = self.taken.borrow();
        let first: Vec<_> = taken.iter().rev().map(|at| rows[*at].clone()).collect();
        if !first.is_empty() {
            let taken: BTreeSet<usize> = taken.iter().copied().collect();
            let mut at = 0;
            rows.retain(|_| {
                at += 1;
                !taken.contains(&(at - 1))
            });
        }
        ChangeSet {
            rows: first
                .into_iter()
                .chain(rows)
                .map(Rc::unwrap_or_clone)
                .filter_map(Touched::into_write)
                .collect(),
            sub_rows: pending.sub_rows,
            shared_rows: pending.shared_rows,
            events: pending.events,
            deadlines: pending.deadlines,
            signals: pending.signals,
            receipts: pending.receipts,
            result,
        }
    }

    /// The publish check: each use's config change from the published
    /// version, by use id. A use whose id the published version gives
    /// another behavior is a removal and an addition.
    fn publish(&self, from: Option<&TypeSpec>) -> Hook<()> {
        let Some(before) = from else {
            return Ok(());
        };
        let type_name = &self.top.spec.name;
        let same = |a: &UseSpec, b: &UseSpec| a.id() == b.id() && a.behavior == b.behavior;
        let mut changes = Vec::new();
        for (index, entry) in self.top.spec.uses.iter().enumerate() {
            let path = format!("{type_name}.behaviors.{}", entry.id());
            let bound = &self.top.uses[index];
            let cx = ConfigCx {
                run: self,
                use_id: entry.id(),
                behavior: &entry.behavior,
            };
            match before
                .uses
                .iter()
                .enumerate()
                .find(|(_, earlier)| same(earlier, entry))
            {
                Some((at, earlier)) => {
                    let (was, now) = (earlier.config_or_empty(), entry.config_or_empty());
                    if was == now {
                        continue;
                    }
                    let subject = match &entry.anchor {
                        Anchor::Type => format!("behavior {} on type {type_name}", entry.behavior),
                        Anchor::Field(field) => format!(
                            "behavior {} on field {field} of type {type_name}",
                            entry.behavior
                        ),
                    };
                    let reason = match parse_use(self.core, bound.registered, before, at) {
                        Parsed::Config(old) => self.reason(
                            index,
                            bound.registered.behavior.config_change(
                                &cx,
                                Some(&*old),
                                Some(&*bound.config),
                            )?,
                        )?,
                        refused => Some(refused.problem(&entry.behavior)),
                    };
                    if let Some(reason) = reason {
                        changes.push(SchemaChange::new(
                            path,
                            format!(
                                "{subject} cannot change its config from {} to {}: {reason}",
                                stringify(&canonical(&was)),
                                stringify(&canonical(&now))
                            ),
                        ));
                    }
                }
                None => {
                    if !self.has_rows(type_name)? {
                        continue;
                    }
                    let reason = self.reason(
                        index,
                        bound
                            .registered
                            .behavior
                            .config_change(&cx, None, Some(&*bound.config))?,
                    )?;
                    if let Some(reason) = reason {
                        changes.push(SchemaChange::new(
                            path,
                            format!(
                                "{} cannot be added to type {type_name}, which has instances: {reason}",
                                named(entry)
                            ),
                        ));
                    }
                }
            }
        }
        for (at, earlier) in before.uses.iter().enumerate() {
            if self.top.spec.uses.iter().any(|entry| same(earlier, entry)) {
                continue;
            }
            if !self.has_rows(type_name)? {
                continue;
            }
            let path = format!("{type_name}.behaviors.{}", earlier.id());
            let reason = match self.core.find(&earlier.behavior) {
                None => Some("no implementation is registered to allow it".to_owned()),
                Some(registered) => match parse_use(self.core, registered, before, at) {
                    Parsed::Config(old) => {
                        let cx = ConfigCx {
                            run: self,
                            use_id: earlier.id(),
                            behavior: &earlier.behavior,
                        };
                        let answer = registered.behavior.config_change(&cx, Some(&*old), None)?;
                        match answer {
                            Some(reason) if reason.is_empty() => {
                                return Err(Refusal::defect(&earlier.behavior, EMPTY_REASON).into())
                            }
                            other => other,
                        }
                    }
                    refused => Some(refused.problem(&earlier.behavior)),
                },
            };
            if let Some(reason) = reason {
                changes.push(SchemaChange::new(
                    path,
                    format!(
                        "{} cannot be removed from type {type_name}, which has instances: {reason}",
                        named(earlier)
                    ),
                ));
            }
        }
        if changes.is_empty() {
            Ok(())
        } else {
            Err(Refusal::incompatible_change(type_name, changes).into())
        }
    }

    // reason holds a config change's answer to a non-empty reason.
    fn reason(&self, index: usize, answer: Option<String>) -> Hook<Option<String>> {
        match answer {
            Some(reason) if reason.is_empty() => Err(self.defect_of(self.top, index, EMPTY_REASON)),
            other => Ok(other),
        }
    }

    // ---- the parts every flow composes ----

    fn scope<'s>(
        &'s self,
        frame: Frame<'s>,
        index: usize,
        action: &'s str,
        writable: bool,
    ) -> Scope<'s> {
        Scope {
            run: self,
            frame,
            index,
            action,
            writable,
            own: false,
            fired: false,
            handler: None,
            precondition: None,
        }
    }

    // load reads the command's row, refusing a key the type has none of,
    // and makes it the first row the run reached.
    fn load(&self, key: &str) -> Hook<Row> {
        let type_name = &self.top.spec.name;
        let Some(row) = self.read_row(&ReadRequest::row(type_name, key))? else {
            return Err(Refusal::not_found(format!("{type_name} {key} does not exist")).into());
        };
        self.touch(Touched::read(type_name, key, row));
        Ok(row.clone())
    }

    fn no_use(&self, frame: Frame<'_>, use_id: &str) -> Stop {
        let ids: Vec<String> = frame.spec.uses.iter().map(|u| u.id().to_owned()).collect();
        Refusal::not_found(format!(
            "{} has no behavior use {use_id} (its uses: {})",
            frame.spec.name,
            listed(&ids)
        ))
        .into()
    }

    fn find_operation<'f>(
        &self,
        frame: Frame<'f>,
        use_id: &str,
        operation: &str,
    ) -> Hook<(usize, &'f OperationDecl)> {
        let Some((index, _)) = frame.spec.use_of(use_id) else {
            return Err(self.no_use(frame, use_id));
        };
        let declaration = self.declaration(frame, index);
        let Some(declared) = declaration.find_operation(operation) else {
            return Err(Refusal::not_found(format!(
                "{} has no operation {operation} of {use_id} (its operations: {})",
                frame.spec.name,
                listed(&declaration.operation_names(false))
            ))
            .into());
        };
        Ok((index, declared))
    }

    // find_table_operation finds an operation of the table as a whole of a
    // use of the frame's type (D104).
    fn find_table_operation<'f>(
        &self,
        frame: Frame<'f>,
        use_id: &str,
        operation: &str,
    ) -> Hook<(usize, &'f OperationDecl)> {
        let Some((index, _)) = frame.spec.use_of(use_id) else {
            return Err(self.no_use(frame, use_id));
        };
        let declaration = self.declaration(frame, index);
        let Some(declared) = declaration.find_table_operation(operation) else {
            return Err(Refusal::not_found(format!(
                "{} has no operation {operation} of {use_id} on the table as a whole (its operations on the table: {})",
                frame.spec.name,
                listed(&declaration.operation_names(true))
            ))
            .into());
        };
        Ok((index, declared))
    }

    // check_create_params holds a create's parameters to the type's uses:
    // an entry names a use whose behavior takes create parameters, and each
    // such use's entry, `{}` when the create gives none, passes its check.
    fn check_create_params(&self, frame: Frame<'_>, params: &Map<String, Value>) -> Hook<()> {
        let mut issues = Vec::new();
        let taking: Vec<String> = frame
            .uses
            .iter()
            .filter(|bound| bound.registered.declaration.create_params)
            .map(|bound| bound.spec.id().to_owned())
            .collect();
        for id in params.keys() {
            if frame.spec.use_of(id).is_none() {
                issues.push(SchemaIssue::new(
                    pointer(id),
                    format!(
                        "{} has no behavior use {id} (its uses that take create parameters: {})",
                        frame.spec.name,
                        listed(&taking)
                    ),
                ));
            }
        }
        let empty = Value::Object(Map::new());
        for (index, bound) in frame.uses.iter().enumerate() {
            let id = bound.spec.id();
            if !bound.registered.declaration.create_params {
                if params.contains_key(id) {
                    issues.push(SchemaIssue::new(
                        pointer(id),
                        format!(
                            "behavior {} takes no create parameters",
                            bound.spec.behavior
                        ),
                    ));
                }
                continue;
            }
            let entry = params.get(id).unwrap_or(&empty);
            let found = bound
                .registered
                .behavior
                .check_create_params(&*bound.config, entry)
                .ok_or_else(|| self.defect_of(frame, index, CONFIG_OF_ANOTHER_TYPE))?;
            issues.extend(found.into_iter().map(|issue| {
                SchemaIssue::new(format!("{}{}", pointer(id), issue.path), issue.message)
            }));
        }
        if issues.is_empty() {
            Ok(())
        } else {
            Err(Refusal::create_params(&frame.spec.name, issues).into())
        }
    }

    // check_preconditions holds the command's preconditions to the type's
    // uses before the row is read (D16, D104): each entry names a use whose
    // behavior takes a precondition, and passes that behavior's check, each
    // issue under its entry. Entries in the command's order, each entry's
    // issues in the behavior's.
    fn check_preconditions(&self) -> Hook<()> {
        let preconditions = &self.command.preconditions;
        if preconditions.is_empty() {
            return Ok(());
        }
        let frame = self.top;
        // An operation beside its row asks its own use's guard alone, so it
        // takes no other use's precondition (D77's primitive 1).
        let beside = match &self.command.action {
            Action::Operation {
                use_id, operation, ..
            } => frame.spec.use_of(use_id).and_then(|(index, _)| {
                self.declaration(frame, index)
                    .find_operation(operation)
                    .filter(|declared| declared.beside)
                    .map(|declared| (index, declared.name.as_str()))
            }),
            _ => None,
        };
        self.check_entries(
            frame,
            preconditions.iter().map(|(id, entry)| (id.as_str(), entry)),
            beside,
        )
    }

    // A precondition from an earlier call is held to the same checks.
    fn check_entries<'p>(
        &self,
        frame: Frame<'_>,
        preconditions: impl IntoIterator<Item = (&'p str, &'p Value)>,
        beside: Option<(usize, &str)>,
    ) -> Hook<()> {
        let taking: Vec<String> = frame
            .uses
            .iter()
            .filter(|bound| bound.registered.declaration.preconditions)
            .map(|bound| bound.spec.id().to_owned())
            .collect();
        let mut issues = Vec::new();
        for (id, entry) in preconditions {
            let Some((index, _)) = frame.spec.use_of(id) else {
                issues.push(SchemaIssue::new(
                    pointer(id),
                    format!(
                        "{} has no behavior use {id} (its uses that take preconditions: {})",
                        frame.spec.name,
                        listed(&taking)
                    ),
                ));
                continue;
            };
            let bound = &frame.uses[index];
            if let Some((own, operation)) = beside.as_ref().filter(|(own, _)| *own != index) {
                issues.push(SchemaIssue::new(
                    pointer(id),
                    format!(
                        "operation {operation} of behavior {} is beside the instance (D77) and asks only its own behavior's guard, so it takes no precondition for behavior {}",
                        frame.uses[*own].spec.behavior, bound.spec.behavior
                    ),
                ));
                continue;
            }
            if !bound.registered.declaration.preconditions {
                issues.push(SchemaIssue::new(
                    pointer(id),
                    format!("behavior {} takes no precondition", bound.spec.behavior),
                ));
                continue;
            }
            let found = bound
                .registered
                .behavior
                .check_precondition(&*bound.config, entry)
                .ok_or_else(|| self.defect_of(frame, index, CONFIG_OF_ANOTHER_TYPE))?;
            issues.extend(found.into_iter().map(|issue| {
                SchemaIssue::new(format!("{}{}", pointer(id), issue.path), issue.message)
            }));
        }
        if issues.is_empty() {
            Ok(())
        } else {
            Err(Refusal::preconditions(&frame.spec.name, issues).into())
        }
    }

    // validation asks every use to judge the own fields a write would
    // store, after the issues the core finds itself, and refuses with
    // them all together.
    fn validation(
        &self,
        frame: Frame<'_>,
        request: &ValidationRequest<'_>,
        mut issues: Vec<ValidationIssue>,
    ) -> Hook<()> {
        let action = match request {
            ValidationRequest::Create { .. } => "create",
            ValidationRequest::Update { .. } => "update",
        };
        for (index, bound) in frame.uses.iter().enumerate() {
            issues.extend(
                bound
                    .registered
                    .behavior
                    .validate(self.scope(frame, index, action, false), request)?,
            );
        }
        for owner_name in &frame.spec.validated_by {
            let Some(owner_spec) = self.read_spec(owner_name)? else {
                continue;
            };
            let other;
            let owner_uses = if owner_name == &self.top.spec.name {
                self.top.uses
            } else {
                other = self.others.bind(owner_name)?;
                &other
            };
            for bound in owner_uses {
                let found = bound
                    .registered
                    .behavior
                    .validate_referenced(
                        &*bound.config,
                        &owner_spec.name,
                        &frame.spec.name,
                        request,
                    )
                    .ok_or_else(|| Refusal::defect(&bound.spec.behavior, CONFIG_OF_ANOTHER_TYPE))?;
                issues.extend(found);
            }
        }
        if issues.is_empty() {
            Ok(())
        } else {
            Err(Refusal::invalid_instance(&frame.spec.name, issues).into())
        }
    }

    /// Asks every use's guard in list order; the first veto refuses. A
    /// guard asked about the command's own update, delete, restore or operation, or
    /// about a call made as the caller's own request
    /// ([`crate::Cx::call_as_caller`]), is handed its use's entry of the
    /// command's preconditions; one asked about a create, any other
    /// `call()` or a `call_on()` is handed none (D16, D104).
    fn guards(&self, frame: Frame<'_>, request: &GuardRequest<'_>) -> Hook<()> {
        let presents = matches!(
            request,
            GuardRequest::Update { .. }
                | GuardRequest::Delete
                | GuardRequest::Restore { .. }
                | GuardRequest::Operation { caller: None, .. }
                | GuardRequest::Operation {
                    as_caller: true,
                    ..
                }
        );
        self.guards_presenting(frame, request, presents, None)
    }

    // guards_presenting asks every use's guard, handing each its entry of
    // the command's preconditions when `presents`.
    fn guards_presenting(
        &self,
        frame: Frame<'_>,
        request: &GuardRequest<'_>,
        presents: bool,
        fresh: Option<(&str, &Value)>,
    ) -> Hook<()> {
        let action = request.action();
        for (index, bound) in frame.uses.iter().enumerate() {
            let precondition = if presents {
                fresh
                    .filter(|(id, _)| *id == bound.spec.id())
                    .map(|(_, value)| value)
                    .or_else(|| self.command.preconditions.get(bound.spec.id()))
            } else {
                None
            };
            let scope = Scope {
                precondition,
                ..self.scope(frame, index, action, false)
            };
            let answer = bound.registered.behavior.guard(scope, request)?;
            if let Some(veto) = answer {
                return Err(self.veto_refusal(frame, index, action, veto));
            }
        }
        Ok(())
    }

    // own_guard asks one use's guard alone, about an operation of its own
    // beside its row, handing it its entry of the command's preconditions
    // for the caller's own request, as guards does.
    fn own_guard(
        &self,
        frame: Frame<'_>,
        index: usize,
        request: &GuardRequest<'_>,
        fresh: Option<(&str, &Value)>,
    ) -> Hook<()> {
        let presents = matches!(
            request,
            GuardRequest::Operation { caller: None, .. }
                | GuardRequest::Operation {
                    as_caller: true,
                    ..
                }
        );
        let bound = &frame.uses[index];
        let action = request.action();
        let scope = Scope {
            precondition: if presents {
                fresh
                    .map(|(_, value)| value)
                    .or_else(|| self.command.preconditions.get(bound.spec.id()))
            } else {
                None
            },
            ..self.scope(frame, index, action, false)
        };
        match bound.registered.behavior.guard(scope, request)? {
            Some(veto) => Err(self.veto_refusal(frame, index, action, veto)),
            None => Ok(()),
        }
    }

    fn after_change(&self, frame: Frame<'_>, change: &Change<'_>, action: &str) -> Hook<()> {
        for (index, bound) in frame.uses.iter().enumerate() {
            bound
                .registered
                .behavior
                .after_change(self.scope(frame, index, action, true), change)?;
        }
        Ok(())
    }

    /// Runs an operation: its parameter check, its use's settle, every
    /// guard, its handler, `calling` saying who makes the request. An
    /// operation its use settles runs no guard and no handler; for the
    /// command's own operation the run then writes nothing, as after
    /// [`crate::Cx::unchanged`].
    fn invoke(
        &self,
        frame: Frame<'_>,
        index: usize,
        declared: &OperationDecl,
        params: &Value,
        calling: Calling<'_>,
        writable: bool,
    ) -> Hook<Invoked> {
        let Calling {
            caller,
            caller_type,
            fired,
            as_caller,
            precondition,
        } = calling;
        self.nested(
            frame,
            index,
            &format!("operation {}", declared.name),
            || {
                let bound = &frame.uses[index];
                let behavior = &bound.spec.behavior;
                let issues = bound
                    .registered
                    .behavior
                    .check_params(&*bound.config, &declared.name, params)
                    .ok_or_else(|| self.defect_of(frame, index, CONFIG_OF_ANOTHER_TYPE))?;
                if !issues.is_empty() {
                    return Err(Refusal::operation_params(
                        behavior,
                        bound.spec.id(),
                        &declared.name,
                        issues,
                    )
                    .into());
                }
                // The use answers its own operation before any guard is
                // asked, or goes on to them.
                let settled = bound.registered.behavior.settle(
                    self.scope(frame, index, &declared.name, false),
                    &declared.name,
                    params,
                )?;
                if let Some(result) = settled {
                    if caller.is_none() {
                        self.unchanged.set(true);
                    }
                    return Ok(Invoked {
                        result,
                        settled: true,
                    });
                }
                let request = if self.on_table(frame) {
                    GuardRequest::Table {
                        use_id: bound.spec.id(),
                        behavior,
                        operation: &declared.name,
                        params,
                        writes: declared.writes,
                    }
                } else {
                    GuardRequest::Operation {
                        use_id: bound.spec.id(),
                        behavior,
                        operation: &declared.name,
                        params,
                        writes: declared.writes,
                        caller,
                        caller_type,
                        fired,
                        as_caller,
                    }
                };
                // One beside the row asks its own use's guard alone: it
                // changes nothing another use's guard protects.
                if declared.beside {
                    self.own_guard(frame, index, &request, precondition)?;
                } else if let Some(entry) = precondition {
                    self.guards_presenting(frame, &request, as_caller, Some(entry))?;
                } else {
                    self.guards(frame, &request)?;
                }
                // The handler of a caller's operation, not a call's, is the
                // command's own, whose unchanged() the core honors.
                let scope = Scope {
                    own: caller.is_none(),
                    handler: request.call(),
                    ..self.scope(frame, index, &declared.name, declared.writes && writable)
                };
                let result = bound
                    .registered
                    .behavior
                    .operation(scope, &declared.name, params)?;
                Ok(Invoked {
                    result,
                    settled: false,
                })
            },
        )
    }
}

/// Who makes an operation's request, as a guard is told it: `caller` names
/// the use of a `call()` or a `call_on()`, `caller_type` the calling use's
/// type for a `call_on()` from another row, `fired` a call a deadline's
/// handler makes on its row, and `as_caller` a call the calling use makes
/// as the command's caller's own request; the default is a caller's
/// request.
#[derive(Clone, Copy, Debug, Default)]
struct Calling<'c> {
    caller: Option<&'c str>,
    caller_type: Option<&'c str>,
    fired: bool,
    as_caller: bool,
    precondition: Option<(&'c str, &'c Value)>,
}

// Given are the values a create gives field anchors (given_at_create): each
// use's id, its value field and the value.
type Given = Vec<(String, String, Value)>;

// given_at_create splits a create's own fields (D147's first primitive):
// each member that names a field anchor whose behavior takes its value from
// a create (Declaration::value_from_create) is that use's value, by its use
// id and its value field, which the core sets on the new row; the rest are
// own fields. Every other field anchor's member stays, which
// anchored_writes refuses.
fn given_at_create(uses: &[Bound<'_>], own: &Map<String, Value>) -> (Map<String, Value>, Given) {
    let mut kept = own.clone();
    let mut given = Vec::new();
    for bound in uses {
        let declaration = &bound.registered.declaration;
        let (Some(field), Some(value), true) = (
            bound.spec.field(),
            declaration.value.as_deref(),
            declaration.value_from_create,
        ) else {
            continue;
        };
        if let Some(member) = kept.remove(field) {
            given.push((bound.spec.id().to_owned(), value.to_owned(), member));
        }
    }
    (kept, given)
}

// anchored_writes is the issues of own fields a write names that are a field
// anchor's: the field is the behavior's value, which only its operations
// change, and in a host's layout it is the column the behavior writes, so
// an own member of the name would write it past them. A null in a patch is
// refused too, since it would clear the column.
fn anchored_writes(frame: Frame<'_>, fields: &Map<String, Value>) -> Vec<ValidationIssue> {
    frame
        .spec
        .uses
        .iter()
        .filter_map(|entry| Some((entry.field()?, &entry.behavior)))
        .filter(|(field, _)| fields.contains_key(*field))
        .map(|(field, behavior)| {
            ValidationIssue::new(
                field,
                "owned",
                format!("{field} is behavior {behavior}'s field: only its operations change it"),
            )
        })
        .collect()
}

fn anchored_writes_with_list_ops(
    frame: Frame<'_>,
    fields: &Map<String, Value>,
    list_ops: &BTreeMap<String, ListOp>,
) -> Vec<ValidationIssue> {
    frame
        .spec
        .uses
        .iter()
        .filter_map(|entry| Some((entry.field()?, &entry.behavior)))
        .filter(|(field, _)| fields.contains_key(*field) || list_ops.contains_key(*field))
        .map(|(field, behavior)| {
            ValidationIssue::new(
                field,
                "owned",
                format!("{field} is behavior {behavior}'s field: only its operations change it"),
            )
        })
        .collect()
}

// resolve_list_ops computes each list delta in `list_ops` against the row's
// current own fields, refusing conflicts with `patch`, non-string-list current
// values, and additions that would exceed `op.max`. Returns the effective merge
// patch and whether any list field changed.
fn resolve_list_ops(
    own: &Map<String, Value>,
    patch: &Map<String, Value>,
    list_ops: &BTreeMap<String, ListOp>,
) -> Hook<(Map<String, Value>, bool)> {
    for field in list_ops.keys() {
        if patch.contains_key(field) {
            return Err(Refusal::new(
                Code::InvalidInstance,
                format!("{field} cannot appear in both patch and listOps"),
            )
            .into());
        }
    }
    let mut effective_patch = patch.clone();
    let mut any_list_changed = false;
    for (field, op) in list_ops {
        let current = current_list(own, field)?;
        let next = apply_list_op(&current, op);
        let changed = next != current;
        if !op.add.is_empty() && changed {
            if let Some(max) = op.max {
                if next.len() > max {
                    return Err(Refusal::new(
                        Code::InvalidInstance,
                        format!("{field} holds at most {max} entries"),
                    )
                    .into());
                }
            }
        }
        if changed {
            any_list_changed = true;
            effective_patch.insert(
                field.clone(),
                Value::Array(next.into_iter().map(Value::String).collect()),
            );
        }
    }
    Ok((effective_patch, any_list_changed))
}

fn current_list(own: &Map<String, Value>, field: &str) -> Hook<Vec<String>> {
    match own.get(field) {
        None | Some(Value::Null) => Ok(Vec::new()),
        Some(Value::Array(items)) => items
            .iter()
            .map(|item| {
                item.as_str().map(str::to_owned).ok_or_else(|| {
                    Refusal::new(
                        Code::InvalidInstance,
                        format!("{field} must hold a list of strings"),
                    )
                    .into()
                })
            })
            .collect(),
        Some(_) => Err(Refusal::new(
            Code::InvalidInstance,
            format!("{field} must hold a list of strings"),
        )
        .into()),
    }
}

fn apply_list_op(current: &[String], op: &ListOp) -> Vec<String> {
    let mut dedup_add: Vec<&str> = Vec::with_capacity(op.add.len());
    for id in &op.add {
        if !dedup_add.contains(&id.as_str()) {
            dedup_add.push(id.as_str());
        }
    }
    let effective_remove: Vec<&str> = op
        .remove
        .iter()
        .map(String::as_str)
        .filter(|id| !dedup_add.contains(id))
        .collect();
    let mut next: Vec<String> = current
        .iter()
        .filter(|id| !effective_remove.contains(&id.as_str()))
        .cloned()
        .collect();
    for id in dedup_add {
        if !next.iter().any(|existing| existing == id) {
            next.push(id.to_owned());
        }
    }
    next
}

// present is a sub-table row's values with each null left out: a NULL
// column is no value.
fn present(values: &Map<String, Value>) -> Map<String, Value> {
    values
        .iter()
        .filter(|(_, value)| !value.is_null())
        .map(|(name, value)| (name.clone(), value.clone()))
        .collect()
}

const EMPTY_REASON: &str =
    "config_change returns a reason (a non-empty string) to refuse, or None to allow";

/// The issue of a use that gives no config to a behavior that needs one,
/// in the schema validator's words, at the use's entry.
const MISSING_CONFIG: &str = "must have required property 'config'";

/// A parameter check handed a config its behavior did not parse: a defect
/// of the core's, refused as the behavior's, as every other hook does.
pub(crate) const CONFIG_OF_ANOTHER_TYPE: &str =
    "the core holds a config of another type for this use";

/// What a use's config came to.
pub(crate) enum Parsed {
    Config(AnyConfig),
    /// The use gives no config, and its behavior refuses `{}` for its
    /// shape: it needs one.
    Missing,
    Refused(ConfigError),
}

impl Parsed {
    // problem is why a config that did not parse is refused, as a publish
    // refusal names it.
    fn problem(&self, behavior: &str) -> String {
        match self {
            Parsed::Config(_) => String::new(),
            Parsed::Missing => format!("behavior {behavior}: {MISSING_CONFIG}"),
            Parsed::Refused(error) => format!("behavior {behavior} config: {error}"),
        }
    }
}

/// Parses the config of the use at a position of a type's list: the one
/// it gives, or `{}` when it gives none, which a behavior that refuses its
/// shape needs a config for. The target knows the core's behaviors, so a
/// config that names another use's field reads its declaration.
pub(crate) fn parse_use(
    core: &Core,
    registered: &Registered,
    spec: &TypeSpec,
    index: usize,
) -> Parsed {
    let target = ConfigTarget::of_core(core, spec, index);
    let given = spec.uses.get(index).and_then(|entry| entry.config.as_ref());
    let parsed = match given {
        Some(raw) => registered.behavior.parse(raw, &target),
        None => registered
            .behavior
            .parse(&Value::Object(Map::new()), &target),
    };
    match parsed {
        Ok(config) => Parsed::Config(config),
        Err(ConfigError::Schema(_)) if given.is_none() => Parsed::Missing,
        Err(error) => Parsed::Refused(error),
    }
}

// canonical is a value with every object's members sorted by name, as a
// publish refusal prints a config: the same config prints the same however
// the host ordered it.
fn canonical(value: &Value) -> Value {
    match value {
        Value::Object(members) => {
            let mut sorted: Vec<(&String, &Value)> = members.iter().collect();
            sorted.sort_by(|a, b| a.0.cmp(b.0));
            Value::Object(
                sorted
                    .into_iter()
                    .map(|(key, member)| (key.clone(), canonical(member)))
                    .collect(),
            )
        }
        Value::Array(items) => Value::Array(items.iter().map(canonical).collect()),
        _ => value.clone(),
    }
}

// subject_prefix names where a config sits, for a define issue: the type,
// and the field for a field anchor.
fn subject_prefix(spec: &TypeSpec, entry: &UseSpec) -> String {
    match &entry.anchor {
        Anchor::Type => format!("type {}: ", spec.name),
        Anchor::Field(field) => format!("type {}: field {field}: ", spec.name),
    }
}

// named names a use in a publish refusal: its behavior, and its field.
fn named(entry: &UseSpec) -> String {
    match &entry.anchor {
        Anchor::Type => format!("behavior {}", entry.behavior),
        Anchor::Field(field) => format!("behavior {} on field {field}", entry.behavior),
    }
}

// mismatched refuses an answer of another kind than its request asks for:
// the host's mistake, not a behavior's.
fn mismatched(request: &ReadRequest) -> Stop {
    Refusal::invalid_argument(format!(
        "the host answered {} with an answer of another kind",
        stringify(&serde_json::to_value(request).unwrap_or(Value::Null))
    ))
    .into()
}

fn stringify(value: &Value) -> String {
    serde_json::to_string(value).unwrap_or_default()
}

fn quoted(text: &str) -> String {
    serde_json::to_string(text).unwrap_or_default()
}

// pointer is a JSON pointer to one member (RFC 6901).
fn pointer(member: &str) -> String {
    format!("/{}", member.replace('~', "~0").replace('/', "~1"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn row_positions_survive_duplicates_gone_rows_and_undo() {
        let core = Core::new();
        let spec = TypeSpec::new("Order");
        let command = Command::new(crate::Caller::default(), 0, Action::Define);
        let answers = Answers::new();
        let others = RoundBindings {
            core: &core,
            answers: &answers,
            uses: RefCell::default(),
        };
        let run = Run::new(&core, &spec, &command, &answers, &[], &others);
        let own = Map::new();
        run.touch(Touched::created("Order", None, &own));
        assert_eq!(run.find_row("Order", ""), None);
        let first = run.touch(Touched::created("Order", Some("one"), &own));
        let saved = run.save();
        run.touch(Touched::gone("Order", "one", Vec::new()));
        let gone = run.touch(Touched::gone("Item", "one", Vec::new()));
        assert_eq!(run.find_row("Order", "one"), Some(first));
        assert_eq!(run.find_row("Item", "one"), Some(gone));
        assert!(run.reach("Item", "one").is_err());
        run.undo(saved);
        assert_eq!(run.find_row("Order", "one"), Some(first));
        assert_eq!(run.find_row("Item", "one"), None);
        let reused = run.touch(Touched::created("Item", Some("one"), &own));
        assert_eq!(run.find_row("Item", "one"), Some(reused));
    }
}
