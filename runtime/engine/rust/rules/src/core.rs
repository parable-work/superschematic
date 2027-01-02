//! The core a host runs (D103): the behaviors a project composes and the
//! permission matcher its behaviors ask, and [`Core::run`], a pure function
//! of a type, a command and the answers the host has so far. A run returns
//! the reads it needs, the locks it needs, or its outcome; the host
//! answers and runs again until the outcome, which is a refusal or a change
//! set the host applies.
//!
//! [`Core::drive`] is that loop for a host whose reads return at once (an
//! in-memory host, a test): it asks a [`Source`] for each read and lock and
//! runs again until the outcome. A source that cannot answer a read or take
//! a lock refuses the command, with [`Refusal::internal`] for a failure of
//! its own. A host whose reads are asynchronous writes the loop itself, the
//! same way.

use std::collections::BTreeMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use crate::behavior::{Behavior, Declaration, Listen};
use crate::changes::ChangeSet;
use crate::command::Command;
use crate::context::listed;
use crate::erased::{Erased, Typed};
use crate::permissions::{DottedPermissions, PermissionMatcher};
use crate::reads::{Answer, Answers, LockKey, ReadRequest, Row, SubRow, SubRowsPage};
use crate::refusal::Refusal;
use crate::run::{parse_use, Bound, Parsed, Run, CONFIG_OF_ANOTHER_TYPE};
use crate::spec::TypeSpec;

/// How many times [`Core::drive`] runs a command before it gives up on a
/// run that keeps asking.
pub const MAX_ROUNDS: usize = 256;

/// A behavior the core runs, with its declaration read once.
pub(crate) struct Registered {
    pub declaration: Declaration,
    pub behavior: Box<dyn Erased>,
}

/// The behaviors a project composes, and the matcher their permission
/// checks ask. It holds no state between runs.
pub struct Core {
    behaviors: Vec<Registered>,
    matcher: Arc<dyn PermissionMatcher>,
    id: u64,
}

/// A command's bindings across read and lock rounds. Borrowing all three
/// inputs pins the behavior registry, schema and command for the replay.
/// Start a fresh binding for each command, including after a publication.
pub struct BoundCommand<'a> {
    core: &'a Core,
    spec: &'a TypeSpec,
    command: &'a Command,
    uses: Result<Vec<Bound<'a>>, Refusal>,
}

impl BoundCommand<'_> {
    /// Runs a fresh round. Only the top-level bindings survive across
    /// rounds. In particular, the host may replace another type's spec.
    pub fn run(&self, answers: &Answers) -> Step {
        match &self.uses {
            Ok(uses) => Run::round(self.core, self.spec, self.command, answers, uses),
            Err(refusal) => Step::Done(Outcome::Refused(refusal.clone())),
        }
    }
}

/// The immutable bindings of one type for a page of computed fields.
/// The registry and spec are borrowed. Each row has its own command,
/// answers, caller checks and run state.
pub struct BoundReads<'a> {
    core: &'a Core,
    spec: &'a TypeSpec,
    uses: Vec<Bound<'a>>,
}

impl BoundReads<'_> {
    /// Runs one round of a row read. Other actions need their own binding.
    pub fn run(&self, command: &Command, answers: &Answers) -> Step {
        if !matches!(command.action, crate::command::Action::Read { .. }) {
            return Step::Done(Outcome::Refused(Refusal::invalid_argument(
                "a read binding requires a read command",
            )));
        }
        Run::round(self.core, self.spec, command, answers, &self.uses)
    }
}

/// The id the next core, or the next behavior a core adds, takes.
static NEXT_ID: AtomicU64 = AtomicU64::new(1);

fn next_id() -> u64 {
    NEXT_ID.fetch_add(1, Ordering::Relaxed)
}

impl Default for Core {
    fn default() -> Self {
        Core {
            behaviors: Vec::new(),
            matcher: Arc::new(DottedPermissions),
            id: next_id(),
        }
    }
}

impl std::fmt::Debug for Core {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Core")
            .field("behaviors", &self.names())
            .finish_non_exhaustive()
    }
}

impl Core {
    /// A core with no behaviors and the default matcher
    /// ([`DottedPermissions`]).
    pub fn new() -> Self {
        Self::default()
    }

    /// The core with a behavior added. A behavior of a declared name the
    /// core runs already replaces it.
    pub fn with<B: Behavior>(mut self, behavior: B) -> Self {
        self.push(behavior);
        self
    }

    /// Adds a behavior, replacing one of the same declared name.
    pub fn push<B: Behavior>(&mut self, behavior: B) {
        let behavior: Box<dyn Erased> = Box::new(Typed(behavior));
        let declaration = behavior.declaration();
        let registered = Registered {
            declaration,
            behavior,
        };
        match self
            .behaviors
            .iter_mut()
            .find(|known| known.declaration.name == registered.declaration.name)
        {
            Some(known) => *known = registered,
            None => self.behaviors.push(registered),
        }
        self.id = next_id();
    }

    /// The core with a permission matcher of a deployment's own in place
    /// of the default.
    pub fn with_matcher(mut self, matcher: impl PermissionMatcher + 'static) -> Self {
        self.matcher = Arc::new(matcher);
        self
    }

    /// The matcher a behavior's `can()` asks.
    pub fn matcher(&self) -> &dyn PermissionMatcher {
        self.matcher.as_ref()
    }

    /// The core as its behaviors stand, unique in the process: no other
    /// core has it, and the core takes a new one when it adds a behavior. A
    /// host keeps what it learns of a core's behaviors by it, such as an
    /// adapter's define check of a layout.
    pub fn id(&self) -> u64 {
        self.id
    }

    /// The declared name of each behavior, in the order they were added.
    pub fn names(&self) -> Vec<String> {
        self.behaviors
            .iter()
            .map(|known| known.declaration.name.clone())
            .collect()
    }

    /// A behavior's declaration, by its name.
    pub fn declaration(&self, name: &str) -> Option<&Declaration> {
        self.find(name).map(|known| &known.declaration)
    }

    /// How many of a use's sub-table rows meet a count read's condition
    /// ([`ReadRequest::Count`], #587), for a host that holds the rows rather
    /// than a query over them (the reference host, the development
    /// layout's bridge): a condition may test the table's key field, which
    /// the use's behavior declares, beside its fields. Every row counts
    /// without a condition.
    pub fn count_sub_rows(
        &self,
        spec: Option<&TypeSpec>,
        use_id: &str,
        table: &str,
        condition: Option<&crate::reads::Condition>,
        rows: &[SubRow],
    ) -> u64 {
        let key = self.sub_table_key(spec, use_id, table);
        rows.iter()
            .filter(|row| condition.is_none_or(|condition| condition.holds(key, row)))
            .count() as u64
    }

    /// The page of a use's sub-table rows a read asks for
    /// ([`ReadRequest::SubRows`], #1360), for a host that holds the rows
    /// rather than a query over them, as [`Core::count_sub_rows`] counts
    /// them for one. The core makes the page of what it is answered too, so
    /// this spares a host the rows it would send for nothing.
    pub fn page_sub_rows(
        &self,
        spec: Option<&TypeSpec>,
        use_id: &str,
        table: &str,
        page: &SubRowsPage,
        rows: Vec<SubRow>,
    ) -> Vec<SubRow> {
        page.of(self.sub_table_key(spec, use_id, table), rows)
    }

    // sub_table_key is the declared key field of a use's sub-table.
    fn sub_table_key(&self, spec: Option<&TypeSpec>, use_id: &str, table: &str) -> Option<&str> {
        spec.and_then(|spec| spec.use_of(use_id))
            .and_then(|(_, entry)| self.declaration(&entry.behavior))
            .and_then(|declaration| declaration.find_table(table))
            .and_then(|table| table.key.as_deref())
    }

    pub(crate) fn find(&self, name: &str) -> Option<&Registered> {
        self.behaviors
            .iter()
            .find(|known| known.declaration.name == name)
    }

    /// Required companion behaviors declared by `declaration` that `spec` does
    /// not compose, in declaration order (D103).
    pub(crate) fn unmet_requirements<'d>(
        &self,
        spec: &TypeSpec,
        declaration: &'d Declaration,
    ) -> Vec<&'d str> {
        declaration
            .requires
            .iter()
            .map(String::as_str)
            .filter(|required| {
                !spec
                    .uses
                    .iter()
                    .any(|present| present.behavior == *required)
            })
            .collect()
    }

    /// Runs a command on a type with the answers the host has so far. The
    /// same inputs give the same step: the host adds what a step asks for
    /// and runs again, until the step is done.
    ///
    /// An operation of the namespace as a whole
    /// ([`crate::Action::NamespaceOperation`]) runs on no type: the spec is
    /// not read, and a host gives any, `TypeSpec::new("")` say.
    pub fn run(&self, spec: &TypeSpec, command: &Command, answers: &Answers) -> Step {
        self.command(spec, command).run(answers)
    }

    /// Binds a command once for a host's whole read and lock loop.
    /// The one-step [Core::run] is equivalent to binding and running once.
    pub fn command<'a>(&'a self, spec: &'a TypeSpec, command: &'a Command) -> BoundCommand<'a> {
        let uses = if matches!(
            command.action,
            crate::command::Action::NamespaceOperation { .. }
        ) {
            Ok(Vec::new())
        } else {
            Run::bind(self, spec)
        };
        BoundCommand {
            core: self,
            spec,
            command,
            uses,
        }
    }

    /// Binds the uses once for the row reads of one page. Discard the
    /// binding when the host finishes that page or changes the schema.
    pub fn bind_reads<'a>(&'a self, spec: &'a TypeSpec) -> Result<BoundReads<'a>, Refusal> {
        Ok(BoundReads {
            core: self,
            spec,
            uses: Run::bind(self, spec)?,
        })
    }

    /// The fields a read of a row shows for one use beyond its owned
    /// columns ([`Behavior::read_fields`]): computed from the row as the
    /// host read it and the use's sub-tables' rows, by table name, each in
    /// key order. A type whose configs the define check refuses is refused
    /// so, and a use the type does not have is `not_found`. A read of a row
    /// runs no command, so this asks the host for nothing: the host reads
    /// the row and the sub-tables first.
    pub fn read_fields(
        &self,
        spec: &TypeSpec,
        use_id: &str,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Result<Map<String, Value>, Refusal> {
        self.read_fields_with(spec, use_id, |bound| {
            bound
                .registered
                .behavior
                .read_fields(&*bound.config, row, tables)
        })
    }

    /// [`Core::read_fields`] at a time, in epoch milliseconds
    /// ([`Behavior::read_fields_at`]): for a field that turns on the clock
    /// (Lease's `active`, D104), the time the read is made at.
    pub fn read_fields_at(
        &self,
        spec: &TypeSpec,
        use_id: &str,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Result<Map<String, Value>, Refusal> {
        self.read_fields_with(spec, use_id, |bound| {
            bound
                .registered
                .behavior
                .read_fields_at(&*bound.config, row, tables, now)
        })
    }

    // read_fields_with binds the type and asks one use for its fields.
    fn read_fields_with(
        &self,
        spec: &TypeSpec,
        use_id: &str,
        read: impl FnOnce(&crate::run::Bound<'_>) -> Option<Map<String, Value>>,
    ) -> Result<Map<String, Value>, Refusal> {
        let uses = Run::bind(self, spec)?;
        let Some(bound) = uses.iter().find(|bound| bound.spec.id() == use_id) else {
            let ids: Vec<String> = spec.uses.iter().map(|u| u.id().to_owned()).collect();
            return Err(Refusal::not_found(format!(
                "{} has no behavior use {use_id} (its uses: {})",
                spec.name,
                listed(&ids)
            )));
        };
        read(bound).ok_or_else(|| Refusal::defect(&bound.spec.behavior, CONFIG_OF_ANOTHER_TYPE))
    }

    /// What a type's uses listen to (D103): each use's
    /// [`Behavior::listens`], in list order, each once. A type whose
    /// configs the define check refuses is refused so. A host that keeps no
    /// layout (the reference host) reads which types hear changes from it:
    /// a type a listener names through a relation of that type to this one.
    pub fn listeners(&self, spec: &TypeSpec) -> Result<Vec<Listen>, Refusal> {
        let uses = Run::bind(self, spec)?;
        let mut listens: Vec<Listen> = Vec::new();
        for bound in &uses {
            let heard = bound
                .registered
                .behavior
                .listens(&*bound.config)
                .ok_or_else(|| Refusal::defect(&bound.spec.behavior, CONFIG_OF_ANOTHER_TYPE))?;
            for listen in heard {
                if !listens.contains(&listen) {
                    listens.push(listen);
                }
            }
        }
        Ok(listens)
    }

    /// The types whose rows' writes a type's uses hear on the rows of it
    /// they concern (#1315): each use's [`Behavior::hears`], in list order,
    /// each once. A host names the type in the [`TypeSpec::heard_by`] of
    /// each, and keeps a change queue for it.
    pub fn hears(&self, spec: &TypeSpec) -> Result<Vec<String>, Refusal> {
        let mut heard: Vec<String> = Vec::new();
        for bound in &Run::bind(self, spec)? {
            let named = bound
                .registered
                .behavior
                .hears(&spec.name, &*bound.config)
                .ok_or_else(|| Refusal::defect(&bound.spec.behavior, CONFIG_OF_ANOTHER_TYPE))?;
            for type_name in named {
                if !heard.contains(&type_name) {
                    heard.push(type_name);
                }
            }
        }
        Ok(heard)
    }

    /// The types of `specs` whose uses hear a type's rows' writes on the
    /// rows of their own they concern ([`Core::hears`]), in the order given:
    /// the type's [`TypeSpec::heard_by`]. A type whose configs the core
    /// refuses hears none.
    pub fn heard_by<'s>(
        &self,
        type_name: &str,
        specs: impl IntoIterator<Item = &'s TypeSpec>,
    ) -> Vec<String> {
        specs
            .into_iter()
            .filter(|spec| {
                self.hears(spec)
                    .is_ok_and(|heard| heard.iter().any(|name| name == type_name))
            })
            .map(|spec| spec.name.clone())
            .collect()
    }

    /// What a new version of a type makes stale on the rows it holds
    /// (#1320): each use's [`Behavior::config_stale`], in list order, for a
    /// use whose config differs from the published version's (`from`) and
    /// for one the new version adds, the uses with nothing stale left out.
    /// Uses are matched as the publish check matches them, by id and
    /// behavior, and a published config its behavior no longer reads
    /// counts as none: the publish check refuses that change. A type whose
    /// configs the define check refuses is refused so. It runs no command
    /// and asks the host for nothing.
    pub fn config_stale(&self, spec: &TypeSpec, from: &TypeSpec) -> Result<Vec<StaleUse>, Refusal> {
        let uses = Run::bind(self, spec)?;
        let mut stale = Vec::new();
        for bound in &uses {
            let entry = bound.spec;
            let earlier = from.uses.iter().position(|earlier| {
                earlier.id() == entry.id() && earlier.behavior == entry.behavior
            });
            if earlier.is_some_and(|at| from.uses[at].config_or_empty() == entry.config_or_empty())
            {
                continue;
            }
            let before = earlier.and_then(|at| match parse_use(self, bound.registered, from, at) {
                Parsed::Config(config) => Some(config),
                Parsed::Missing | Parsed::Refused(_) => None,
            });
            let fields = bound
                .registered
                .behavior
                .config_stale(before.as_deref(), &*bound.config)
                .ok_or_else(|| Refusal::defect(&entry.behavior, CONFIG_OF_ANOTHER_TYPE))?;
            if !fields.is_empty() {
                stale.push(StaleUse {
                    use_id: entry.id().to_owned(),
                    behavior: entry.behavior.clone(),
                    fields,
                });
            }
        }
        Ok(stale)
    }

    /// Runs a command to its outcome, asking a source for every read and
    /// lock: the host loop for reads that return at once. When a step asks
    /// for locks it takes them, and the core asks again for every read
    /// answered before them ([`Answers::get`]), so every read a rule across
    /// rows decides on is made under its locks. A read or a lock the source
    /// refuses refuses the command; a run that is still asking after
    /// [`MAX_ROUNDS`] is refused as `internal`.
    pub fn drive<S: Source + ?Sized>(
        &self,
        spec: &TypeSpec,
        command: &Command,
        source: &mut S,
    ) -> Outcome {
        let bound = self.command(spec, command);
        let mut answers = Answers::new();
        for _ in 0..MAX_ROUNDS {
            match bound.run(&answers) {
                Step::Done(outcome) => return outcome,
                Step::Read(requests) => {
                    for request in requests {
                        match source.answer(&request) {
                            Ok(answer) => answers.answer(request, answer),
                            Err(refusal) => return Outcome::Refused(refusal),
                        }
                    }
                }
                Step::Lock(keys) => {
                    for key in keys {
                        if let Err(refusal) = source.lock(&key) {
                            return Outcome::Refused(refusal);
                        }
                        answers.hold(key);
                    }
                }
            }
        }
        Outcome::Refused(Refusal::internal(format!(
            "{} of {}: the run still asked for reads or locks after {MAX_ROUNDS} rounds",
            command.action.name(),
            spec.name
        )))
    }
}

/// The own fields one use's config change makes stale
/// ([`Core::config_stale`]).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct StaleUse {
    /// The use's id.
    #[serde(rename = "use")]
    pub use_id: String,
    /// The use's behavior.
    pub behavior: String,
    /// The fields, in the order the behavior gives them.
    pub fields: Vec<String>,
}

/// What answers the core's reads and takes its locks, for [`Core::drive`].
pub trait Source {
    /// The answer to a request, of the variant it asks for, or the refusal
    /// of a request it cannot answer: [`Refusal::internal`] for a kind of
    /// read it does not take (the enum is open) or a read that failed.
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal>;

    /// Takes a lock, held until the command's change set is applied or
    /// dropped, or refuses the command when it cannot (`busy` for a lock
    /// it waited too long on). A host whose one writer holds every lock
    /// takes nothing.
    fn lock(&mut self, key: &LockKey) -> Result<(), Refusal> {
        let _ = key;
        Ok(())
    }
}

/// What one run returns.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Step {
    /// Reads the host answers before it runs the command again.
    Read(Vec<ReadRequest>),
    /// Locks the host takes before it runs the command again, before the
    /// reads they serialize.
    Lock(Vec<LockKey>),
    /// The command's outcome.
    Done(Outcome),
}

impl Step {
    /// The outcome, when the run is done.
    pub fn outcome(&self) -> Option<&Outcome> {
        match self {
            Step::Done(outcome) => Some(outcome),
            _ => None,
        }
    }

    /// The reads the run asks for; empty when it asks for none.
    pub fn reads(&self) -> &[ReadRequest] {
        match self {
            Step::Read(requests) => requests,
            _ => &[],
        }
    }

    /// The locks the run asks for; empty when it asks for none.
    pub fn locks(&self) -> &[LockKey] {
        match self {
            Step::Lock(keys) => keys,
            _ => &[],
        }
    }
}

/// A command's outcome: a refusal, or a change set to apply (boxed, so a
/// step stays small).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Outcome {
    Refused(Refusal),
    Changed(Box<ChangeSet>),
}

impl Outcome {
    pub fn refusal(&self) -> Option<&Refusal> {
        match self {
            Outcome::Refused(refusal) => Some(refusal),
            Outcome::Changed(_) => None,
        }
    }

    pub fn changes(&self) -> Option<&ChangeSet> {
        match self {
            Outcome::Changed(changes) => Some(changes),
            Outcome::Refused(_) => None,
        }
    }

    /// The outcome as a result: the change set, or the refusal.
    pub fn into_result(self) -> Result<ChangeSet, Refusal> {
        match self {
            Outcome::Changed(changes) => Ok(*changes),
            Outcome::Refused(refusal) => Err(refusal),
        }
    }
}
