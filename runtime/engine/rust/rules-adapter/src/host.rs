//! What a command runs with (D103): the core, the layout, the clock the
//! wrappers read a command's time from, the request ids they give it, and
//! the wake of a behavior worker's queues (D145, D151).

use std::sync::{Arc, OnceLock};
use std::time::{SystemTime, UNIX_EPOCH};

use serde_json::Value;
use superschematic_rules::formulas::FormulaRunner;
use superschematic_rules::{Caller, Core, Signal};

use crate::layout::Layout;

/// Active tenant scope for a behaviors host over a `@tenantScoped` schema (#923).
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum TenantScope {
    /// Scope every statement touching a tenant-scoped table to this tenant id.
    Tenant(String),
    /// System bypass without an active tenant: allows unscoped reads/updates/deletes,
    /// while inserts into tenant-scoped tables still fail closed.
    Bypass,
}

/// Callback returning extra SQL `WHERE` conditions and bound values (with
/// placeholders numbered from `offset + 1`) restricting a caller-scoped read
/// (`ReadRequest::Linked { as_caller: true }`, `ReadRequest::Row { as_caller:
/// true }`, a walk's, and for a rows filter `ReadRequest::RowsAsCaller`) of
/// `type_name` to rows the caller may read, or for a write filter may write
/// (by `@audience` and row access rules).
pub type ReadFilter<'a> =
    Box<dyn Fn(&str, usize) -> Result<(Vec<String>, Vec<Value>), String> + Send + Sync + 'a>;

/// What a command runs with: the core a server built with the behaviors
/// its project composes, the layout its generator wrote, the time a
/// command the wrappers build runs at, in epoch milliseconds, and its
/// request id, unique per command. A `Core` is `Send` and `Sync`, so one
/// core serves every task; a host borrows it and the layout, and costs
/// nothing to make per request.
pub struct Host<'a> {
    pub(crate) core: &'a Core,
    pub(crate) layout: &'a Layout,
    clock: Box<dyn Fn() -> i64 + Send + Sync + 'a>,
    requests: Box<dyn Fn() -> String + Send + Sync + 'a>,
    wake: Option<Wake<'a>>,
    signals: Option<Signals<'a>>,
    tenant: Option<TenantScope>,
    read_filter: Option<ReadFilter<'a>>,
    rows_filter: Option<ReadFilter<'a>>,
    write_filter: Option<ReadFilter<'a>>,
    formulas: Option<(&'a dyn FormulaRunner, Caller)>,
}

impl<'a> Host<'a> {
    /// A host on a core and a layout, its clock the system's in epoch
    /// milliseconds and its request ids random version 4 UUIDs' text. It
    /// settles formulas with the process's evaluator, when it has one
    /// ([`settle_formulas_with`]).
    pub fn new(core: &'a Core, layout: &'a Layout) -> Self {
        Host {
            core,
            layout,
            clock: Box::new(system_millis),
            requests: Box::new(|| uuid::Uuid::new_v4().to_string()),
            wake: None,
            signals: None,
            tenant: None,
            read_filter: None,
            rows_filter: None,
            write_filter: None,
            formulas: SETTLING
                .get()
                .map(|(runner, caller)| (&**runner, caller.clone())),
        }
    }

    /// The host with a clock of its own, in epoch milliseconds.
    pub fn with_clock(mut self, now: impl Fn() -> i64 + Send + Sync + 'a) -> Self {
        self.clock = Box::new(now);
        self
    }

    /// The host with request ids of its own, each unique per command.
    pub fn with_requests(mut self, request: impl Fn() -> String + Send + Sync + 'a) -> Self {
        self.requests = Box::new(request);
        self
    }

    /// The host with the wake of a behavior worker's queues (D145, D151):
    /// once a command's unit has applied, before the caller's transaction
    /// commits, the adapter calls `wake` with the `@queue` class of each
    /// queue the unit gave a message its worker should not wait for its
    /// next start to find, each once: the event queue of each event, the
    /// deadline queue of each deadline armed due within
    /// [`WAKE_HORIZON_MS`] of the command's time, and the change queue of
    /// each row it wrote, whose trigger writes the message. A server hands
    /// it the HTTP runtime's queue wake, which sends a queue's at most once
    /// in five seconds; `wake` returns at once and fails nothing. A host
    /// without one wakes nothing.
    pub fn with_wake(mut self, wake: impl Fn(&str) + Send + Sync + 'a) -> Self {
        self.wake = Some(Box::new(wake));
        self
    }

    /// The host with a hand for the signals a command's unit sent (D77's
    /// primitive 2): once the unit has applied, before the caller's
    /// transaction commits, the adapter calls `signals` with them, in the
    /// order the core gave them, as the Go adapter's `Host.Signals` and the
    /// TypeScript repositories' `onSignals` are called. The caller holds
    /// them, publishes them once its transaction commits and drops them
    /// when it rolls back (#1169); [`Layout::signal_row`](crate::Layout::signal_row)
    /// names the row each is about as a change notice does. A unit that
    /// sent none, or did not apply, calls nothing.
    pub fn with_signals(mut self, signals: impl Fn(&[Signal]) + Send + Sync + 'a) -> Self {
        self.signals = Some(Box::new(signals));
        self
    }

    /// The host with an evaluator that runs a Formulas field's source
    /// (#1314), `superschematic-formulas`' Evaluator say: a command that
    /// leaves a row with a stale formula of a type that gives one settles
    /// it in the command's own transaction, as `caller`, which a settle
    /// gives the permission the type's config names. Without one the row
    /// stays stale until a host with one, or its own code, settles it.
    pub fn with_formulas(mut self, runner: &'a dyn FormulaRunner, caller: Caller) -> Self {
        self.formulas = Some((runner, caller));
        self
    }

    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    pub(crate) fn formulas(&self) -> Option<(&'a dyn FormulaRunner, &Caller)> {
        self.formulas
            .as_ref()
            .map(|(runner, caller)| (*runner, caller))
    }

    /// Scopes every statement touching a table in `layout.tenant_tables` to
    /// `tenant_id` (#923).
    pub fn with_tenant(mut self, tenant_id: impl Into<String>) -> Self {
        self.tenant = Some(TenantScope::Tenant(tenant_id.into()));
        self
    }

    /// Activates system bypass for reads/updates/deletes on tenant-scoped
    /// tables without an active tenant (#923). Inserts still fail closed.
    pub fn with_tenant_bypass(mut self) -> Self {
        self.tenant = Some(TenantScope::Bypass);
        self
    }

    /// Sets the active tenant scope directly (or `None` to fail closed on any
    /// tenant-scoped table).
    pub fn with_tenant_scope(mut self, scope: Option<TenantScope>) -> Self {
        self.tenant = scope;
        self
    }

    /// Attaches a per-caller read filter restricting caller-scoped reads
    /// (`ReadRequest::Linked { as_caller: true }`, e.g., Rollups' read view;
    /// `ReadRequest::Row { as_caller: true }`, e.g., a Comments ref block's
    /// row) to rows the caller may read by the read table's `@audience` and
    /// row access rules.
    pub fn with_read_filter(
        mut self,
        filter: impl Fn(&str, usize) -> Result<(Vec<String>, Vec<Value>), String> + Send + Sync + 'a,
    ) -> Self {
        self.read_filter = Some(Box::new(filter));
        self
    }

    /// Attaches the filter of a read across a table as the command's caller
    /// (`ReadRequest::RowsAsCaller`, #1260): the rows Pool's pick chooses
    /// among. The generated repositories' keeps them to the caller they were
    /// opened for, as their read filter does, and with none to the caller
    /// the command runs as. A host without one keeps such a read by its read
    /// filter.
    pub fn with_rows_filter(
        mut self,
        filter: impl Fn(&str, usize) -> Result<(Vec<String>, Vec<Value>), String> + Send + Sync + 'a,
    ) -> Self {
        self.rows_filter = Some(Box::new(filter));
        self
    }

    /// Attaches a per-caller write filter beside the read filter (#1360): it
    /// keeps a read of the rows the caller may write (a walk's or a row's
    /// `write: true`) to those the read table's `@audience`, at the level a
    /// write needs, and row access rules let the caller write. A host with a
    /// read filter and none of these refuses such a read as internal.
    pub fn with_write_filter(
        mut self,
        filter: impl Fn(&str, usize) -> Result<(Vec<String>, Vec<Value>), String> + Send + Sync + 'a,
    ) -> Self {
        self.write_filter = Some(Box::new(filter));
        self
    }

    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    pub(crate) fn tenant_scope(&self) -> Option<&TenantScope> {
        self.tenant.as_ref()
    }

    /// The conditions that keep a read as the caller to the rows it may
    /// read, or with `write` to the ones it may write (#1360). A host that
    /// filters what is read and says nothing of what may be written refuses
    /// the second, rather than answer rows the caller may not write.
    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    pub(crate) fn caller_filter(
        &self,
        type_name: &str,
        offset: usize,
        write: bool,
    ) -> Result<(Vec<String>, Vec<Value>), String> {
        let filter = if write {
            &self.write_filter
        } else {
            &self.read_filter
        };
        match filter {
            Some(filter) => filter(type_name, offset),
            None if write && self.read_filter.is_some() => Err(format!(
                "a read of the rows of {type_name} its caller may write reached a host with a read filter and no write filter (#1360)"
            )),
            None => Ok((Vec::new(), Vec::new())),
        }
    }

    /// The conditions that keep a read across a table as the command's
    /// caller to the rows it may read (#1260): the rows filter's, or the
    /// read filter's of a host without one.
    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    pub(crate) fn rows_filter(
        &self,
        type_name: &str,
        offset: usize,
    ) -> Result<(Vec<String>, Vec<Value>), String> {
        match &self.rows_filter {
            Some(filter) => filter(type_name, offset),
            None => self.caller_filter(type_name, offset, false),
        }
    }

    /// Wakes the worker of `queue`, when the host has a wake: the run loop
    /// does, which a build with no store leaves out.
    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    pub(crate) fn wake(&self, queue: &str) {
        if let Some(wake) = &self.wake {
            wake(queue);
        }
    }

    /// Hands the signals a unit that applied sent to the host's hand for
    /// them, when it has one and they are some.
    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    pub(crate) fn signal(&self, sent: &[Signal]) {
        if let (Some(signals), false) = (&self.signals, sent.is_empty()) {
            signals(sent);
        }
    }

    /// The core it runs.
    pub fn core(&self) -> &'a Core {
        self.core
    }

    /// The layout it maps the core's names by.
    pub fn layout(&self) -> &'a Layout {
        self.layout
    }

    /// The time a command runs at, by the host's clock.
    pub fn now(&self) -> i64 {
        (self.clock)()
    }

    /// A new request id.
    pub fn request(&self) -> String {
        (self.requests)()
    }
}

/// The process's evaluator and who it settles as.
static SETTLING: OnceLock<(Arc<dyn FormulaRunner>, Caller)> = OnceLock::new();

/// Gives every host this process makes from now on an evaluator that runs
/// the source of a Formulas field (#1314), as [`Host::with_formulas`] gives
/// one: a generated server, job or worker calls it once, before it serves,
/// when a table of its database has such a field, so its repositories, its
/// behavior operations and its behavior workers all settle with it. The
/// first call holds: false for a later one, which changes nothing.
pub fn settle_formulas_with(runner: Arc<dyn FormulaRunner>, subject: &str) -> bool {
    let caller = Caller::new(subject, Vec::<String>::new());
    SETTLING.set((runner, caller)).is_ok()
}

impl std::fmt::Debug for Host<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Host")
            .field("core", self.core)
            .field("layout", &self.layout.types.keys().collect::<Vec<_>>())
            .finish_non_exhaustive()
    }
}

/// How far ahead of a command's time a deadline it arms wakes its worker
/// (D145): a worker in drain mode that found its queue idle waits for a
/// message due within this long, five minutes, and its tick finds one due
/// later. Go's adapter and the TypeScript runtime's HTTP wake look as far.
pub const WAKE_HORIZON_MS: i64 = 5 * 60 * 1000;

/// What [`Host::with_wake`] takes: the wake of a queue's worker, by the
/// queue's `@queue` class.
type Wake<'a> = Box<dyn Fn(&str) + Send + Sync + 'a>;

/// What [`Host::with_signals`] takes: the hand for a unit's signals.
type Signals<'a> = Box<dyn Fn(&[Signal]) + Send + Sync + 'a>;

/// The system's time in epoch milliseconds.
fn system_millis() -> i64 {
    match SystemTime::now().duration_since(UNIX_EPOCH) {
        Ok(since) => i64::try_from(since.as_millis()).unwrap_or(i64::MAX),
        Err(before) => -i64::try_from(before.duration().as_millis()).unwrap_or(i64::MAX),
    }
}
