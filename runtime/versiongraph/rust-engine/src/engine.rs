//! The engine: every graph operation, written once over a storage adapter
//! and the core.
//!
//! A save, a commit and a merge may name the time they are written at, for
//! an import of history made elsewhere (#1043): the engine holds the time to
//! its import permission ([`Engine::with_import_permission`]) and to the
//! rules of `import_time` and `follows`, and hands it to the adapter with
//! each row and with the commit. A write that names none is at the
//! storage's clock.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::future::Future;
use std::sync::Arc;
use std::task::{Context, Poll, Waker};
use std::time::{SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::canonical;
use crate::core::{Change, Conflict, Core, Finding, PreparedTree, Resolution, Tree};
use crate::storage::{
    Commit, NewCommit, NewRef, Patch, Pin, Ref, RefUpdate, Release, ReleaseWrite, ReleasedWrite,
    RowWrite, SnapshotEntry, Storage, Tx,
};
use crate::Error;

/// How many commits a read walks, following a commit's parents, before it
/// stops with [`Error::WalkCeiling`].
pub const DEFAULT_WALK_CEILING: usize = 4096;

/// How many commits past the nearest snapshot on its chain a commit is
/// snapshotted at, unless [`Options::snapshot_every`] says otherwise.
pub const DEFAULT_SNAPSHOT_EVERY: usize = 64;

/// Configures an [`Engine`].
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Options {
    /// The graph's schema epoch: every commit records it, and reads refuse a
    /// commit from a newer one.
    pub schema_epoch: i64,
    /// Bounds a commit walk; 0 is [`DEFAULT_WALK_CEILING`].
    pub walk_ceiling: usize,
    /// The graph's snapshot interval (`@versionGraph({ snapshotEvery })`); 0
    /// is [`DEFAULT_SNAPSHOT_EVERY`].
    pub snapshot_every: usize,
}

/// Runs one graph's operations over a storage adapter.
///
/// Every operation runs in one transaction of the adapter. Every write takes
/// an actor, recorded in the audit columns, and every write through a ref
/// takes the ref's expected version and fails with
/// [`Error::VersionConflict`] when the ref has moved on. Every id the engine
/// takes is a UUID, in its canonical form (base62) or hyphenated; every id
/// it returns is canonical.
#[derive(Clone)]
pub struct Engine {
    pub(crate) core: Core,
    pub(crate) kinds: Arc<Vec<KindRoles>>,
    pub(crate) storage: Arc<dyn Storage>,
    pub(crate) schema_epoch: i64,
    /// The graph's epoch steps ([`Engine::with_epochs`]), checked against its
    /// graph, and each as the engine reads it.
    epochs: Arc<Vec<superschematic_versiongraph::Step>>,
    steps: Arc<Vec<EpochStep>>,
    pub(crate) walk_ceiling: usize,
    pub(crate) snapshot_every: usize,
    /// The permission a write that names a time needs
    /// ([`Engine::with_import_permission`]); `None` for none, and then no
    /// write takes a time.
    pub(crate) import_permission: Option<Arc<str>>,
    /// The engine's clock ([`Engine::with_clock`]); `None` for the system
    /// clock.
    pub(crate) clock: Option<Clock>,
}

impl std::fmt::Debug for Engine {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Engine")
            .field("schema_epoch", &self.schema_epoch)
            .field(
                "steps",
                &self.steps.iter().map(|s| s.epoch).collect::<Vec<_>>(),
            )
            .field("walk_ceiling", &self.walk_ceiling)
            .field("snapshot_every", &self.snapshot_every)
            .field("import_permission", &self.import_permission)
            .field("clock", &self.clock.as_ref().map(|_| "a function"))
            .finish_non_exhaustive()
    }
}

/// An engine's clock: the time now, in whole microseconds since the Unix
/// epoch, as the fixed layout's clock gives it
/// ([`crate::fixed::Options::clock`]).
pub(crate) type Clock = Arc<dyn Fn() -> i64 + Send + Sync>;

/// The furthest a write's time may be from the Unix epoch, either side, in
/// microseconds: 2^53 - 1, which the SQLite layout keeps exactly.
const MAX_TIME_MICROS: i64 = (1 << 53) - 1;

/// The system clock, in microseconds since the Unix epoch.
fn system_clock() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| i64::try_from(d.as_micros()).unwrap_or(i64::MAX))
}

/// Whether a granted permission covers a required one: equal, or the
/// required one nested under it with a dot. The rule the HTTP runtime holds
/// a route's permissions to.
fn covers(granted: &str, required: &str) -> bool {
    granted == required
        || required
            .strip_prefix(granted)
            .is_some_and(|nested| nested.starts_with('.'))
}

/// A write's time as the engine holds it, once it has met the rules of
/// `Engine::import_time`.
#[derive(Debug, Clone, PartialEq, Eq)]
struct ImportTime {
    /// The time's canonical dateTime, to the microsecond: what the engine
    /// hands its storage.
    at: String,
    /// The time in microseconds since the Unix epoch.
    micros: i64,
}

/// The time a write hands its storage with a row or a commit: the canonical
/// dateTime, `None` for the storage's clock.
fn time_of(time: Option<&ImportTime>) -> Option<&str> {
    time.map(|time| time.at.as_str())
}

/// An engine's operations over a storage it borrows rather than its own:
/// what [`Engine::on`] returns, for a caller that holds its storage only
/// for a while, as a host holds a transaction for one call. Each operation
/// is the [`Engine`] operation of the same name, run in one transaction of
/// the borrowed storage. It is `Copy`, and each operation takes it by
/// value, so an operation's future borrows only the engine, the storage and
/// the operation's arguments.
#[derive(Clone, Copy)]
pub struct EngineOn<'a> {
    pub(crate) engine: &'a Engine,
    pub(crate) storage: &'a dyn Storage,
}

impl std::fmt::Debug for EngineOn<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("EngineOn")
            .field("engine", self.engine)
            .finish_non_exhaustive()
    }
}

/// Polls a future once, with a waker that does nothing, and returns its
/// output, or [`Error::Invalid`] when it is not ready yet, dropping it.
///
/// An engine operation awaits nothing but its storage (only
/// [`Engine::run_sweeper`] awaits a timer), so over a storage whose futures
/// are always ready, such as the fixed layout over a synchronous client,
/// one poll runs an operation to its end on the calling thread, with no
/// executor. Over a storage that awaits real IO it is not ready, and is
/// dropped, which rolls back what it began as dropping any operation does.
pub fn ready<F: Future>(future: F) -> Result<F::Output, Error> {
    let mut future = std::pin::pin!(future);
    match future
        .as_mut()
        .poll(&mut Context::from_waker(Waker::noop()))
    {
        Poll::Ready(output) => Ok(output),
        Poll::Pending => Err(Error::Invalid(
            "an operation run synchronously awaited storage that was not ready: run it over a storage \
             whose futures are always ready, such as the fixed layout over a synchronous client"
                .to_owned(),
        )),
    }
}

/// The storage of an engine that has none of its own ([`Engine::unbound`]):
/// every transaction it is asked for fails.
struct Unbound;

#[async_trait]
impl Storage for Unbound {
    async fn begin(&self) -> Result<Box<dyn Tx + '_>, Error> {
        Err(Error::Invalid(
            "the engine has no storage of its own: run its operations over a storage it borrows \
             (Engine::on, Engine::run_on)"
                .to_owned(),
        ))
    }
}

/// The columns of a kind's rows the engine reads.
#[derive(Debug, Clone, Deserialize)]
pub(crate) struct KindRoles {
    #[serde(rename = "kind")]
    pub name: String,
    pub key: String,
    pub id: String,
    pub tombstone: String,
    pub version: String,
    /// Set for a kind that keeps the released tree's rows in a table of its
    /// own (D139), which a release rewrites.
    #[serde(default, rename = "releasedTable")]
    pub released_table: Option<String>,
    #[serde(default)]
    pub columns: BTreeMap<String, String>,
}

impl KindRoles {
    /// Whether the kind keeps a released table.
    fn keeps_released(&self) -> bool {
        self.released_table
            .as_deref()
            .is_some_and(|table| !table.is_empty())
    }
}

/// One of the graph's epoch steps, as the engine reads it.
pub(crate) struct EpochStep {
    epoch: i64,
    /// By kind, the classes to read a history image by when this is the
    /// first step above its epoch (see [`step_back`]).
    columns: HashMap<String, BTreeMap<String, String>>,
}

/// A transform of an epoch step, which has one member.
#[derive(Deserialize, Serialize)]
struct Transform {
    #[serde(skip_serializing_if = "Option::is_none")]
    rename: Option<Renamed>,
    #[serde(skip_serializing_if = "Option::is_none")]
    drop: Option<Dropped>,
    #[serde(skip_serializing_if = "Option::is_none")]
    fill: Option<Filled>,
    #[serde(skip_serializing_if = "Option::is_none")]
    map: Option<Mapped>,
}

#[derive(Deserialize, Serialize)]
struct Renamed {
    from: String,
    to: String,
}

#[derive(Deserialize, Serialize)]
struct Dropped {
    column: String,
}

#[derive(Deserialize, Serialize)]
struct Filled {
    column: String,
    value: Value,
}

#[derive(Deserialize, Serialize)]
struct Mapped {
    column: String,
    /// Pairs of an old value and the new one.
    values: Vec<(Value, Value)>,
}

/// Gives each column of a row, before `transforms`, the class of the column
/// its value is in after them: a renamed column has its new name's class,
/// whatever column has its old name since, so an image has one form for
/// every step above it to name (#1254). A column the transforms drop, or
/// leave in one `after` lacks, has none. It reads each constant the
/// transforms write, a fill's value or a map's new one, by the class its
/// column has there, so a later step finds it in the form it finds an
/// image's value in.
fn step_back(
    after: &BTreeMap<String, String>,
    transforms: &mut [Transform],
) -> Result<BTreeMap<String, String>, Error> {
    let mut before = after.clone();
    for t in transforms.iter_mut().rev() {
        if let Some(filled) = &mut t.fill {
            filled.value = recorded_value(&before, &filled.column, &filled.value)?;
        }
        if let Some(mapped) = &mut t.map {
            for (_, new) in &mut mapped.values {
                *new = recorded_value(&before, &mapped.column, new)?;
            }
        }
        if let Some(dropped) = &t.drop {
            before.remove(&dropped.column);
        }
        if let Some(renamed) = &t.rename {
            match before.get(&renamed.to).cloned() {
                Some(class) => before.insert(renamed.from.clone(), class),
                None => before.remove(&renamed.from),
            };
        }
    }
    Ok(before)
}

/// `value` as [`canonical::recorded_row_value`] reads it in `column`.
fn recorded_value(
    columns: &BTreeMap<String, String>,
    column: &str,
    value: &Value,
) -> Result<Value, Error> {
    let row = canonical::recorded_row_value(columns, &json!({ column: value }))?;
    let mut read: BTreeMap<String, Value> = serde_json::from_str(&row)
        .map_err(|e| Error::Invalid(format!("read the epoch steps: {e}")))?;
    Ok(read.remove(column).unwrap_or_default())
}

/// One kind's edits of a ref. `upsert` writes each row as the ref's row of
/// its entity, found by its entity key; a row without one is a new entity,
/// whose key the database generates. `delete` writes a row that deletes
/// each entity, by entity key, on the ref. `unset` removes the ref's own row
/// of each entity, so the ref reads the entity through its base again.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct KindEdits {
    pub upsert: Vec<Value>,
    pub delete: Vec<String>,
    pub unset: Vec<String>,
}

/// A save's edits by kind. Save applies every kind's upserts, then every
/// kind's deletes, then every kind's unsets, each in descriptor order.
pub type Edits = BTreeMap<String, KindEdits>;

/// A commit's message (`""` for none), whether it is tagged, and the time it
/// is written at.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct CommitOptions {
    pub message: String,
    /// A tagged commit takes the root's next sequence.
    pub tag: bool,
    /// The time the commit is written at, its `created_at`, and the time of
    /// every row the operation writes: the rows a merge writes onto its
    /// target, and the rows an epoch boundary writes again. It is read and
    /// refused as [`SaveOptions::at`] is, and it is [`Error::InvalidTime`]
    /// too when it is before the time of the commit the new one is written
    /// on (the ref's head, or its base when it has no commit of its own)
    /// or, for a merge, before the time of the source's head. `None`, or an
    /// empty one, and the commit is at the storage's clock, and
    /// `permissions` is not read.
    pub at: Option<String>,
    /// The permissions the caller holds, which `at` is held to as
    /// [`SaveOptions::permissions`] is.
    pub permissions: Vec<String>,
}

/// The time a save's rows are written at, and the permissions the time is
/// held to: an import of history made elsewhere names the time each of its
/// writes happened (#1043).
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct SaveOptions {
    /// The time of every row the save writes: its `updated_at`, and its
    /// `created_at` when the save creates the ref's row of the entity. A
    /// date-time with an offset (RFC 3339), kept to the microsecond, digits
    /// past it dropped. `None`, or an empty one, and the rows are written at
    /// the storage's clock, and `permissions` is not read.
    ///
    /// The engine refuses a time before it writes anything. On an engine
    /// with no import permission ([`Engine::with_import_permission`]), or
    /// with permissions that do not cover it, the write is
    /// [`Error::ImportForbidden`]. A time that is not a date-time with an
    /// offset, is more than 2^53 - 1 microseconds from the Unix epoch, or is
    /// after the engine's clock is [`Error::InvalidTime`].
    pub at: Option<String>,
    /// The permissions the caller holds. One covers the import permission
    /// when they are equal or the import permission is nested under it with
    /// a dot: `recipes` covers `recipes.import`, and `recipesx` does not.
    pub permissions: Vec<String>,
}

/// A saved ref at its new version and the rows Save upserted, as stored, in
/// edit order per kind.
#[derive(Debug, Clone, PartialEq)]
pub struct SaveResult {
    pub ref_: Ref,
    pub saved: Tree,
}

/// A ref at its new version and the commit written, `None` when there was
/// nothing to commit.
#[derive(Debug, Clone, PartialEq)]
pub struct CommitResult {
    pub ref_: Ref,
    pub commit: Option<Commit>,
}

/// The target of a merge, or the change set a rebase moved, and the commit
/// written. When `conflicts` is not empty nothing was written and `ref_` is
/// the ref as it was.
#[derive(Debug, Clone, PartialEq)]
pub struct MergeResult {
    pub ref_: Ref,
    pub commit: Option<Commit>,
    pub conflicts: Vec<Conflict>,
}

/// A tree in the core's order (rows by their order column, then by entity
/// key), its content hash, and, for a composed ref, the problems compose
/// found.
#[derive(Debug, Clone, PartialEq)]
pub struct TreeResult {
    pub tree: Tree,
    pub content_hash: String,
    pub findings: Vec<Finding>,
}

/// One commit that changed an entity, what it did to it (`operation` is
/// `ADD`, `UPDATE` or `DELETE`), and the entity's canonical row as of the
/// commit, as the commit's tree holds it: `None` for a `DELETE`, and for a
/// row version history no longer holds.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EntityChange {
    pub commit: Commit,
    pub operation: String,
    pub row: Option<Value>,
}

/// A root's release pointer and the tree of the commit it names.
#[derive(Debug, Clone, PartialEq)]
pub struct ReleasedResult {
    pub release: Release,
    pub tree: TreeResult,
}

/// What the engine reads of one row.
struct RowRoles {
    key: String,
    id: String,
    version: i64,
    tombstone: bool,
}

/// An entity of a tree: its kind and entity key.
type Entity = (String, String);

/// A commit's tree as the row versions it holds, by entity, in kind and
/// entity key order.
type PinSet = BTreeMap<Entity, SnapshotEntry>;

/// A commit's tree as its pin set (see `resolve`).
pub(crate) struct Resolved {
    pub(crate) pins: PinSet,
    /// The commit's distance from the nearest snapshot on its chain: 0 for a
    /// snapshotted commit, else how many commits separate them, the snapshot
    /// excluded, counting a chain with no snapshot from before its first
    /// commit.
    pub(crate) distance: usize,
    /// The commit's schema epoch, which its tree's rows are read at; the
    /// engine's for no commit.
    pub(crate) epoch: i64,
    /// The oldest epoch of a commit that pinned a row version the tree
    /// holds; the engine's for no commit.
    pub(crate) oldest: i64,
}

/// Only immutable history images are shared. Each operation starts a fresh
/// memo, and composing a ref always reads its mutable rows again.
type Materializations = HashMap<String, Arc<Materialized>>;

struct Materialized {
    tree: PreparedTree,
    resolved: Resolved,
}

/// What a commit writes so that every row version it pins was written at
/// the engine's epoch (see `Engine::boundary`).
#[derive(Default)]
struct EpochBoundary {
    /// Whether the commit writes every live entity again.
    full: bool,
    /// Whether rows the ref reads through from its base are from an older
    /// epoch.
    base_stale: bool,
    /// The rows a full boundary wrote, as stored, by entity.
    written: HashMap<Entity, Value>,
}

/// Each kind's rows by entity key.
type Index = HashMap<String, HashMap<String, Value>>;

/// Normalizes a UUID argument to its canonical form.
pub(crate) fn id(what: &str, value: &str) -> Result<String, Error> {
    canonical::uuid(value).map_err(|mut error| {
        error.message = format!("{what}: {}", error.message);
        Error::Canonical(error)
    })
}

/// Normalizes a write's actor; an empty one is [`Error::NoActor`].
pub(crate) fn actor_id(actor: &str) -> Result<String, Error> {
    if actor.is_empty() {
        return Err(Error::NoActor);
    }
    id("actor", actor)
}

/// Commits the transaction when the operation succeeded and rolls it back
/// otherwise, returning the operation's error.
pub(crate) async fn finish<T>(tx: Box<dyn Tx + '_>, result: Result<T, Error>) -> Result<T, Error> {
    match result {
        Ok(value) => {
            tx.commit().await?;
            Ok(value)
        }
        Err(error) => {
            // The operation's error is what the caller needs; a failed
            // rollback ends the transaction as surely.
            let _ = tx.rollback().await;
            Err(error)
        }
    }
}

impl Engine {
    /// The engine of the graph `descriptor` describes (version 3), over
    /// `storage`. The core checks the descriptor.
    pub fn new(
        descriptor: &str,
        storage: Arc<dyn Storage>,
        options: Options,
    ) -> Result<Self, Error> {
        let descriptor: Value = serde_json::from_str(descriptor)
            .map_err(|e| Error::Invalid(format!("read the descriptor: {e}")))?;
        let core = Core::new(descriptor)?;
        #[derive(Deserialize)]
        struct Kinds {
            kinds: Vec<KindRoles>,
        }
        let kinds: Kinds = Kinds::deserialize(&*core.descriptor)
            .map_err(|e| Error::Invalid(format!("read the descriptor: {e}")))?;
        Ok(Engine {
            core,
            kinds: Arc::new(kinds.kinds),
            storage,
            schema_epoch: options.schema_epoch,
            epochs: Arc::new(Vec::new()),
            steps: Arc::new(Vec::new()),
            walk_ceiling: if options.walk_ceiling == 0 {
                DEFAULT_WALK_CEILING
            } else {
                options.walk_ceiling
            },
            snapshot_every: if options.snapshot_every == 0 {
                DEFAULT_SNAPSHOT_EVERY
            } else {
                options.snapshot_every
            },
            import_permission: None,
            clock: None,
        })
    }

    /// A copy of the engine with `permission` as its import permission: the
    /// permission a write that names a time needs ([`SaveOptions::at`],
    /// [`CommitOptions::at`]), which the write's permissions must cover. An
    /// empty one is none, as an engine is made: no write takes a time,
    /// whoever asks.
    pub fn with_import_permission(&self, permission: &str) -> Self {
        Engine {
            import_permission: (!permission.is_empty()).then(|| Arc::from(permission)),
            ..self.clone()
        }
    }

    /// The engine's import permission, `None` for none.
    pub fn import_permission(&self) -> Option<&str> {
        self.import_permission.as_deref()
    }

    /// A copy of the engine that reads `clock` for the time now, in whole
    /// microseconds since the Unix epoch, which no write's time may be
    /// after. Without one the engine reads the system clock. Give the engine
    /// the clock its storage writes with, when the storage has one of its
    /// own ([`crate::fixed::Options::clock`]).
    pub fn with_clock(&self, clock: impl Fn() -> i64 + Send + Sync + 'static) -> Self {
        Engine {
            clock: Some(Arc::new(clock)),
            ..self.clone()
        }
    }

    /// The time a write names, held to the rules every write's time meets
    /// before its transaction begins, in this order; `None` for a write
    /// that names none, whose permissions are not read.
    ///
    /// The engine must have an import permission and the write's
    /// permissions must cover it, else [`Error::ImportForbidden`], whatever
    /// the time is. The time must be a date-time with an offset, as the
    /// canonical `dateTime` rule reads one, else [`Error::InvalidTime`]; it
    /// is kept to the microsecond, the precision the adapters store, with
    /// finer digits dropped. It must not be more than 2^53 - 1 microseconds
    /// from the Unix epoch, which the SQLite layout cannot hold, nor after
    /// the engine's clock: nothing is written in the future, so a later
    /// write at the clock's time is never before it.
    fn import_time(
        &self,
        at: Option<&str>,
        permissions: &[String],
    ) -> Result<Option<ImportTime>, Error> {
        let Some(at) = at.filter(|at| !at.is_empty()) else {
            return Ok(None);
        };
        let Some(required) = self.import_permission.as_deref() else {
            return Err(Error::ImportForbidden("this graph has none".to_owned()));
        };
        if !permissions.iter().any(|granted| covers(granted, required)) {
            return Err(Error::ImportForbidden(required.to_owned()));
        }
        let micros =
            canonical::date_time_micros(at).map_err(|error| Error::InvalidTime(error.message))?;
        if !(-MAX_TIME_MICROS..=MAX_TIME_MICROS).contains(&micros) {
            return Err(Error::InvalidTime(format!(
                "{at} is more than 2^53 - 1 microseconds from the Unix epoch"
            )));
        }
        let now = self
            .clock
            .as_ref()
            .map_or_else(system_clock, |clock| clock());
        if micros > now {
            return Err(Error::InvalidTime(format!(
                "{at} is after the engine's clock"
            )));
        }
        let at = canonical::date_time_of_micros(micros)
            .map_err(|error| Error::InvalidTime(error.message))?;
        Ok(Some(ImportTime { at, micros }))
    }

    /// Holds a commit's time to the commit it follows: a commit is never
    /// older than its parent, nor a merge's than its source's head. `commit`
    /// is the commit followed, `None` for none; a time before its time is
    /// [`Error::InvalidTime`], and a time equal to it is taken.
    async fn follows(
        &self,
        tx: &mut dyn Tx,
        time: Option<&ImportTime>,
        commit: Option<&str>,
        what: &str,
    ) -> Result<(), Error> {
        let (Some(time), Some(commit)) = (time, commit) else {
            return Ok(());
        };
        let followed = tx.read_commit(commit).await?;
        if time.micros < canonical::date_time_micros(&followed.created_at)? {
            return Err(Error::InvalidTime(format!(
                "{} is before {what}, commit {} of {}",
                time.at, followed.id, followed.created_at
            )));
        }
        Ok(())
    }

    /// The engine with the graph's epoch steps, the core's `upgrade` steps,
    /// as JSON text: an array of `{"epoch", "kinds"}`, each epoch at most
    /// the engine's, that say how a row written before each epoch reads at
    /// it. A tree of a commit from an older epoch is read through every
    /// step above its epoch, and a commit pins only rows written at the
    /// engine's epoch (see `boundary`). Without steps every older commit
    /// reads as it was written. The core checks the steps.
    pub fn with_epochs(mut self, epochs: &str) -> Result<Self, Error> {
        let epochs: Value = serde_json::from_str(epochs)
            .map_err(|e| Error::Invalid(format!("read the epoch steps: {e}")))?;
        self.core.steps(epochs.clone(), self.schema_epoch)?;
        #[derive(Deserialize, Serialize)]
        struct Step {
            epoch: i64,
            kinds: BTreeMap<String, Vec<Transform>>,
        }
        let mut read: Vec<Step> = serde_json::from_value(epochs)
            .map_err(|e| Error::Invalid(format!("read the epoch steps: {e}")))?;
        // After the last step a row has the descriptor's columns, so the
        // steps are read from the last to the first.
        let mut columns: HashMap<_, _> = self
            .kinds
            .iter()
            .map(|k| (k.name.clone(), k.columns.clone()))
            .collect();
        let mut steps = Vec::with_capacity(read.len());
        for step in read.iter_mut().rev() {
            for (kind, transforms) in &mut step.kinds {
                if let Some(after) = columns.get_mut(kind) {
                    *after = step_back(after, transforms)?;
                }
            }
            steps.push(EpochStep {
                epoch: step.epoch,
                columns: columns.clone(),
            });
        }
        steps.reverse();
        self.steps = Arc::new(steps);
        // The steps with their constants in canonical form (see step_back).
        self.epochs = Arc::new(self.core.steps(json!(read), self.schema_epoch)?);
        Ok(self)
    }

    /// The index of the first epoch step above `epoch`, or how many steps
    /// there are when none is. Every step is at most the engine's epoch.
    fn step_above(&self, epoch: i64) -> usize {
        self.steps
            .iter()
            .position(|step| step.epoch > epoch)
            .unwrap_or(self.steps.len())
    }

    /// Whether an epoch step lies above `from` and at most `to`: whether a
    /// row written at `from` reads differently at `to`.
    fn transforms_between(&self, from: i64, to: i64) -> bool {
        self.step_above(from) < self.step_above(to)
    }

    /// The engine of the graph `descriptor` describes, as [`Engine::new`]
    /// reads it, with no storage of its own: its operations run over a
    /// storage the caller lends for each ([`Engine::on`],
    /// [`Engine::run_on`]), and the engine's own operations fail with
    /// [`Error::Invalid`]. A host that runs every operation inside a
    /// transaction of its own builds its engine so.
    pub fn unbound(descriptor: &str, options: Options) -> Result<Self, Error> {
        Engine::new(descriptor, Arc::new(Unbound), options)
    }

    /// The engine's operations over `storage`, which they borrow for as long
    /// as the value lives, in place of the engine's own. `storage` need not
    /// be `'static`: it may borrow a transaction its caller holds.
    pub fn on<'a>(&'a self, storage: &'a dyn Storage) -> EngineOn<'a> {
        EngineOn {
            engine: self,
            storage,
        }
    }

    /// Runs one operation over `storage`, borrowed for the call, on the
    /// calling thread and without an executor, and returns its result. `op`
    /// calls one operation of the [`EngineOn`] it is given, and [`ready`]
    /// polls the operation's future once. So a host that holds a transaction
    /// runs a graph operation inside it synchronously, over a storage that
    /// borrows the transaction and whose futures are always ready (the
    /// fixed layout over a synchronous client). An operation whose storage
    /// was not ready fails with [`Error::Invalid`].
    ///
    /// ```no_run
    /// # use superschematic_versiongraph_engine::{storage::Storage, Edits, Engine, Error, Ref};
    /// # fn example(engine: &Engine, storage: &dyn Storage, actor: &str, draft: &Ref, edits: &Edits) -> Result<(), Error> {
    /// // The operation's future borrows its arguments, so they outlive the closure.
    /// let saved = engine.run_on(storage, |e| e.save(actor, &draft.id, draft.version, edits))?;
    /// # Ok(())
    /// # }
    /// ```
    pub fn run_on<'a, T, F>(
        &'a self,
        storage: &'a dyn Storage,
        op: impl FnOnce(EngineOn<'a>) -> F,
    ) -> Result<T, Error>
    where
        F: Future<Output = Result<T, Error>>,
    {
        ready(op(self.on(storage)))?
    }

    /// A copy of the engine over another storage.
    pub fn with_storage(&self, storage: Arc<dyn Storage>) -> Self {
        Engine {
            storage,
            ..self.clone()
        }
    }

    /// A copy of the engine that walks at most `n` commits to read a
    /// commit's tree, and fails with [`Error::WalkCeiling`] past them. 0 is
    /// [`DEFAULT_WALK_CEILING`].
    pub fn with_walk_ceiling(&self, n: usize) -> Self {
        Engine {
            walk_ceiling: if n == 0 { DEFAULT_WALK_CEILING } else { n },
            ..self.clone()
        }
    }

    /// The graph's descriptor.
    pub fn descriptor(&self) -> &Value {
        &self.core.descriptor
    }

    /// The engine's storage.
    pub fn storage(&self) -> &Arc<dyn Storage> {
        &self.storage
    }

    /// The canonical row of a row of `kind` whose values are the schema
    /// runtime's JSON for each column's field type, as a typed value
    /// serializes: what a typed facade hands the engine. A column the kind
    /// lacks is refused.
    pub fn canonical_row(&self, kind: &str, row: &Value) -> Result<Value, Error> {
        let text = canonical::row_value(&self.kind(kind)?.columns, row)?;
        serde_json::from_str(&text)
            .map_err(|e| Error::Invalid(format!("reread a canonical row: {e}")))
    }

    fn kind(&self, name: &str) -> Result<&KindRoles, Error> {
        self.kinds
            .iter()
            .find(|k| k.name == name)
            .ok_or_else(|| Error::Invalid(format!("unknown kind {name:?}")))
    }

    /// Creates a primary line of `root`: a ref with no parent.
    pub async fn create_primary(&self, actor: &str, root: &str, name: &str) -> Result<Ref, Error> {
        self.on(&*self.storage)
            .create_primary(actor, root, name)
            .await
    }

    /// Creates a change set of `from_ref` whose base is `from_ref`'s head.
    pub async fn branch(&self, actor: &str, from_ref: &str, name: &str) -> Result<Ref, Error> {
        self.branch_at(actor, from_ref, name, None).await
    }

    /// Creates a change set of `from_ref` whose base is the commit `base`
    /// names: a commit of `from_ref`'s root, so a change set can start at an
    /// older commit and merge three ways against it. No base, or an empty
    /// one, is `from_ref`'s head, as [`Engine::branch`] takes it. A base
    /// that does not exist is [`Error::NotFound`]; another root's is
    /// [`Error::RootMismatch`].
    pub async fn branch_at(
        &self,
        actor: &str,
        from_ref: &str,
        name: &str,
        base: Option<&str>,
    ) -> Result<Ref, Error> {
        self.on(&*self.storage)
            .branch_at(actor, from_ref, name, base)
            .await
    }

    /// Applies edits to a change set at `version`. It refuses a sealed ref,
    /// and a primary line with [`Error::PrimaryMergeOnly`].
    pub async fn save(
        &self,
        actor: &str,
        ref_id: &str,
        version: i64,
        edits: &Edits,
    ) -> Result<SaveResult, Error> {
        self.on(&*self.storage)
            .save(actor, ref_id, version, edits)
            .await
    }

    /// [`Engine::save`], at the time `options` names: the time of every row
    /// the save writes, each upsert's row and the row each delete writes,
    /// held to `options`' permissions (see [`SaveOptions`]). Without a time
    /// the rows are written at the storage's clock, as [`Engine::save`]
    /// writes them, and the permissions are not read.
    pub async fn save_with(
        &self,
        actor: &str,
        ref_id: &str,
        version: i64,
        edits: &Edits,
        options: &SaveOptions,
    ) -> Result<SaveResult, Error> {
        self.on(&*self.storage)
            .save_with(actor, ref_id, version, edits, options)
            .await
    }

    /// Saves in a transaction. `at` is the time the save names, already
    /// checked, `None` for the storage's clock.
    async fn save_in(
        &self,
        tx: &mut dyn Tx,
        actor: &str,
        ref_id: &str,
        version: i64,
        edits: &Edits,
        at: Option<&str>,
    ) -> Result<SaveResult, Error> {
        let r = self.read_draft(tx, ref_id, version).await?;
        let mut saved = Tree::new();
        let mut deletes = false;
        for k in self.kinds.iter() {
            let Some(kind_edits) = edits.get(&k.name) else {
                continue;
            };
            if !kind_edits.upsert.is_empty() {
                let writes = kind_edits
                    .upsert
                    .iter()
                    .cloned()
                    .map(|row| row_write(&r, row, actor, at))
                    .collect();
                saved.insert(k.name.clone(), tx.upsert_rows(&k.name, writes).await?);
            }
            deletes = deletes || !kind_edits.delete.is_empty();
        }
        self.check_saved(&saved)?;
        if deletes {
            let (composed, _, _) = self
                .compose_ref(tx, &r, &mut Materializations::new())
                .await?;
            let by_key = self.index(composed.rows())?;
            for k in self.kinds.iter() {
                let mut writes = Vec::new();
                for key in edits.get(&k.name).map_or(&[][..], |e| &e.delete[..]) {
                    let key = id("entity key", key)?;
                    writes.push(delete_write(&r, &by_key, &k.name, &key, actor, at)?);
                }
                if !writes.is_empty() {
                    tx.upsert_rows(&k.name, writes).await?;
                }
            }
        }
        for k in self.kinds.iter() {
            for key in edits.get(&k.name).map_or(&[][..], |e| &e.unset[..]) {
                let key = id("entity key", key)?;
                if !tx.remove_row(&k.name, &r.id, &key, actor).await? {
                    return Err(Error::EntityNotFound(format!(
                        "no {} override of {key}",
                        k.name
                    )));
                }
            }
        }
        let ref_ = tx
            .update_ref(RefUpdate {
                id: r.id.clone(),
                version: r.version,
                actor: actor.to_owned(),
                ..RefUpdate::default()
            })
            .await?;
        Ok(SaveResult { ref_, saved })
    }

    /// Puts one parent's children of `kind` in the order `keys` gives, on a
    /// change set at `version` (D137). `keys` are the entity keys of every
    /// live child of `parent` in the ref's tree, in the order wanted; no
    /// parent is the rows of the kind that have none. The longest run of
    /// children already in order keeps its order keys, and each other child
    /// takes a new one between its neighbors', written as the ref's row of
    /// it. It returns the ref at its new version and the rows written, in
    /// the order wanted. The kind's order is a string key: the core refuses
    /// another with `order_not_a_key`, and a list that is not exactly the
    /// parent's live children with `invalid_arrangement`. It refuses a
    /// sealed ref, and a primary line with [`Error::PrimaryMergeOnly`].
    pub async fn arrange(
        &self,
        actor: &str,
        ref_id: &str,
        version: i64,
        kind: &str,
        parent: Option<&str>,
        keys: &[String],
    ) -> Result<SaveResult, Error> {
        self.on(&*self.storage)
            .arrange(actor, ref_id, version, kind, parent, keys)
            .await
    }

    /// Composes a change set at `version`, diffs it against its last commit
    /// (or its base), writes a commit with a patch per changed entity and
    /// moves the ref's head. It returns [`Error::NothingToCommit`] when
    /// nothing changed, [`Error::InvalidTree`] when the composed tree breaks
    /// the graph's rules, and [`Error::PrimaryMergeOnly`] for a primary line,
    /// whose commits Merge writes. `options`' time is the commit's, held to
    /// `options`' permissions (see [`CommitOptions`]), and never before the
    /// time of the ref's head, or of its base when it has no commit of its
    /// own.
    pub async fn commit(
        &self,
        actor: &str,
        ref_id: &str,
        version: i64,
        options: &CommitOptions,
    ) -> Result<CommitResult, Error> {
        self.on(&*self.storage)
            .commit(actor, ref_id, version, options)
            .await
    }

    /// Commits a change set at `version` when it has changes, and seals it:
    /// the ref then refuses writes. A primary line is
    /// [`Error::PrimaryMergeOnly`].
    pub async fn seal(
        &self,
        actor: &str,
        ref_id: &str,
        version: i64,
    ) -> Result<CommitResult, Error> {
        self.on(&*self.storage).seal(actor, ref_id, version).await
    }

    /// Merges `source`'s head into `target` at `target_version`, against
    /// `source`'s base. Without conflicts it writes the result onto `target`
    /// and commits it in the same transaction, with `options`' message and
    /// tag. With conflicts left after `resolutions` it returns them and
    /// writes nothing. Merge is the only write a primary line takes.
    /// `options`' time is the time of the commit and of the rows written
    /// onto `target`, held to `options`' permissions (see
    /// [`CommitOptions`]), and never before the time of `target`'s head (or
    /// its base, with none) or of `source`'s head.
    pub async fn merge(
        &self,
        actor: &str,
        source: &str,
        target: &str,
        target_version: i64,
        resolutions: &[Resolution],
        options: &CommitOptions,
    ) -> Result<MergeResult, Error> {
        self.on(&*self.storage)
            .merge(actor, source, target, target_version, resolutions, options)
            .await
    }

    /// Moves a change set at `version` onto its parent's head. It merges the
    /// parent's head into the change set, with the change set's base as the
    /// merge base and its composed tree, uncommitted work included, as ours.
    /// With conflicts left after `resolutions` it returns them and writes
    /// nothing. Otherwise it writes the change set's rows so it composes to
    /// the merged tree over the parent's head, makes that head its base, and
    /// commits on it with its previous head (or, with none, its new base) as
    /// the parent, so its history keeps its commits. A primary line has no
    /// parent to rebase onto: [`Error::NoParent`].
    pub async fn rebase(
        &self,
        actor: &str,
        draft: &str,
        version: i64,
        resolutions: &[Resolution],
    ) -> Result<MergeResult, Error> {
        self.on(&*self.storage)
            .rebase(actor, draft, version, resolutions)
            .await
    }

    async fn rebase_in(
        &self,
        tx: &mut dyn Tx,
        actor: &str,
        draft: &str,
        version: i64,
        resolutions: &[Resolution],
    ) -> Result<MergeResult, Error> {
        let d = self.read_ref(tx, draft, Some(version), true).await?;
        let Some(parent_id) = d.parent.clone() else {
            return Err(Error::NoParent);
        };
        let parent = self.read_ref(tx, &parent_id, None, false).await?;
        if parent.head == d.base {
            // Already on the parent's head: nothing to merge.
            let ref_ = tx
                .update_ref(RefUpdate {
                    id: d.id.clone(),
                    version: d.version,
                    actor: actor.to_owned(),
                    ..RefUpdate::default()
                })
                .await?;
            return Ok(MergeResult {
                ref_,
                commit: None,
                conflicts: Vec::new(),
            });
        }
        let mut memo = Materializations::new();
        let base = self
            .materialize_tree(tx, d.base.as_deref(), &mut memo)
            .await?;
        let theirs = self
            .materialize_tree(tx, parent.head.as_deref(), &mut memo)
            .await?;
        let (ours, _, own) = self.compose_ref(tx, &d, &mut memo).await?;
        let merged = self.core_merge(&base.tree, &ours, &theirs.tree, resolutions)?;
        if !merged.conflicts.is_empty() {
            return Ok(MergeResult {
                ref_: d,
                commit: None,
                conflicts: merged.conflicts,
            });
        }
        let mut moved = d.clone();
        moved.base = parent.head.clone();
        self.overlay(tx, &moved, &theirs.tree, &merged.merged, &ours, &own, actor)
            .await?;
        let own_since = d.head.as_deref().or(d.base.as_deref());
        let written = match self
            .write_commit(
                tx,
                &moved,
                &CommitOptions::default(),
                actor,
                own_since,
                None,
                &mut memo,
            )
            .await
        {
            Ok(commit) => Some(commit),
            Err(Error::NothingToCommit) => None,
            Err(error) => return Err(error),
        };
        let ref_ = tx
            .update_ref(RefUpdate {
                id: d.id.clone(),
                version: d.version,
                head: written.as_ref().map(|c| c.id.clone()),
                base: parent.head.clone(),
                seal: false,
                actor: actor.to_owned(),
            })
            .await?;
        Ok(MergeResult {
            ref_,
            commit: written,
            conflicts: Vec::new(),
        })
    }

    /// Writes the rows that make a change set at `version` compose to the
    /// tree of `to_commit`, and commits them. History is never rewritten. A
    /// primary line is [`Error::PrimaryMergeOnly`]: revert a change set of it
    /// and merge that.
    pub async fn revert(
        &self,
        actor: &str,
        ref_id: &str,
        version: i64,
        to_commit: &str,
    ) -> Result<CommitResult, Error> {
        self.on(&*self.storage)
            .revert(actor, ref_id, version, to_commit)
            .await
    }

    /// Points `root`'s release at `commit`, a tagged commit of `root`, fenced
    /// by the pointer's version: 0 for the root's first release. It
    /// snapshots the commit and writes no member rows, so a rollback is a
    /// release of an earlier tagged commit, and the pointer's history is the
    /// release log. An untagged commit is [`Error::NotTagged`]; another
    /// root's is [`Error::RootMismatch`].
    ///
    /// For each kind that keeps a released table (D139) it rewrites the
    /// root's rows there in the same transaction, from the diff between the
    /// tree of the commit released before and this one's: an added or
    /// changed entity is written with this commit and its sequence, and a
    /// deleted one removed. A root's first release writes the whole tree,
    /// and so does a release of the commit already released, which rebuilds
    /// the root's rows.
    pub async fn release(
        &self,
        actor: &str,
        root: &str,
        commit: &str,
        version: i64,
    ) -> Result<Release, Error> {
        self.on(&*self.storage)
            .release(actor, root, commit, version)
            .await
    }

    /// Reads `root`'s release pointer and the tree of the commit it names. A
    /// root that has never been released is [`Error::NotFound`].
    pub async fn released(&self, root: &str) -> Result<ReleasedResult, Error> {
        self.on(&*self.storage).released(root).await
    }

    /// Reads a commit's tree: the nearest snapshot on its chain with each
    /// later commit's patches laid over it, the nearest winning and a
    /// `DELETE` removing the entity.
    pub async fn materialize(&self, commit: &str) -> Result<TreeResult, Error> {
        self.on(&*self.storage).materialize(commit).await
    }

    /// Reads a ref's tree: its base commit's tree with the ref's own rows
    /// laid over it.
    pub async fn compose(&self, ref_id: &str) -> Result<TreeResult, Error> {
        self.on(&*self.storage).compose(ref_id).await
    }

    /// Lists the entities the trees of two commits differ on.
    pub async fn diff(&self, from: &str, to: &str) -> Result<Vec<Change>, Error> {
        self.on(&*self.storage).diff(from, to).await
    }

    /// Lists the commits a ref wrote, newest first.
    pub async fn history(&self, ref_id: &str) -> Result<Vec<Commit>, Error> {
        self.on(&*self.storage).history(ref_id).await
    }

    /// Lists the commits of `root`'s primary line that changed the entity
    /// `key` of `kind`, newest first, each with what it did to the entity
    /// (D138) and, but for a `DELETE`, the entity's row as of the commit:
    /// the row version the commit's patch pins, read from history as the
    /// engine's epoch reads it, which is the row the commit's tree holds; an
    /// entry whose row version history no longer holds has none. It reads
    /// the line's commits, the entity's patches among them and those row
    /// versions, and no tree. A root with several primary lines lists each
    /// line's in the order the lines were created; one with none, or an
    /// entity no commit changed, lists nothing. It walks at most the
    /// engine's ceiling of commits a line.
    pub async fn entity_history(
        &self,
        root: &str,
        kind: &str,
        key: &str,
    ) -> Result<Vec<EntityChange>, Error> {
        self.on(&*self.storage)
            .entity_history(root, kind, key)
            .await
    }

    /// Soft-deletes a ref at `version`, which frees its name.
    pub async fn discard(&self, actor: &str, ref_id: &str, version: i64) -> Result<(), Error> {
        self.on(&*self.storage)
            .discard(actor, ref_id, version)
            .await
    }

    /// Whether any kind keeps a released table.
    fn keeps_released(&self) -> bool {
        self.kinds.iter().any(KindRoles::keeps_released)
    }

    /// Reads the commit `root`'s release names before a release moves it,
    /// `None` for a root never released, when a kind keeps a released table;
    /// the engine reads nothing otherwise.
    async fn released_before(&self, tx: &mut dyn Tx, root: &str) -> Result<Option<String>, Error> {
        if !self.keeps_released() {
            return Ok(None);
        }
        match tx.read_release(root).await {
            Ok(held) => Ok(Some(held.commit)),
            Err(Error::NotFound) => Ok(None),
            Err(error) => Err(error),
        }
    }

    /// Rewrites the released tables' rows of a commit's root, for a release
    /// that moved the root's pointer from `before` to `commit`, whose
    /// sequence is `sequence`.
    async fn write_released(
        &self,
        tx: &mut dyn Tx,
        before: Option<&str>,
        commit: &Commit,
        sequence: i64,
    ) -> Result<(), Error> {
        if !self.keeps_released() {
            return Ok(());
        }
        // A first release, and a release of the commit already released,
        // write the whole tree over whatever the tables hold of the root.
        let replace = before.is_none_or(|before| before == commit.id);
        let mut memo = Materializations::new();
        let from = self
            .materialize_tree(tx, if replace { None } else { before }, &mut memo)
            .await?;
        let to = self
            .materialize_tree(tx, Some(&commit.id), &mut memo)
            .await?;
        let changes = self.core.diff(&from.tree, &to.tree)?;
        for k in self.kinds.iter().filter(|k| k.keeps_released()) {
            let mut write = ReleasedWrite {
                root: commit.root.clone(),
                commit: commit.id.clone(),
                sequence,
                replace,
                ..ReleasedWrite::default()
            };
            for change in changes.iter().filter(|change| change.kind == k.name) {
                if change.operation == "DELETE" {
                    write.delete.push(change.entity_key.clone());
                } else {
                    write.upsert.push(change.row.clone().unwrap_or(Value::Null));
                }
            }
            if !replace && write.delete.is_empty() && write.upsert.is_empty() {
                continue;
            }
            tx.write_released(&k.name, write).await?;
        }
        Ok(())
    }

    /// Reads a ref. With `expected` set it locks the ref's row and refuses a
    /// ref at another version, and with `write` set a sealed ref.
    async fn read_ref(
        &self,
        tx: &mut dyn Tx,
        id: &str,
        expected: Option<i64>,
        write: bool,
    ) -> Result<Ref, Error> {
        let r = match expected {
            Some(_) => tx.lock_ref(id).await?,
            None => tx.read_ref(id).await?,
        };
        if r.discarded {
            return Err(Error::NotFound);
        }
        if expected.is_some_and(|v| v != r.version) {
            return Err(Error::VersionConflict);
        }
        if write && r.sealed {
            return Err(Error::RefSealed);
        }
        Ok(r)
    }

    /// Reads a ref to write through at `version`: a live, unsealed change
    /// set. A primary line takes writes only from Merge.
    async fn read_draft(&self, tx: &mut dyn Tx, id: &str, version: i64) -> Result<Ref, Error> {
        let r = self.read_ref(tx, id, Some(version), true).await?;
        if r.parent.is_none() {
            return Err(Error::PrimaryMergeOnly);
        }
        Ok(r)
    }

    fn read_row(&self, kind: &KindRoles, row: &Value) -> Result<RowRoles, Error> {
        let column = |name: &str| row.get(name).unwrap_or(&Value::Null);
        let text = |name: &str| -> Result<String, Error> {
            column(name).as_str().map(str::to_owned).ok_or_else(|| {
                Error::Invalid(format!(
                    "{} row {name}: {} is not a string",
                    kind.name,
                    column(name)
                ))
            })
        };
        let version = column(&kind.version).as_i64().ok_or_else(|| {
            Error::Invalid(format!(
                "{} row {}: {} is not an integer",
                kind.name,
                kind.version,
                column(&kind.version)
            ))
        })?;
        let tombstone = match column(&kind.tombstone) {
            Value::Null => false,
            Value::Bool(b) => *b,
            other => {
                return Err(Error::Invalid(format!(
                    "{} row {}: {other} is not a boolean",
                    kind.name, kind.tombstone
                )))
            }
        };
        Ok(RowRoles {
            key: text(&kind.key)?,
            id: text(&kind.id)?,
            version,
            tombstone,
        })
    }

    /// The entity's row as of `commit`, for an entity's history: the image
    /// of the row version the commit's `patch` pins, among `images` by the
    /// first epoch step above the commit, row id and version, as the
    /// engine's epoch reads it. A `DELETE` has none, and neither has a row
    /// version history no longer holds. A commit from a newer epoch than the
    /// engine's is [`Error::SchemaEpoch`].
    fn entity_row(
        &self,
        kind: &str,
        commit: &Commit,
        patch: &Patch,
        images: &HashMap<(usize, String, i64), Value>,
    ) -> Result<Option<Value>, Error> {
        if patch.operation == "DELETE" {
            return Ok(None);
        }
        let step = self.step_above(commit.schema_epoch);
        let Some(image) = images.get(&(step, patch.entity_id.clone(), patch.entity_version)) else {
            return Ok(None);
        };
        if commit.schema_epoch > self.schema_epoch {
            return Err(Error::SchemaEpoch(format!(
                "commit {} has epoch {}, this graph {}",
                commit.id, commit.schema_epoch, self.schema_epoch
            )));
        }
        if step == self.steps.len() {
            return Ok(Some(image.clone()));
        }
        let tree = Tree::from([(kind.to_owned(), vec![image.clone()])]);
        let row = self
            .upgrade(tree, commit.schema_epoch)?
            .into_rows()
            .remove(kind)
            .and_then(|rows| rows.into_iter().next());
        Ok(Some(row.unwrap_or_else(|| image.clone())))
    }

    /// Maps each kind's rows by entity key.
    fn index(&self, tree: &Tree) -> Result<Index, Error> {
        let mut by_key = Index::new();
        for (name, rows) in tree {
            let kind = self.kind(name)?;
            let rows_by_key = by_key.entry(name.clone()).or_default();
            for row in rows {
                let r = self.read_row(kind, row)?;
                rows_by_key.insert(r.key, row.clone());
            }
        }
        Ok(by_key)
    }

    /// Reads every row a ref holds, tombstones included.
    async fn own_rows(&self, tx: &mut dyn Tx, ref_id: &str) -> Result<Tree, Error> {
        let mut tree = Tree::new();
        for k in self.kinds.iter() {
            let rows = tx.rows(&k.name, ref_id).await?;
            if !rows.is_empty() {
                tree.insert(k.name.clone(), rows);
            }
        }
        Ok(tree)
    }

    /// Reads the pin set of a commit's tree: it walks the commit's parents to
    /// the nearest snapshot, takes that snapshot's pins, and lays each nearer
    /// commit's patches over them, the nearest winning and a `DELETE`
    /// removing the entity. No commit is the empty set at distance 0.
    pub(crate) async fn resolve(
        &self,
        tx: &mut dyn Tx,
        commit: Option<&str>,
    ) -> Result<Resolved, Error> {
        let mut r = Resolved {
            pins: PinSet::new(),
            distance: 0,
            epoch: self.schema_epoch,
            oldest: self.schema_epoch,
        };
        let Some(commit) = commit else {
            return Ok(r);
        };
        let chain = tx.walk(commit, self.walk_ceiling).await?;
        let Some(last) = chain.last() else {
            return Err(Error::NotFound);
        };
        let mut epochs: HashMap<&str, i64> = HashMap::with_capacity(chain.len());
        for c in &chain {
            if c.schema_epoch > self.schema_epoch {
                return Err(Error::SchemaEpoch(format!(
                    "commit {} has epoch {}, this graph {}",
                    c.id, c.schema_epoch, self.schema_epoch
                )));
            }
            epochs.insert(&c.id, c.schema_epoch);
        }
        r.epoch = chain[0].schema_epoch;
        r.oldest = r.epoch;
        r.distance = chain.len();
        let mut patched = &chain[..];
        if last.snapshot {
            let entries = tx.snapshot(&last.id).await?;
            if !entries.is_empty() {
                r.oldest = r.oldest.min(last.schema_epoch);
            }
            for entry in entries {
                r.pins
                    .insert((entry.kind.clone(), entry.entity_key.clone()), entry);
            }
            r.distance = chain.len() - 1;
            patched = &chain[..chain.len() - 1];
        } else if last.parent.is_some() {
            return Err(Error::WalkCeiling(format!("{} commits", self.walk_ceiling)));
        }
        if patched.is_empty() {
            return Ok(r);
        }
        let depth: HashMap<&str, usize> = patched
            .iter()
            .enumerate()
            .map(|(i, c)| (c.id.as_str(), i))
            .collect();
        let ids: Vec<String> = patched.iter().map(|c| c.id.clone()).collect();
        let mut nearest: HashMap<Entity, Patch> = HashMap::new();
        for p in tx.patches(&ids).await? {
            let at = (p.kind.clone(), p.entity_key.clone());
            let closer = match nearest.get(&at) {
                None => true,
                Some(seen) => depth.get(p.commit.as_str()) < depth.get(seen.commit.as_str()),
            };
            if closer {
                nearest.insert(at, p);
            }
        }
        for p in nearest.values() {
            if p.operation != "DELETE" {
                if let Some(&epoch) = epochs.get(p.commit.as_str()) {
                    r.oldest = r.oldest.min(epoch);
                }
            }
        }
        apply(&mut r.pins, nearest.into_values());
        Ok(r)
    }

    /// Reads the history images of row versions of a kind that commits
    /// pinned with `step` the first above their epoch (see `step_above`): as
    /// the kind's rows when no step is, and else as history recorded them,
    /// each column by the class of the one the steps leave its value in.
    async fn read_images(
        &self,
        tx: &mut dyn Tx,
        step: usize,
        kind: &KindRoles,
        pins: &[Pin],
    ) -> Result<Vec<Value>, Error> {
        match self.steps.get(step) {
            None => tx.images(&kind.name, pins).await,
            Some(above) => {
                let columns = above.columns.get(&kind.name).unwrap_or(&kind.columns);
                tx.recorded_images(&kind.name, columns, pins).await
            }
        }
    }

    /// Reads the history image of every row version a pin set of a commit
    /// of `epoch` holds (see `read_images`).
    async fn images(&self, tx: &mut dyn Tx, pins: &PinSet, epoch: i64) -> Result<Tree, Error> {
        let mut by_kind: HashMap<&str, Vec<Pin>> = HashMap::new();
        for entry in pins.values() {
            by_kind.entry(&entry.kind).or_default().push(Pin {
                id: entry.entity_id.clone(),
                version: entry.entity_version,
            });
        }
        let mut tree = Tree::new();
        for k in self.kinds.iter() {
            let Some(want) = by_kind.get(k.name.as_str()) else {
                continue;
            };
            let images = self
                .read_images(tx, self.step_above(epoch), k, want)
                .await?;
            if images.len() != want.len() {
                return Err(Error::HistoryMissing(format!(
                    "history returned {} images for {} pinned {} rows",
                    images.len(),
                    want.len(),
                    k.name
                )));
            }
            if !images.is_empty() {
                tree.insert(k.name.clone(), images);
            }
        }
        Ok(tree)
    }

    /// Reads a commit's tree: the row versions its pin set holds, read from
    /// history, as the engine's epoch reads them. No commit is the empty
    /// tree.
    async fn materialize_tree(
        &self,
        tx: &mut dyn Tx,
        commit: Option<&str>,
        memo: &mut Materializations,
    ) -> Result<Arc<Materialized>, Error> {
        if let Some(cached) = commit.and_then(|id| memo.get(id)) {
            return Ok(Arc::clone(cached));
        }
        let (tree, resolved) = self.materialize_pins(tx, commit).await?;
        let materialized = Arc::new(Materialized { tree, resolved });
        if let Some(id) = commit {
            memo.insert(id.to_owned(), Arc::clone(&materialized));
        }
        Ok(materialized)
    }

    async fn materialize_pins(
        &self,
        tx: &mut dyn Tx,
        commit: Option<&str>,
    ) -> Result<(PreparedTree, Resolved), Error> {
        let r = self.resolve(tx, commit).await?;
        if self.transforms_between(r.oldest, r.epoch) {
            return Err(Error::SchemaEpoch(format!(
                "commit {}, of epoch {}, holds rows a commit of epoch {} pinned, with an epoch step between them",
                commit.unwrap_or_default(),
                r.epoch,
                r.oldest
            )));
        }
        let tree = self.upgrade(self.images(tx, &r.pins, r.epoch).await?, r.epoch)?;
        Ok((tree, r))
    }

    /// A tree of rows written at epoch `from`, as the engine's epoch reads
    /// them, through every epoch step between. The rows it takes are as
    /// history recorded them, so each is then read by its kind's columns: a
    /// renamed column has its new column's class, and a row the steps leave
    /// in another shape is [`Error::SchemaEpoch`].
    fn upgrade(&self, tree: Tree, from: i64) -> Result<PreparedTree, Error> {
        if !self.transforms_between(from, self.schema_epoch) {
            return Ok(tree.into());
        }
        let upgraded = self
            .core
            .upgrade(&self.epochs, from, self.schema_epoch, tree)?;
        let mut read = Tree::new();
        for (kind, rows) in upgraded.rows() {
            let rows = rows.iter().map(|row| {
                self.canonical_row(kind, row).map_err(|e| {
                    Error::SchemaEpoch(format!(
                        "the epoch steps above {from} leave a {kind} row epoch {} does not read: {e}",
                        self.schema_epoch
                    ))
                })
            });
            read.insert(kind.clone(), rows.collect::<Result<_, _>>()?);
        }
        // The core parsed the rows as the steps left them, which serves only
        // while reading them changed none.
        Ok(if read == *upgraded.rows() {
            upgraded
        } else {
            read.into()
        })
    }

    /// Whether rows a commit pinned, or a ref's own rows written since it,
    /// may read differently at the engine's epoch: the commit is from an
    /// older epoch with an epoch step between, or there is no commit, which
    /// bounds nothing, and the graph has an epoch step.
    async fn stale(&self, tx: &mut dyn Tx, commit: Option<&str>) -> Result<bool, Error> {
        if self.steps.is_empty() {
            return Ok(false);
        }
        let Some(commit) = commit else {
            return Ok(true);
        };
        let c = tx.read_commit(commit).await?;
        Ok(self.transforms_between(c.schema_epoch, self.schema_epoch))
    }

    /// Snapshots a commit that has no snapshot yet. It reports whether it
    /// wrote one: a commit whose tree is empty has no entries to write.
    pub(crate) async fn ensure_snapshot(
        &self,
        tx: &mut dyn Tx,
        commit: &str,
        has_snapshot: bool,
    ) -> Result<bool, Error> {
        if has_snapshot {
            return Ok(false);
        }
        let pins = self.resolve(tx, Some(commit)).await?.pins;
        if pins.is_empty() {
            return Ok(false);
        }
        let entries: Vec<SnapshotEntry> = pins.into_values().collect();
        tx.insert_snapshot(commit, &entries).await?;
        Ok(true)
    }

    /// The core's compose of the ref's base commit's tree (or the empty
    /// tree) and the ref's own rows. It returns the composed tree, the core's
    /// findings and the own rows.
    async fn compose_ref(
        &self,
        tx: &mut dyn Tx,
        r: &Ref,
        memo: &mut Materializations,
    ) -> Result<(PreparedTree, Vec<Finding>, Tree), Error> {
        let base = self.materialize_tree(tx, r.base.as_deref(), memo).await?;
        let own = PreparedTree::from(self.own_rows(tx, &r.id).await?);
        let (tree, findings) = self.core.compose(&base.tree, &own)?;
        Ok((tree, findings, own.into_rows()))
    }

    /// Holds the rows a save wrote to the core's rules for a row, as a
    /// compose of the ref would later: an order key that is not one is the
    /// core's `invalid_row` now, and the save writes nothing, rather than a
    /// row that makes every later compose, arrange and commit of the ref
    /// fail. An entity saved twice is checked as its last row.
    fn check_saved(&self, saved: &Tree) -> Result<(), Error> {
        if saved.is_empty() {
            return Ok(());
        }
        let tree: Tree = self
            .index(saved)?
            .into_iter()
            .map(|(kind, rows)| (kind, rows.into_values().collect()))
            .collect();
        self.order(&tree.into()).map(|_| ())
    }

    /// The tree in the core's order: rows by their order column, then by
    /// entity key. A materialized tree comes out of history in no order.
    fn order(&self, tree: &PreparedTree) -> Result<PreparedTree, Error> {
        let (tree, _) = self.core.compose(tree, &PreparedTree::default())?;
        Ok(tree)
    }

    fn tree_result(&self, tree: PreparedTree, findings: Vec<Finding>) -> Result<TreeResult, Error> {
        let content_hash = self.core.content_hash(&tree)?;
        Ok(TreeResult {
            tree: tree.into_rows(),
            content_hash,
            findings,
        })
    }

    /// Composes the ref, diffs it against its last commit (or its base) and
    /// writes a commit with a patch per changed entity. It returns the new
    /// commit, or [`Error::NothingToCommit`]. The caller moves the ref's head.
    ///
    /// Every row version a commit pins was written at its epoch, so its
    /// tree reads at its epoch (see `boundary`). `own_since` is the commit
    /// the ref's own rows were written since: its head, else its base, as
    /// they were before the operation that commits. `at` is the time the
    /// commit names, already checked, `None` for the storage's clock: the
    /// commit's time, and the time of the rows it writes at an epoch
    /// boundary. (`options`' own time is not read here: the caller checks
    /// it and passes what it found.)
    #[allow(clippy::too_many_arguments)]
    async fn write_commit(
        &self,
        tx: &mut dyn Tx,
        r: &Ref,
        options: &CommitOptions,
        actor: &str,
        own_since: Option<&str>,
        at: Option<&str>,
        memo: &mut Materializations,
    ) -> Result<Commit, Error> {
        let (composed, _, own) = self.compose_ref(tx, r, memo).await?;
        let findings = self.core.validate(&composed)?;
        if !findings.is_empty() {
            return Err(Error::InvalidTree(findings));
        }
        let parent = r.head.clone().or_else(|| r.base.clone());
        let materialized = self.materialize_tree(tx, parent.as_deref(), memo).await?;
        let previous = &materialized.tree;
        let prior = &materialized.resolved;
        let changes = self.core.diff(previous, &composed)?;
        if changes.is_empty() {
            return Err(Error::NothingToCommit);
        }
        let own_by_key = self.index(&own)?;
        let boundary = self
            .boundary(tx, r, &composed, parent.as_deref(), own_since, actor, at)
            .await?;
        let previous_by_key = self.index(previous.rows())?;
        let mut patches = Vec::with_capacity(changes.len());
        for change in &changes {
            let kind = self.kind(&change.kind)?;
            // An ADD or UPDATE pins the winning row, as written again at the
            // engine's epoch when the boundary wrote it. A DELETE pins the
            // ref's tombstone, or the entity's last committed row when a
            // removed parent took it with it.
            let mut pinned = change.row.as_ref();
            let entity = (change.kind.clone(), change.entity_key.clone());
            let rewritten;
            if let Some(row) = boundary.written.get(&entity) {
                pinned = Some(row);
            } else if change.operation != "DELETE"
                && boundary.base_stale
                && !own_by_key
                    .get(&change.kind)
                    .is_some_and(|rows| rows.contains_key(&change.entity_key))
            {
                // A row the ref does not hold reads through from the base,
                // of an older epoch: it is written onto the ref. (A row the
                // ref holds as a tombstone leaves the entity out of its
                // tree.)
                let row = change.row.clone().ok_or_else(|| {
                    Error::Invalid(format!(
                        "no {} row to pin for {}",
                        change.kind, change.entity_key
                    ))
                })?;
                rewritten = tx
                    .upsert_row(&change.kind, row_write(r, row, actor, at))
                    .await?;
                pinned = Some(&rewritten);
            }
            if change.operation == "DELETE" {
                pinned = previous_by_key
                    .get(&change.kind)
                    .and_then(|rows| rows.get(&change.entity_key));
                if let Some(own_row) = own_by_key
                    .get(&change.kind)
                    .and_then(|rows| rows.get(&change.entity_key))
                {
                    if self.read_row(kind, own_row).is_ok_and(|r| r.tombstone) {
                        pinned = Some(own_row);
                    }
                }
            }
            let pinned = pinned.ok_or_else(|| {
                Error::Invalid(format!(
                    "no {} row to pin for {}",
                    change.kind, change.entity_key
                ))
            })?;
            let row = self.read_row(kind, pinned)?;
            patches.push(Patch {
                commit: String::new(),
                kind: change.kind.clone(),
                entity_key: change.entity_key.clone(),
                entity_id: row.id,
                entity_version: row.version,
                operation: change.operation.clone(),
            });
        }
        let content_hash = self.core.content_hash(&composed)?;
        let sequence = if options.tag {
            Some(tx.next_sequence(&r.root).await?)
        } else {
            None
        };
        let mut written = tx
            .insert_commit(NewCommit {
                root: r.root.clone(),
                ref_id: r.id.clone(),
                parent,
                message: options.message.clone(),
                schema_epoch: self.schema_epoch,
                content_hash,
                sequence,
                actor: actor.to_owned(),
                // A commit that names no time names none to its adapter.
                created_at: at.map(str::to_owned),
            })
            .await?;
        tx.insert_patches(&written.id, &patches).await?;
        // A tagged commit is snapshotted, and so is one snapshot_every
        // commits past the nearest snapshot on its chain: its parent's pins
        // with its own patches laid over them. An epoch boundary is
        // snapshotted with the rows it wrote, so no later read walks past
        // it.
        if options.tag || boundary.full || prior.distance + 1 >= self.snapshot_every {
            let pins = if boundary.full {
                self.pins_of(&boundary.written)?
            } else {
                let mut pins = prior.pins.clone();
                apply(&mut pins, patches.into_iter());
                pins
            };
            if !pins.is_empty() {
                let entries: Vec<SnapshotEntry> = pins.into_values().collect();
                tx.insert_snapshot(&written.id, &entries).await?;
                written.snapshot = true;
            }
        }
        Ok(written)
    }

    /// What a commit writes so that every row version it pins was written at
    /// the engine's epoch.
    ///
    /// A commit's tree is read at its commit's epoch, so a commit pins only
    /// rows written at its epoch. The rows a commit pins are the ref's own
    /// rows and rows its tree reads through from its base or its last
    /// commit. When the ref's last commit (or its base, with none), or the
    /// commit its own rows were written since, is from an older epoch with
    /// an epoch step between, or there is none and the graph has a step,
    /// the commit is a full boundary: it writes every live entity of the
    /// ref's tree again onto the ref, as the engine's epoch reads it, pins
    /// those rows, and is snapshotted with them, so no read of it or a later
    /// commit walks past it to an older epoch. Otherwise, when only the
    /// ref's base is from such an epoch, each row the commit pins that reads
    /// through from the base is written onto the ref first. Each row is
    /// written at the time the commit names (`at`, `None` for the storage's
    /// clock).
    #[allow(clippy::too_many_arguments)]
    async fn boundary(
        &self,
        tx: &mut dyn Tx,
        r: &Ref,
        composed: &PreparedTree,
        parent: Option<&str>,
        own_since: Option<&str>,
        actor: &str,
        at: Option<&str>,
    ) -> Result<EpochBoundary, Error> {
        let mut boundary = EpochBoundary::default();
        if self.steps.is_empty() {
            return Ok(boundary);
        }
        boundary.full = self.stale(tx, parent).await?;
        if !boundary.full && own_since != parent {
            boundary.full = self.stale(tx, own_since).await?;
        }
        if !boundary.full {
            if r.base.is_some() {
                boundary.base_stale = self.stale(tx, r.base.as_deref()).await?;
            }
            return Ok(boundary);
        }
        // Each live entity's row, with every content column the descriptor
        // declares, as diff gives an added row.
        let mut changes = self.core.diff(&PreparedTree::default(), composed)?;
        for group in changes.chunk_by_mut(|a, b| a.kind == b.kind) {
            let mut writes = Vec::with_capacity(group.len());
            for change in group.iter_mut() {
                let row = change.row.take().ok_or_else(|| {
                    Error::Invalid(format!(
                        "no {} row to write for {}",
                        change.kind, change.entity_key
                    ))
                })?;
                writes.push(row_write(r, row, actor, at));
            }
            let stored = tx.upsert_rows(&group[0].kind, writes).await?;
            for (change, row) in group.iter().zip(stored) {
                boundary
                    .written
                    .insert((change.kind.clone(), change.entity_key.clone()), row);
            }
        }
        Ok(boundary)
    }

    /// The pin set of rows as stored, by entity.
    fn pins_of(&self, rows: &HashMap<Entity, Value>) -> Result<PinSet, Error> {
        let mut pins = PinSet::new();
        for ((kind, key), row) in rows {
            let r = self.read_row(self.kind(kind)?, row)?;
            pins.insert(
                (kind.clone(), key.clone()),
                SnapshotEntry {
                    kind: kind.clone(),
                    entity_key: key.clone(),
                    entity_id: r.id,
                    entity_version: r.version,
                },
            );
        }
        Ok(pins)
    }

    /// Commits the ref and moves its head, sealing it when asked. Nothing to
    /// commit is not an error when `allow_empty` is set: the ref's version
    /// still moves and the returned commit is `None`. `at` is the time the
    /// commit names, already checked, `None` for the storage's clock.
    #[allow(clippy::too_many_arguments)]
    async fn commit_and_move(
        &self,
        tx: &mut dyn Tx,
        r: &Ref,
        options: &CommitOptions,
        allow_empty: bool,
        seal: bool,
        actor: &str,
        at: Option<&str>,
        memo: &mut Materializations,
    ) -> Result<(Ref, Option<Commit>), Error> {
        let own_since = r.head.as_deref().or(r.base.as_deref());
        let written = match self
            .write_commit(tx, r, options, actor, own_since, at, memo)
            .await
        {
            Ok(commit) => Some(commit),
            Err(Error::NothingToCommit) if allow_empty => None,
            Err(error) => return Err(error),
        };
        let moved = tx
            .update_ref(RefUpdate {
                id: r.id.clone(),
                version: r.version,
                head: written.as_ref().map(|c| c.id.clone()),
                base: None,
                seal,
                actor: actor.to_owned(),
            })
            .await?;
        Ok((moved, written))
    }

    /// Merges `source`'s head into `target` against `source`'s base. With no
    /// conflicts it writes every entity the target does not already hold as
    /// the merge left it: the merged row, or the row that deletes the
    /// entity, each at the time the merge names (`at`, `None` for the
    /// storage's clock).
    #[allow(clippy::too_many_arguments)]
    async fn merge_in(
        &self,
        tx: &mut dyn Tx,
        source: &Ref,
        target: &Ref,
        resolutions: &[Resolution],
        actor: &str,
        at: Option<&str>,
        memo: &mut Materializations,
    ) -> Result<Vec<Conflict>, Error> {
        let base = self
            .materialize_tree(tx, source.base.as_deref(), memo)
            .await?;
        let theirs = match &source.head {
            None => Arc::clone(&base),
            Some(head) => self.materialize_tree(tx, Some(head), memo).await?,
        };
        let (ours, _, _) = self.compose_ref(tx, target, memo).await?;
        let result = self.core_merge(&base.tree, &ours, &theirs.tree, resolutions)?;
        if !result.conflicts.is_empty() {
            return Ok(result.conflicts);
        }
        let merged_by_key = self.index(result.merged.rows())?;
        let ours_by_key = self.index(ours.rows())?;
        for group in result.entities.chunk_by(|a, b| a.kind == b.kind) {
            let kind = &group[0].kind;
            let mut writes = Vec::new();
            for outcome in group {
                // A delete on both sides is ours, so a delete from another
                // side always deletes a live entity of ours.
                if outcome.side == "ours" {
                    continue;
                }
                if outcome.deleted {
                    writes.push(delete_write(
                        target,
                        &ours_by_key,
                        kind,
                        &outcome.entity_key,
                        actor,
                        at,
                    )?);
                    continue;
                }
                let Some(row) = merged_by_key
                    .get(kind)
                    .and_then(|rows| rows.get(&outcome.entity_key))
                else {
                    return Err(Error::Invalid(format!(
                        "the merge left no {} row for {}",
                        outcome.kind, outcome.entity_key
                    )));
                };
                writes.push(row_write(target, row.clone(), actor, at));
            }
            if !writes.is_empty() {
                tx.upsert_rows(kind, writes).await?;
            }
        }
        Ok(Vec::new())
    }

    /// The core's three-way merge of three trees, with the resolutions'
    /// entity keys in their canonical form.
    fn core_merge(
        &self,
        base: &PreparedTree,
        ours: &PreparedTree,
        theirs: &PreparedTree,
        resolutions: &[Resolution],
    ) -> Result<crate::core::MergeOutput, Error> {
        let resolutions = resolutions
            .iter()
            .map(|r| {
                Ok(Resolution {
                    entity_key: id("resolution entity key", &r.entity_key)?,
                    ..r.clone()
                })
            })
            .collect::<Result<Vec<_>, Error>>()?;
        self.core.merge(base, ours, theirs, resolutions)
    }

    /// Writes a ref's own rows so that, over the tree of its base (`base`),
    /// it composes to `want`. `current` is what the ref composes to now and
    /// `own` its rows. Each entity `want` holds differently from `base` gets
    /// the ref's row of it (a tombstone where `want` lacks it) unless the
    /// ref's row already gives it; every other row the ref holds is removed,
    /// so the entity reads through the base.
    #[allow(clippy::too_many_arguments)]
    async fn overlay(
        &self,
        tx: &mut dyn Tx,
        r: &Ref,
        base: &PreparedTree,
        want: &PreparedTree,
        current: &PreparedTree,
        own: &Tree,
        actor: &str,
    ) -> Result<(), Error> {
        let changes = self.core.diff(base, want)?;
        let moved = self.core.diff(current, want)?;
        let differs: HashSet<Entity> = moved.into_iter().map(|c| (c.kind, c.entity_key)).collect();
        let own_by_key = self.index(own)?;
        let base_by_key = self.index(base.rows())?;
        let mut kept: HashSet<Entity> = HashSet::with_capacity(changes.len());
        let mut needed = Vec::new();
        for change in changes {
            let at = (change.kind.clone(), change.entity_key.clone());
            kept.insert(at.clone());
            let kind = self.kind(&change.kind)?;
            let own_row = own_by_key
                .get(&change.kind)
                .and_then(|rows| rows.get(&change.entity_key));
            let tombstone = match own_row {
                Some(row) => self.read_row(kind, row)?.tombstone,
                None => false,
            };
            if change.operation == "DELETE" {
                if own_row.is_some() && tombstone {
                    continue;
                }
            } else if own_row.is_some() && !tombstone && !differs.contains(&at) {
                continue;
            }
            needed.push(change);
        }
        write_changes(tx, r, &base_by_key, needed, actor).await?;
        for k in self.kinds.iter() {
            let Some(rows) = own_by_key.get(&k.name) else {
                continue;
            };
            let mut keys: Vec<&String> = rows.keys().collect();
            keys.sort();
            for key in keys {
                if kept.contains(&(k.name.clone(), key.clone())) {
                    continue;
                }
                tx.remove_row(&k.name, &r.id, key, actor).await?;
            }
        }
        Ok(())
    }

    /// Writes the rows that make the ref compose to `tree`: each entity
    /// `tree` holds that the ref composes differently is written from `tree`,
    /// and each entity only the ref holds is deleted on it.
    async fn revert_rows(
        &self,
        tx: &mut dyn Tx,
        r: &Ref,
        tree: &PreparedTree,
        actor: &str,
        memo: &mut Materializations,
    ) -> Result<(), Error> {
        let (current, _, _) = self.compose_ref(tx, r, memo).await?;
        let changes = self.core.diff(&current, tree)?;
        let current_by_key = self.index(current.rows())?;
        write_changes(tx, r, &current_by_key, changes, actor).await
    }
}

/// A write at the stated time, or at the storage clock when none is given.
fn row_write(r: &Ref, row: Value, actor: &str, at: Option<&str>) -> RowWrite {
    RowWrite {
        ref_id: r.id.clone(),
        root: r.root.clone(),
        row,
        tombstone: false,
        actor: actor.to_owned(),
        at: at.map(str::to_owned),
    }
}

/// A tombstone copies the effective row so all required columns hold.
fn delete_write(
    r: &Ref,
    composed: &Index,
    kind: &str,
    key: &str,
    actor: &str,
    at: Option<&str>,
) -> Result<RowWrite, Error> {
    let Some(row) = composed.get(kind).and_then(|rows| rows.get(key)) else {
        return Err(Error::EntityNotFound(format!("{kind} {key}")));
    };
    Ok(RowWrite {
        tombstone: true,
        ..row_write(r, row.clone(), actor, at)
    })
}

/// Apply an overlay or revert in diff order. Only neighboring changes of
/// the same kind share a call, including tombstones among live writes.
async fn write_changes(
    tx: &mut dyn Tx,
    r: &Ref,
    base: &Index,
    mut changes: Vec<Change>,
    actor: &str,
) -> Result<(), Error> {
    for group in changes.chunk_by_mut(|a, b| a.kind == b.kind) {
        let mut writes = Vec::with_capacity(group.len());
        for change in group.iter_mut() {
            let write = if change.operation == "DELETE" {
                delete_write(r, base, &change.kind, &change.entity_key, actor, None)?
            } else {
                row_write(r, change.row.take().unwrap_or(Value::Null), actor, None)
            };
            writes.push(write);
        }
        tx.upsert_rows(&group[0].kind, writes).await?;
    }
    Ok(())
}

impl<'a> EngineOn<'a> {
    /// [`Engine::create_primary`], over the borrowed storage.
    pub async fn create_primary(self, actor: &str, root: &str, name: &str) -> Result<Ref, Error> {
        let actor = actor_id(actor)?;
        let root = id("root", root)?;
        let mut tx = self.storage.begin().await?;
        let result = tx
            .create_ref(NewRef {
                root,
                parent: None,
                base: None,
                name: name.to_owned(),
                actor,
            })
            .await;
        finish(tx, result).await
    }

    /// [`Engine::branch`], over the borrowed storage.
    pub async fn branch(self, actor: &str, from_ref: &str, name: &str) -> Result<Ref, Error> {
        self.branch_at(actor, from_ref, name, None).await
    }

    /// [`Engine::branch_at`], over the borrowed storage.
    pub async fn branch_at(
        self,
        actor: &str,
        from_ref: &str,
        name: &str,
        base: Option<&str>,
    ) -> Result<Ref, Error> {
        let actor = actor_id(actor)?;
        let from_ref = id("ref", from_ref)?;
        let at = base
            .filter(|base| !base.is_empty())
            .map(|base| id("commit", base))
            .transpose()?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let from = self
                .engine
                .read_ref(&mut *tx, &from_ref, None, false)
                .await?;
            let base = match at {
                None => from.head,
                Some(at) => {
                    let commit = tx.read_commit(&at).await?;
                    if commit.root != from.root {
                        return Err(Error::RootMismatch);
                    }
                    Some(commit.id)
                }
            };
            tx.create_ref(NewRef {
                root: from.root,
                parent: Some(from.id),
                base,
                name: name.to_owned(),
                actor,
            })
            .await
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::save`], over the borrowed storage.
    pub async fn save(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
        edits: &Edits,
    ) -> Result<SaveResult, Error> {
        self.save_with(actor, ref_id, version, edits, &SaveOptions::default())
            .await
    }

    /// [`Engine::save_with`], over the borrowed storage.
    pub async fn save_with(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
        edits: &Edits,
        options: &SaveOptions,
    ) -> Result<SaveResult, Error> {
        let actor = actor_id(actor)?;
        let ref_id = id("ref", ref_id)?;
        for name in edits.keys() {
            self.engine.kind(name)?;
        }
        let time = self
            .engine
            .import_time(options.at.as_deref(), &options.permissions)?;
        let mut tx = self.storage.begin().await?;
        let result = self
            .engine
            .save_in(
                &mut *tx,
                &actor,
                &ref_id,
                version,
                edits,
                time_of(time.as_ref()),
            )
            .await;
        finish(tx, result).await
    }

    /// [`Engine::arrange`], over the borrowed storage.
    pub async fn arrange(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
        kind: &str,
        parent: Option<&str>,
        keys: &[String],
    ) -> Result<SaveResult, Error> {
        let actor = actor_id(actor)?;
        let ref_id = id("ref", ref_id)?;
        self.engine.kind(kind)?;
        let parent = parent.map(|parent| id("parent", parent)).transpose()?;
        let keys = keys
            .iter()
            .map(|key| id("entity key", key))
            .collect::<Result<Vec<_>, Error>>()?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let r = self.engine.read_draft(tx, &ref_id, version).await?;
            let (composed, _, _) = self
                .engine
                .compose_ref(tx, &r, &mut Materializations::new())
                .await?;
            let arranged = self
                .engine
                .core
                .arrange(&composed, kind, parent.as_deref(), &keys)?;
            let mut saved = Tree::new();
            if !arranged.is_empty() {
                let writes = arranged
                    .into_iter()
                    .map(|row| row_write(&r, row, &actor, None))
                    .collect();
                saved.insert(kind.to_owned(), tx.upsert_rows(kind, writes).await?);
            }
            let ref_ = tx
                .update_ref(RefUpdate {
                    id: r.id.clone(),
                    version: r.version,
                    actor: actor.clone(),
                    ..RefUpdate::default()
                })
                .await?;
            Ok(SaveResult { ref_, saved })
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::commit`], over the borrowed storage.
    pub async fn commit(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
        options: &CommitOptions,
    ) -> Result<CommitResult, Error> {
        self.commit_ref(actor, ref_id, version, options, false, false)
            .await
    }

    /// [`Engine::seal`], over the borrowed storage.
    pub async fn seal(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
    ) -> Result<CommitResult, Error> {
        self.commit_ref(
            actor,
            ref_id,
            version,
            &CommitOptions::default(),
            true,
            true,
        )
        .await
    }

    /// [`Engine::merge`], over the borrowed storage.
    pub async fn merge(
        self,
        actor: &str,
        source: &str,
        target: &str,
        target_version: i64,
        resolutions: &[Resolution],
        options: &CommitOptions,
    ) -> Result<MergeResult, Error> {
        let actor = actor_id(actor)?;
        let source = id("source", source)?;
        let target = id("target", target)?;
        let time = self
            .engine
            .import_time(options.at.as_deref(), &options.permissions)?;
        let (time, at) = (time.as_ref(), time_of(time.as_ref()));
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let t = self
                .engine
                .read_ref(tx, &target, Some(target_version), true)
                .await?;
            let s = self.engine.read_ref(tx, &source, None, false).await?;
            if s.root != t.root {
                return Err(Error::RootMismatch);
            }
            if s.id == t.id {
                return Err(Error::MergeIntoItself);
            }
            let followed = t.head.as_deref().or(t.base.as_deref());
            self.engine
                .follows(tx, time, followed, "the commit it follows")
                .await?;
            self.engine
                .follows(tx, time, s.head.as_deref(), "the head of the ref it merges")
                .await?;
            let mut memo = Materializations::new();
            let conflicts = self
                .engine
                .merge_in(tx, &s, &t, resolutions, &actor, at, &mut memo)
                .await?;
            if !conflicts.is_empty() {
                return Ok(MergeResult {
                    ref_: t,
                    commit: None,
                    conflicts,
                });
            }
            let (ref_, commit) = self
                .engine
                .commit_and_move(tx, &t, options, true, false, &actor, at, &mut memo)
                .await?;
            Ok(MergeResult {
                ref_,
                commit,
                conflicts: Vec::new(),
            })
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::rebase`], over the borrowed storage.
    pub async fn rebase(
        self,
        actor: &str,
        draft: &str,
        version: i64,
        resolutions: &[Resolution],
    ) -> Result<MergeResult, Error> {
        let actor = actor_id(actor)?;
        let draft = id("draft", draft)?;
        let mut tx = self.storage.begin().await?;
        let result = self
            .engine
            .rebase_in(&mut *tx, &actor, &draft, version, resolutions)
            .await;
        finish(tx, result).await
    }

    /// [`Engine::revert`], over the borrowed storage.
    pub async fn revert(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
        to_commit: &str,
    ) -> Result<CommitResult, Error> {
        let actor = actor_id(actor)?;
        let ref_id = id("ref", ref_id)?;
        let to_commit = id("commit", to_commit)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let r = self.engine.read_draft(tx, &ref_id, version).await?;
            let commit = tx.read_commit(&to_commit).await?;
            if commit.root != r.root {
                return Err(Error::RootMismatch);
            }
            let mut memo = Materializations::new();
            let tree = self
                .engine
                .materialize_tree(tx, Some(&to_commit), &mut memo)
                .await?;
            self.engine
                .revert_rows(tx, &r, &tree.tree, &actor, &mut memo)
                .await?;
            let (ref_, commit) = self
                .engine
                .commit_and_move(
                    tx,
                    &r,
                    &CommitOptions::default(),
                    true,
                    false,
                    &actor,
                    None,
                    &mut memo,
                )
                .await?;
            Ok(CommitResult { ref_, commit })
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::release`], over the borrowed storage.
    pub async fn release(
        self,
        actor: &str,
        root: &str,
        commit: &str,
        version: i64,
    ) -> Result<Release, Error> {
        let actor = actor_id(actor)?;
        let root = id("root", root)?;
        let commit = id("commit", commit)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let c = tx.read_commit(&commit).await?;
            if c.root != root {
                return Err(Error::RootMismatch);
            }
            let Some(sequence) = c.sequence else {
                return Err(Error::NotTagged);
            };
            self.engine.ensure_snapshot(tx, &c.id, c.snapshot).await?;
            let before = self.engine.released_before(tx, &root).await?;
            let release = tx
                .write_release(ReleaseWrite {
                    root,
                    commit: c.id.clone(),
                    version,
                    actor,
                })
                .await?;
            self.engine
                .write_released(tx, before.as_deref(), &c, sequence)
                .await?;
            Ok(release)
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::released`], over the borrowed storage.
    pub async fn released(self, root: &str) -> Result<ReleasedResult, Error> {
        let root = id("root", root)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let release = tx.read_release(&root).await?;
            let tree = self
                .engine
                .materialize_tree(tx, Some(&release.commit), &mut Materializations::new())
                .await?;
            let tree = self.engine.order(&tree.tree)?;
            let tree = self.engine.tree_result(tree, Vec::new())?;
            Ok(ReleasedResult { release, tree })
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::materialize`], over the borrowed storage.
    pub async fn materialize(self, commit: &str) -> Result<TreeResult, Error> {
        let commit = id("commit", commit)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tree = self
                .engine
                .materialize_tree(&mut *tx, Some(&commit), &mut Materializations::new())
                .await?;
            let tree = self.engine.order(&tree.tree)?;
            self.engine.tree_result(tree, Vec::new())
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::compose`], over the borrowed storage.
    pub async fn compose(self, ref_id: &str) -> Result<TreeResult, Error> {
        let ref_id = id("ref", ref_id)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let r = self.engine.read_ref(tx, &ref_id, None, false).await?;
            let (tree, findings, _) = self
                .engine
                .compose_ref(tx, &r, &mut Materializations::new())
                .await?;
            self.engine.tree_result(tree, findings)
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::diff`], over the borrowed storage.
    pub async fn diff(self, from: &str, to: &str) -> Result<Vec<Change>, Error> {
        let from = id("commit", from)?;
        let to = id("commit", to)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let mut memo = Materializations::new();
            let from_tree = self
                .engine
                .materialize_tree(tx, Some(&from), &mut memo)
                .await?;
            let to_tree = self
                .engine
                .materialize_tree(tx, Some(&to), &mut memo)
                .await?;
            self.engine.core.diff(&from_tree.tree, &to_tree.tree)
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::history`], over the borrowed storage.
    pub async fn history(self, ref_id: &str) -> Result<Vec<Commit>, Error> {
        let ref_id = id("ref", ref_id)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let r = self.engine.read_ref(tx, &ref_id, None, false).await?;
            match &r.head {
                None => Ok(Vec::new()),
                Some(head) => tx.ref_commits(&r.id, head, self.engine.walk_ceiling).await,
            }
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::entity_history`], over the borrowed storage.
    pub async fn entity_history(
        self,
        root: &str,
        kind: &str,
        key: &str,
    ) -> Result<Vec<EntityChange>, Error> {
        let root = id("root", root)?;
        let roles = self.engine.kind(kind)?;
        let key = id("entity key", key)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            let mut changes = Vec::new();
            for line in tx.primary_refs(&root).await? {
                let Some(head) = &line.head else {
                    continue;
                };
                let commits = tx
                    .ref_commits(&line.id, head, self.engine.walk_ceiling)
                    .await?;
                let ids: Vec<String> = commits.iter().map(|c| c.id.clone()).collect();
                let patches = tx.entity_patches(&ids, kind, &key).await?;
                // The row versions the patches pin, read from history: each
                // is the entity's row in its commit's tree, read by that
                // commit's epoch, those with the same step first above them
                // together.
                let steps: HashMap<&str, usize> = commits
                    .iter()
                    .map(|c| (c.id.as_str(), self.engine.step_above(c.schema_epoch)))
                    .collect();
                let mut pins: BTreeMap<usize, Vec<Pin>> = BTreeMap::new();
                for p in patches.iter().filter(|p| p.operation != "DELETE") {
                    if let Some(&step) = steps.get(p.commit.as_str()) {
                        pins.entry(step).or_default().push(Pin {
                            id: p.entity_id.clone(),
                            version: p.entity_version,
                        });
                    }
                }
                let mut images = HashMap::new();
                for (step, pins) in pins {
                    for image in self.engine.read_images(tx, step, roles, &pins).await? {
                        let r = self.engine.read_row(roles, &image)?;
                        images.insert((step, r.id, r.version), image);
                    }
                }
                let mut by_commit: HashMap<String, Patch> =
                    patches.into_iter().map(|p| (p.commit.clone(), p)).collect();
                for commit in commits {
                    let Some(patch) = by_commit.remove(&commit.id) else {
                        continue;
                    };
                    let row = self.engine.entity_row(kind, &commit, &patch, &images)?;
                    changes.push(EntityChange {
                        commit,
                        operation: patch.operation,
                        row,
                    });
                }
            }
            Ok(changes)
        }
        .await;
        finish(tx, result).await
    }

    /// [`Engine::discard`], over the borrowed storage.
    pub async fn discard(self, actor: &str, ref_id: &str, version: i64) -> Result<(), Error> {
        let actor = actor_id(actor)?;
        let ref_id = id("ref", ref_id)?;
        let mut tx = self.storage.begin().await?;
        let result = async {
            let tx = &mut *tx;
            self.engine
                .read_ref(tx, &ref_id, Some(version), false)
                .await?;
            tx.discard_ref(&ref_id, version, &actor).await
        }
        .await;
        finish(tx, result).await
    }

    async fn commit_ref(
        self,
        actor: &str,
        ref_id: &str,
        version: i64,
        options: &CommitOptions,
        allow_empty: bool,
        seal: bool,
    ) -> Result<CommitResult, Error> {
        let actor = actor_id(actor)?;
        let ref_id = id("ref", ref_id)?;
        let time = self
            .engine
            .import_time(options.at.as_deref(), &options.permissions)?;
        let (time, at) = (time.as_ref(), time_of(time.as_ref()));
        let mut tx = self.storage.begin().await?;
        let result = async {
            let r = self.engine.read_draft(&mut *tx, &ref_id, version).await?;
            let followed = r.head.as_deref().or(r.base.as_deref());
            self.engine
                .follows(&mut *tx, time, followed, "the commit it follows")
                .await?;
            let (ref_, commit) = self
                .engine
                .commit_and_move(
                    &mut *tx,
                    &r,
                    options,
                    allow_empty,
                    seal,
                    &actor,
                    at,
                    &mut Materializations::new(),
                )
                .await?;
            Ok(CommitResult { ref_, commit })
        }
        .await;
        finish(tx, result).await
    }
}

/// Lays patches over a pin set: a `DELETE` removes its entity, and any other
/// patch pins its row version.
fn apply(pins: &mut PinSet, patches: impl Iterator<Item = Patch>) {
    for p in patches {
        let at = (p.kind.clone(), p.entity_key.clone());
        if p.operation == "DELETE" {
            pins.remove(&at);
            continue;
        }
        pins.insert(
            at,
            SnapshotEntry {
                kind: p.kind,
                entity_key: p.entity_key,
                entity_id: p.entity_id,
                entity_version: p.entity_version,
            },
        );
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use async_trait::async_trait;

    use super::*;
    use crate::storage::{Storage, Tx};

    struct NoStorage;

    #[async_trait]
    impl Storage for NoStorage {
        async fn begin(&self) -> Result<Box<dyn Tx + '_>, Error> {
            Err(Error::Invalid("no storage".to_owned()))
        }
    }

    /// The engine takes the fixture's descriptor, and the core refuses it as
    /// version 2 wrote it, without each kind's history.
    #[test]
    fn new_refuses_a_version_2_descriptor() {
        let path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../testdata/fixture/recipe.json"
        );
        let text = std::fs::read_to_string(path).expect("read the fixture");
        Engine::new(&text, Arc::new(NoStorage), Options::default()).expect("the fixture's engine");
        let mut descriptor: Value = serde_json::from_str(&text).expect("the fixture is JSON");
        descriptor["version"] = 2.into();
        for kind in descriptor["kinds"].as_array_mut().expect("kinds") {
            kind.as_object_mut().expect("a kind").remove("history");
        }
        let refused = Engine::new(
            &descriptor.to_string(),
            Arc::new(NoStorage),
            Options::default(),
        );
        match refused {
            Err(error) => assert_eq!(error.code(), Some("invalid_descriptor"), "{error}"),
            Ok(_) => panic!("a version 2 descriptor was accepted"),
        }
    }

    /// The fixture's engine over a storage that begins no transaction, so
    /// an operation that reaches its storage fails with "no storage".
    fn fixture_engine() -> Engine {
        let path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../testdata/fixture/recipe.json"
        );
        let text = std::fs::read_to_string(path).expect("read the fixture");
        Engine::new(&text, Arc::new(NoStorage), Options::default()).expect("the fixture's engine")
    }

    /// 2027-01-15T08:00:00Z, in microseconds since the Unix epoch.
    const NOW: i64 = 1_800_000_000_000_000;

    /// An engine whose import permission is `recipes.import` and whose
    /// clock reads [`NOW`].
    fn importer() -> Engine {
        fixture_engine()
            .with_import_permission("recipes.import")
            .with_clock(|| NOW)
    }

    fn held(permissions: &[&str]) -> Vec<String> {
        permissions.iter().map(|&name| name.to_owned()).collect()
    }

    /// The code a write's time is refused with, or the canonical dateTime
    /// it is taken as.
    fn taken(engine: &Engine, at: &str, permissions: &[&str]) -> Result<String, String> {
        match engine.import_time(Some(at), &held(permissions)) {
            Ok(Some(time)) => {
                assert_eq!(
                    canonical::date_time_micros(&time.at).expect("a canonical dateTime"),
                    time.micros,
                    "{at}: the time and its microseconds are one instant"
                );
                Ok(time.at)
            }
            Ok(None) => panic!("{at:?} names a time"),
            Err(error) => Err(error.code().unwrap_or_default().to_owned()),
        }
    }

    fn refused(code: &str) -> Result<String, String> {
        Err(code.to_owned())
    }

    #[test]
    fn the_two_errors_have_their_codes() {
        let forbidden = Error::ImportForbidden("recipes.import".to_owned());
        assert_eq!(forbidden.code(), Some("import_forbidden"));
        assert_eq!(
            forbidden.to_string(),
            "a write that names a time needs the import permission: recipes.import"
        );
        let invalid = Error::InvalidTime("x is after the engine's clock".to_owned());
        assert_eq!(invalid.code(), Some("invalid_time"));
        assert_eq!(
            invalid.to_string(),
            "the write's time is not valid: x is after the engine's clock"
        );
        assert!(!forbidden.is_not_found() && !invalid.is_not_found());
    }

    /// A granted permission covers the import permission when they are
    /// equal, or when the import permission is the granted one, a dot, and
    /// more.
    #[test]
    fn a_permission_covers_the_import_permission_when_it_is_equal_or_a_dotted_parent_of_it() {
        for (granted, required, want) in [
            ("recipes.import", "recipes.import", true),
            ("recipes", "recipes.import", true),
            ("recipes", "recipes.import.steps", true),
            ("recipes.import", "recipes.import.steps", true),
            ("recipesx", "recipes.import", false),
            ("recipe", "recipes.import", false),
            ("recipes.imp", "recipes.import", false),
            ("recipes.importx", "recipes.import", false),
            ("recipes.import.steps", "recipes.import", false),
            ("recipes.", "recipes.import", false),
            ("Recipes", "recipes.import", false),
            ("import", "recipes.import", false),
            ("", "recipes.import", false),
            // Equal names cover, the empty one too: so an engine with no
            // import permission is refused before the rule is asked.
            ("", "", true),
        ] {
            assert_eq!(
                covers(granted, required),
                want,
                "{granted:?} covers {required:?}"
            );
        }
        let engine = importer();
        for permissions in [
            &["recipes.import"][..],
            &["recipes"],
            &["kitchen", "recipes.import"],
            &["", "recipesx", "recipes"],
        ] {
            assert_eq!(
                taken(&engine, "2001-02-03T04:05:06Z", permissions),
                Ok("2001-02-03T04:05:06Z".to_owned()),
                "{permissions:?}"
            );
        }
        for permissions in [
            &[][..],
            &[""],
            &["kitchen"],
            &[
                "recipesx",
                "recipe",
                "recipes.imp",
                "recipes.importx",
                "recipes.import.steps",
                "recipes.",
                "",
            ],
        ] {
            // Forbidden whatever the time is, a malformed one included.
            for at in ["2001-02-03T04:05:06Z", "not a time", "2999-01-01T00:00:00Z"] {
                assert_eq!(
                    taken(&engine, at, permissions),
                    refused("import_forbidden"),
                    "{at} with {permissions:?}"
                );
            }
        }
    }

    /// An engine with no import permission takes no time, whatever
    /// permissions the write passes, the empty one included; and an empty
    /// import permission is none.
    #[test]
    fn an_engine_with_no_import_permission_takes_no_time() {
        let none = fixture_engine().with_clock(|| NOW);
        assert_eq!(none.import_permission(), None);
        let emptied = importer().with_import_permission("");
        assert_eq!(emptied.import_permission(), None);
        for engine in [&none, &emptied] {
            for permissions in [
                &[][..],
                &[""],
                &["recipes.import"],
                &["recipes.import", "recipes", "import", ""],
            ] {
                for at in ["2001-02-03T04:05:06Z", "not a time", "2999-01-01T00:00:00Z"] {
                    assert_eq!(
                        taken(engine, at, permissions),
                        refused("import_forbidden"),
                        "{at} with {permissions:?}"
                    );
                }
            }
        }
    }

    /// A write that names no time, absent or empty, names none: its
    /// permissions are not read, with or without an import permission.
    #[test]
    fn a_write_with_no_time_names_none_and_its_permissions_are_not_read() {
        for engine in [fixture_engine(), importer()] {
            for permissions in [&[][..], &["recipes.import"], &["kitchen", ""]] {
                for at in [None, Some("")] {
                    let time = engine
                        .import_time(at, &held(permissions))
                        .expect("no time is no error");
                    assert_eq!(time, None, "{at:?} with {permissions:?}");
                }
            }
        }
    }

    /// The time is read as the canonical dateTime rule reads one, with any
    /// offset, kept to the microsecond with finer digits dropped, and held
    /// as its canonical dateTime in UTC.
    #[test]
    fn a_time_is_read_with_an_offset_and_kept_to_the_microsecond() {
        let engine = importer();
        let permissions = &["recipes.import"];
        for (at, want) in [
            ("2001-02-03T04:05:06Z", "2001-02-03T04:05:06Z"),
            ("2001-02-03 04:05:06+00", "2001-02-03T04:05:06Z"),
            (
                "2002-03-04T07:06:07.123456+02:00",
                "2002-03-04T05:06:07.123456Z",
            ),
            ("2002-03-03T23:36:07.5-05:30", "2002-03-04T05:06:07.5Z"),
            (
                "2005-06-07T08:09:10.1234569Z",
                "2005-06-07T08:09:10.123456Z",
            ),
            (
                "2005-06-07T08:09:10.123456999Z",
                "2005-06-07T08:09:10.123456Z",
            ),
            ("2005-06-07T08:09:10.100000Z", "2005-06-07T08:09:10.1Z"),
            ("2005-06-07T08:09:10.0000009Z", "2005-06-07T08:09:10Z"),
            // Before the epoch too the dropped digits make the time no
            // later.
            (
                "1969-12-31T23:59:59.9999999Z",
                "1969-12-31T23:59:59.999999Z",
            ),
            ("1969-12-31T23:59:59.0000001Z", "1969-12-31T23:59:59Z"),
        ] {
            assert_eq!(taken(&engine, at, permissions), Ok(want.to_owned()), "{at}");
        }
        for at in [
            "not a time",
            "2003-04-05T06:07:08",
            "2003-04-05",
            "2003-04-05 06:07",
            "2003-02-30T06:07:08Z",
            "2003-04-05T24:00:00Z",
            "2003-04-05T06:07:08.1234567890Z",
            "2003-04-05T06:07:08+24:00",
            " 2003-04-05T06:07:08Z",
            "981173106",
        ] {
            assert_eq!(
                taken(&engine, at, permissions),
                refused("invalid_time"),
                "{at}"
            );
        }
    }

    /// A time more than 2^53 - 1 microseconds from the Unix epoch is
    /// refused, either side of it; the edges are taken.
    #[test]
    fn a_time_is_within_2_53_microseconds_of_the_epoch() {
        let engine = importer().with_clock(|| i64::MAX);
        let permissions = &["recipes.import"];
        for (at, want) in [
            (
                "1684-07-28T00:12:25.259009Z",
                Ok("1684-07-28T00:12:25.259009Z".to_owned()),
            ),
            ("1684-07-28T00:12:25.259008Z", refused("invalid_time")),
            ("1684-07-28T00:12:25.2590089Z", refused("invalid_time")),
            ("0001-01-01T00:00:00Z", refused("invalid_time")),
            (
                "2255-06-05T23:47:34.740991Z",
                Ok("2255-06-05T23:47:34.740991Z".to_owned()),
            ),
            // The digits past the microsecond are dropped first.
            (
                "2255-06-05T23:47:34.7409919Z",
                Ok("2255-06-05T23:47:34.740991Z".to_owned()),
            ),
            ("2255-06-05T23:47:34.740992Z", refused("invalid_time")),
            ("9999-12-31T23:59:59Z", refused("invalid_time")),
        ] {
            assert_eq!(taken(&engine, at, permissions), want, "{at}");
        }
        assert_eq!(
            canonical::date_time_micros("2255-06-05T23:47:34.740991Z").expect("the edge"),
            MAX_TIME_MICROS
        );
        assert_eq!(MAX_TIME_MICROS, crate::fixed::MAX_MICROS);
    }

    /// A time at the engine's clock is taken, and one a microsecond after
    /// it is refused; an engine with no clock of its own reads the system's.
    #[test]
    fn a_time_is_not_after_the_engines_clock() {
        let engine = importer();
        let permissions = &["recipes.import"];
        for (at, want) in [
            (
                "2027-01-15T08:00:00Z",
                Ok("2027-01-15T08:00:00Z".to_owned()),
            ),
            (
                "2027-01-15T07:59:59.999999Z",
                Ok("2027-01-15T07:59:59.999999Z".to_owned()),
            ),
            // Finer than the clock reads, and not after it once dropped.
            (
                "2027-01-15T08:00:00.0000009Z",
                Ok("2027-01-15T08:00:00Z".to_owned()),
            ),
            ("2027-01-15T08:00:00.000001Z", refused("invalid_time")),
            ("2027-01-15T10:00:00+01:00", refused("invalid_time")),
            ("2999-01-01T00:00:00Z", refused("invalid_time")),
        ] {
            assert_eq!(taken(&engine, at, permissions), want, "{at}");
        }
        let system = fixture_engine().with_import_permission("recipes.import");
        assert_eq!(
            taken(&system, "2001-02-03T04:05:06Z", permissions),
            Ok("2001-02-03T04:05:06Z".to_owned())
        );
        assert_eq!(
            taken(&system, "2255-01-01T00:00:00Z", permissions),
            refused("invalid_time")
        );
        let now = system_clock();
        assert!(
            (1_700_000_000_000_000..MAX_TIME_MICROS).contains(&now),
            "the system clock reads microseconds: {now}"
        );
    }

    /// The engine's copies keep its import permission and its clock.
    #[test]
    fn the_engines_copies_keep_its_import_permission_and_its_clock() {
        let engine = importer();
        let copies = [
            engine.clone(),
            engine.with_walk_ceiling(7),
            engine.with_storage(Arc::new(NoStorage)),
            engine
                .clone()
                .with_epochs("[]")
                .expect("an engine with no epoch steps"),
        ];
        for copy in &copies {
            assert_eq!(copy.import_permission(), Some("recipes.import"));
            assert_eq!(
                taken(copy, "2027-01-15T08:00:00Z", &["recipes"]),
                Ok("2027-01-15T08:00:00Z".to_owned())
            );
            assert_eq!(
                taken(copy, "2027-01-15T08:00:00.000001Z", &["recipes"]),
                refused("invalid_time")
            );
        }
        // And a copy with another permission leaves the engine's as it was.
        let other = engine.with_import_permission("kitchen.import");
        assert_eq!(other.import_permission(), Some("kitchen.import"));
        assert_eq!(engine.import_permission(), Some("recipes.import"));
    }

    /// What an operation over the storage that begins no transaction
    /// failed with: its code, or `storage` when it reached its storage.
    fn outcome<T>(result: Result<Result<T, Error>, Error>) -> String {
        match result.expect("the operation is ready at its first poll") {
            Ok(_) => "ok".to_owned(),
            Err(Error::Invalid(message)) if message == "no storage" => "storage".to_owned(),
            Err(error) => error
                .code()
                .map_or_else(|| error.to_string(), str::to_owned),
        }
    }

    /// The permission, the form, the range and the clock are held before
    /// the write's transaction begins, after its actor: a time refused on
    /// its own never reaches the storage, and a write with no actor is
    /// `no_actor` first. A write that names no time reaches its storage
    /// whatever permissions it passes, on an engine with an import
    /// permission or without.
    #[test]
    fn a_time_is_held_before_the_transaction_and_after_the_actor() {
        let edits = Edits::new();
        let commit = |at: Option<&str>, permissions: &[&str]| CommitOptions {
            at: at.map(str::to_owned),
            permissions: held(permissions),
            ..CommitOptions::default()
        };
        let save = |at: Option<&str>, permissions: &[&str]| SaveOptions {
            at: at.map(str::to_owned),
            permissions: held(permissions),
        };
        // Each write of `engine` by `actor`, at a time and with permissions.
        let writes = |engine: &Engine, actor: &str, at: Option<&str>, permissions: &[&str]| {
            [
                outcome(ready(engine.save_with(
                    actor,
                    "1",
                    1,
                    &edits,
                    &save(at, permissions),
                ))),
                outcome(ready(engine.commit(
                    actor,
                    "1",
                    1,
                    &commit(at, permissions),
                ))),
                outcome(ready(engine.merge(
                    actor,
                    "1",
                    "2",
                    1,
                    &[],
                    &commit(at, permissions),
                ))),
            ]
        };
        let all = |outcome: &str| [outcome.to_owned(), outcome.to_owned(), outcome.to_owned()];
        let (importer, plain) = (importer(), fixture_engine().with_clock(|| NOW));
        let at = Some("2001-02-03T04:05:06Z");
        for engine in [&importer, &plain] {
            // No time: the storage is reached, whatever the permissions.
            for permissions in [&[][..], &["recipes.import"], &["kitchen", ""]] {
                for none in [None, Some("")] {
                    assert_eq!(writes(engine, "Cook", none, permissions), all("storage"));
                }
            }
            // No actor is refused first, whatever the time.
            for time in [at, Some("not a time"), None] {
                assert_eq!(
                    writes(engine, "", time, &["recipes.import"]),
                    all("no_actor")
                );
            }
        }
        assert_eq!(
            writes(&importer, "Cook", at, &["recipes.import"]),
            all("storage")
        );
        assert_eq!(writes(&importer, "Cook", at, &[]), all("import_forbidden"));
        assert_eq!(
            writes(&importer, "Cook", Some("not a time"), &["kitchen"]),
            all("import_forbidden")
        );
        assert_eq!(
            writes(&importer, "Cook", Some("not a time"), &["recipes"]),
            all("invalid_time")
        );
        assert_eq!(
            writes(
                &importer,
                "Cook",
                Some("2027-01-15T08:00:00.000001Z"),
                &["recipes"]
            ),
            all("invalid_time")
        );
        assert_eq!(
            writes(&plain, "Cook", at, &["recipes.import", ""]),
            all("import_forbidden")
        );
        // The operations that take no options are a save with none.
        assert_eq!(
            outcome(ready(importer.save("Cook", "1", 1, &edits))),
            "storage"
        );
        assert_eq!(outcome(ready(importer.seal("Cook", "1", 1))), "storage");
    }
}
