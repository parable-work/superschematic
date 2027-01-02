//! Runtime mode (D117): the request handler of
//! `superschematic-rules-handler` over each type's own table, the table a
//! build writes for the class, in a SQLite file or a Postgres database, and
//! a publish that is a migration.
//!
//! A runtime environment cannot generate and compile code, so it reads
//! nothing from generated code. A publish takes the database's schema
//! documents whole, as `format --to=json` writes them, and the host:
//!
//! 1. reads the model the database recorded (D27's state table);
//! 2. asks the compiler for the plan from that model to the documents' model
//!    and for the layout document a handler serves the tables through
//!    (`superschematic migrate plan --request -`, with the `superschematic`
//!    binary on `PATH` or named by [`Binaries`]), or takes a plan made
//!    where the compiler is ([`Planned`]);
//! 3. refuses a plan whose `from` is not the recorded model, and one with a
//!    `destructive` or `data-dependent` hazard the publish does not allow,
//!    with each hazard's id; and asks the core's publish check of each
//!    type the database holds, so a change of a behavior's config that its
//!    `config_change` rule refuses is refused, for a plan with steps and
//!    for one with none (#1320), a type the plan renames as the type whose
//!    table it keeps;
//! 4. has the environment's runner apply the plan, expand and contract back
//!    to back: the Rust runner, `superschematic-migrate`'s crate, on a
//!    connection of its own to a SQLite file, the Go runner's binary,
//!    `superschematic-migrate apply --plan -`, beside a Postgres database,
//!    or a job on another machine ([`runner`], [`JobRunner`]);
//! 5. has the runner record the documents and the layout next to the
//!    model, in `superschematic_runtime`, beside its two state tables, in
//!    the transaction that finishes the plan.
//!
//! Every request reads the model the database is at in its transaction,
//! and reads the record again when that hash has moved, so every server of
//! the environment follows a publish with no restart. A plan in progress
//! serves no request. [`Runtime::plan`] answers a publish's plan, its steps
//! and each step's hazards, without applying it: the plan as a route and a
//! tool ([`Runtime::answer`], [`tools`]), which also tries the documents'
//! formulas on a few rows when asked to ([`Runtime::plan_sampled_in`],
//! #1320). A list's page, a unique key's holders and the rows a delete
//! reaches are queries of the type's table, and a soft-deletable table
//! serves its live rows alone. The index of a `@searchable` table, the
//! references of a row and its files are served by the generated ORM's own
//! statements (#1325), the files in the bucket the host passes in
//! ([`Runtime::with_bucket`]).
//!
//! A database may hold a service a build made and deploys beside the
//! published one (#1325), and the published types may point at its types,
//! by a relation, an inherited audience or a reference, on a host given its
//! documents ([`Runtime::with_beside`]). The runtime reads those rows, each
//! held to its own type's `@audience`, and writes none; a request is of
//! such a type only to read what published rows reference a row of it. The
//! build's deploy goes on beside the server: a request reads the model it
//! recorded too, a plan of its in progress stops none, and a column it took
//! is no field any more.
//!
//! A host with tables of its own in the database asks for a request inside
//! a transaction it opened, so its row and a published type's stand
//! together or not at all ([`Runtime::request_within`],
//! [`HostTransaction`]).
//!
//! Development mode's General documents publish as the tables `format
//! --to=ts` writes them as, of the DB service a publish names
//! (`Publish::service`). [`Runtime::publish_from`] moves a development
//! store to an empty runtime database, its rows replayed as creates
//! through each type's rules, and [`development_documents`] reads the
//! schemas a store's types are live at.
//!
//! ```no_run
//! use serde_json::json;
//! use superschematic_rules::Caller;
//! use superschematic_rules_runtime::{Publish, Runtime};
//!
//! let mut runtime = Runtime::open("shop.db")?;
//! let documents = vec![json!({"name": "shop-db", "kind": "DB", "types": {"Order": {
//!     "name": "Order", "role": "DBTable",
//!     "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}]}}})];
//! runtime.publish(&Publish::of(documents))?;
//! let me = Caller::new("alice", Vec::<String>::new());
//! let order = runtime.answer(&me, &json!({"kind": "create", "type": "Order", "data": {"title": "Desk"}}))?;
//! # Ok::<(), superschematic_rules::Refusal>(())
//! ```

mod attachments;
mod background;
mod beside;
mod conn;
mod db;
mod events;
mod features;
pub mod http;
pub use superschematic_rules_handler::hub;
mod orm;
mod query;
mod queues;
mod recalculate;
mod record;
mod references;
mod replay;
mod requests;
pub mod runner;
mod samples;
mod search;
#[cfg(feature = "server")]
pub mod server;
mod sources;
mod store;
pub mod values;
mod within;

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Instant, SystemTime, UNIX_EPOCH};

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_rules::formulas::FormulaRunner;
use superschematic_rules::{Caller, Code, Core, Refusal};
use superschematic_rules_adapter::Layout;
use superschematic_rules_handler::access::{is_valid_namespace, DEFAULT_NAMESPACE};
use superschematic_rules_handler::{
    run_due, Declarations, Handler, HostSignal, InvocationPolicy, Policy, RanDue, Reading, Request,
    Store,
};

use crate::background::Pass;
use crate::bucket::Bucket;
use crate::conn::{run_binary, Conn, SqliteConn};
use crate::db::Db;
use crate::features::Features;
pub use crate::http::Served;
use crate::recalculate::Recalculations;
pub use crate::record::{type_document, Record, RECORD_TABLE};
pub use crate::replay::{development_documents, preview_replay};
pub use crate::runner::{
    Applied, Applying, Directory, Execution, JobDatabase, JobRunner, JobStore, Launch, PlanRunner,
    ProcessLaunch, Started,
};
pub use crate::samples::MAX_SAMPLE;
pub use crate::store::RuntimeStore;
pub use crate::values::Dialect;
pub use crate::within::{After, HostTransaction, Within};
/// QuickJS in a WebAssembly sandbox, whose Evaluator is a FormulaRunner
/// ([`Runtime::with_formulas`]).
#[cfg(feature = "formulas")]
pub use superschematic_formulas as formulas;
/// The bucket a host passes in ([`Runtime::with_bucket`]), and the
/// providers it opens one on.
pub use superschematic_http_runtime::bucket;
pub use superschematic_rules_handler::access::Policy as AccessPolicy;
#[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
pub use superschematic_rules_handler::JitCache;

/// The hazard classes a publish refuses unless it allows each hazard by
/// its id (D117): what deletes data and what fails on the rows a table
/// holds.
pub const REFUSED_CLASSES: [&str; 2] = ["destructive", "data-dependent"];

/// The version of the plan request the planner reads
/// (`migrateplan.RequestVersion`).
const REQUEST_VERSION: i64 = 1;

/// The binaries a runtime environment carries: the compiler, whose planner
/// a publish runs, and the Go runner, which applies a Postgres plan. A
/// SQLite plan is applied in process.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Binaries {
    pub superschematic: PathBuf,
    pub migrate: PathBuf,
}

impl Default for Binaries {
    /// `$SUPERSCHEMATIC_BIN` and `$SUPERSCHEMATIC_MIGRATE_BIN`, else
    /// `superschematic` and `superschematic-migrate` on `PATH`.
    fn default() -> Self {
        let from_env = |name: &str, default: &str| {
            std::env::var_os(name)
                .filter(|value| !value.is_empty())
                .map_or_else(|| PathBuf::from(default), PathBuf::from)
        };
        Binaries {
            superschematic: from_env("SUPERSCHEMATIC_BIN", "superschematic"),
            migrate: from_env("SUPERSCHEMATIC_MIGRATE_BIN", "superschematic-migrate"),
        }
    }
}

/// A plan made where the compiler is, sent with the schemas (D117): on a
/// platform that cannot spawn the compiler, a CLI or the platform's own
/// service plans, and the runner holds the plan to the database it meets.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Planned {
    /// The plan document, as `migrate plan --request` answers it.
    pub plan: Value,
    /// The layout document the same answer holds.
    pub layout: Value,
}

/// A publish, or the request for its plan: the database's schema documents
/// whole, each as `format --to=json` writes it, the DB service development
/// mode's General documents publish as, the renames it means (as
/// `--rename` takes them), the ids of the hazards it allows (as `--allow`
/// takes them), and a plan made elsewhere, if it carries one.
///
/// General documents, each an instance type and its behaviors, publish as
/// the tables `format --to=ts` writes them as (D117): `service` names
/// their DB service, and with none it is the name they share.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Publish {
    pub documents: Vec<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub service: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub renames: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub allow: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub planned: Option<Planned>,
}

impl Publish {
    /// A publish of documents, with no rename and no hazard allowed.
    pub fn of(documents: Vec<Value>) -> Self {
        Publish {
            documents,
            ..Publish::default()
        }
    }

    /// The publish of General documents as the tables of a DB service.
    pub fn service(mut self, service: impl Into<String>) -> Self {
        self.service = Some(service.into());
        self
    }

    /// The publish with a rename it means.
    pub fn rename(mut self, rename: impl Into<String>) -> Self {
        self.renames.push(rename.into());
        self
    }

    /// The publish with a hazard it allows.
    pub fn allow(mut self, hazard: impl Into<String>) -> Self {
        self.allow.push(hazard.into());
        self
    }
}

/// When the host runs its queues: after each request, as a worker that
/// claims a message the moment it is written would, or only when asked.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub enum Drain {
    #[default]
    AfterEachRequest,
    WhenAsked,
}

/// How many rounds of the features' steps run after a request: a request
/// waits for its own work and not for a long backfill's.
const AFTER_REQUEST: usize = 5;

/// Only a request that followed the current publish on this store can
/// reuse that snapshot for its immediate drain. Hosts and explicit workers
/// may run later, or on a different connection.
#[derive(Clone, Copy, PartialEq, Eq)]
enum DrainFrom {
    CurrentRequest,
    DetachedRequest,
    Worker,
}

/// A plan, read and checked, with what a publish of it refuses.
struct Checked {
    service: String,
    document: Vec<u8>,
    plan: superschematic_migrate::Plan,
    summary: Value,
    layout: Layout,
    refused: Vec<Value>,
    recorded: Option<Record>,
    /// What the publish makes stale, each entry of the summary's `stale` in
    /// its order.
    stale: Vec<record::StaleRows>,
}

impl Checked {
    /// What a publish of the plan records.
    fn record(&self, publish: &Publish) -> Record {
        Record {
            service: self.service.clone(),
            model_hash: self.plan.to.clone(),
            versions: record::versions_after(
                self.recorded.as_ref(),
                &publish.documents,
                &self.layout,
            ),
            documents: publish.documents.clone(),
            layout: self.layout.clone(),
        }
    }
}

/// The runtime host: the handler over a runtime store in one process, with
/// the core, the behaviors' declarations, the binaries a publish runs, the
/// runner that applies its plans (in process unless a [`PlanRunner`] is
/// given), a clock and the caller its runner runs the queues as.
pub struct Runtime {
    core: Arc<Core>,
    declarations: Arc<Declarations>,
    primary_namespace: String,
    #[cfg(feature = "server")]
    store: server::Primary,
    #[cfg(not(feature = "server"))]
    store: RuntimeStore,
    namespaces: BTreeMap<String, RuntimeStore>,
    namespace_dir: Option<PathBuf>,
    /// Defaults for a new namespace, available even when the primary
    /// connection is busy serving another request.
    dialect: Dialect,
    sqlite_path: Option<PathBuf>,
    bucket: Option<Arc<dyn Bucket>>,
    #[cfg(feature = "server")]
    dispatch: server::Dispatch,
    binaries: Binaries,
    plans: Option<Arc<Mutex<dyn PlanRunner>>>,
    clock: Arc<dyn Fn() -> i64 + Send + Sync>,
    runner: Caller,
    drain: Drain,
    policy: Policy,
    formulas: Option<Arc<dyn FormulaRunner>>,
    /// The compiled service the published types may point at.
    beside: Option<Arc<beside::Compiled>>,
    /// The types a publish left to compute again, each namespace's in turn.
    recalculations: Recalculations,
    hub: hub::SharedHub,
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    jit: Option<Arc<JitCache>>,
}

/// The system's time in epoch milliseconds.
fn system_millis() -> i64 {
    match SystemTime::now().duration_since(UNIX_EPOCH) {
        Ok(since) => i64::try_from(since.as_millis()).unwrap_or(i64::MAX),
        Err(before) => -i64::try_from(before.duration().as_millis()).unwrap_or(i64::MAX),
    }
}

impl Runtime {
    /// The host over a SQLite file, running the behaviors ported onto the
    /// core.
    pub fn open(path: impl AsRef<Path>) -> Result<Self, Refusal> {
        let conn = Conn::Sqlite(SqliteConn::open(path.as_ref())?);
        Self::over(conn)
    }

    /// Opens a multi-namespace SQLite runtime whose namespaces live as
    /// `<dir>/<namespace>.db` (with `default` at `<dir>/default.db`).
    pub fn open_dir(dir: impl AsRef<Path>) -> Result<Self, Refusal> {
        let dir = dir.as_ref();
        std::fs::create_dir_all(dir).map_err(|error| {
            values::internal(format!(
                "could not create runtime directory {}: {error}",
                dir.display()
            ))
        })?;
        let mut runtime = Self::open(dir.join(format!("{DEFAULT_NAMESPACE}.db")))?;
        runtime.namespace_dir = Some(dir.to_owned());
        Ok(runtime)
    }

    /// The host over the Postgres database a URL names, whose publish runs
    /// the Go runner with the same URL.
    #[cfg(feature = "postgres")]
    pub fn postgres(url: &str) -> Result<Self, Refusal> {
        let conn = Conn::Postgres(conn::PgConn::open(url)?);
        Self::over(conn)
    }

    fn over(conn: Conn) -> Result<Self, Refusal> {
        let core = Arc::new(superschematic_rules_behaviors::core());
        let declarations = Arc::new(Declarations::ported());
        let store = RuntimeStore::new(conn, core.clone(), declarations.clone())?;
        Ok(Runtime {
            core,
            declarations,
            primary_namespace: DEFAULT_NAMESPACE.to_owned(),
            dialect: store.dialect(),
            sqlite_path: Self::sqlite_path(&store),
            bucket: None,
            #[cfg(feature = "server")]
            dispatch: server::Dispatch::default(),
            #[cfg(feature = "server")]
            store: server::Primary::new(store),
            #[cfg(not(feature = "server"))]
            store,
            namespaces: BTreeMap::new(),
            namespace_dir: None,
            binaries: Binaries::default(),
            plans: None,
            clock: Arc::new(system_millis),
            runner: superschematic_rules_handler::access::system_caller(),
            drain: Drain::default(),
            policy: Policy::default(),
            formulas: None,
            beside: None,
            recalculations: Recalculations::default(),
            hub: hub::SharedHub::default(),
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: None,
        })
    }

    /// Scopes the primary database of this runtime to `namespace` (default:
    /// `"default"`).
    pub fn with_namespace(mut self, namespace: impl Into<String>) -> Result<Self, Refusal> {
        let namespace = namespace.into();
        if !is_valid_namespace(&namespace) {
            return Err(Refusal::invalid_argument(format!(
                "Invalid namespace {namespace:?}: must be 1..=128 ASCII letters, digits, '-', '_', or '.' without '..'"
            )));
        }
        self.store.set_namespace(&namespace);
        self.primary_namespace = namespace;
        Ok(self)
    }

    /// The primary namespace served directly by this runtime's root store.
    pub fn namespace(&self) -> &str {
        &self.primary_namespace
    }

    /// Mounts an isolated SQLite database file for `namespace`.
    pub fn mount_sqlite(
        &mut self,
        namespace: impl Into<String>,
        path: impl AsRef<Path>,
    ) -> Result<&mut Self, Refusal> {
        let namespace = namespace.into();
        if !is_valid_namespace(&namespace) {
            return Err(Refusal::invalid_argument(format!(
                "Invalid namespace {namespace:?}: must be 1..=128 ASCII letters, digits, '-', '_', or '.' without '..'"
            )));
        }
        let conn = Conn::Sqlite(SqliteConn::open(path.as_ref())?);
        self.mount_conn(namespace, conn)?;
        Ok(self)
    }

    /// Mounts an isolated Postgres database for `namespace`.
    #[cfg(feature = "postgres")]
    pub fn mount_postgres(
        &mut self,
        namespace: impl Into<String>,
        url: &str,
    ) -> Result<&mut Self, Refusal> {
        let namespace = namespace.into();
        if !is_valid_namespace(&namespace) {
            return Err(Refusal::invalid_argument(format!(
                "Invalid namespace {namespace:?}: must be 1..=128 ASCII letters, digits, '-', '_', or '.' without '..'"
            )));
        }
        let conn = Conn::Postgres(conn::PgConn::open(url)?);
        self.mount_conn(namespace, conn)?;
        Ok(self)
    }

    fn mount_conn(&mut self, namespace: String, conn: Conn) -> Result<(), Refusal> {
        #[cfg(feature = "server")]
        self.dispatch.check(&namespace)?;
        let mut store = RuntimeStore::new(conn, self.core.clone(), self.declarations.clone())?;
        store.set_namespace(&namespace);
        store.evaluates = self.formulas.is_some();
        store.bucket.clone_from(&self.bucket);
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        if let Some(jit) = &self.jit {
            store.attach_jit(Arc::clone(jit));
        }
        if namespace == self.primary_namespace {
            self.dialect = store.dialect();
            self.sqlite_path = Self::sqlite_path(&store);
            *self.store() = store;
        } else {
            self.namespaces.insert(namespace, store);
        }
        Ok(())
    }

    pub(crate) fn effective_namespace<'a>(&'a self, namespace: &'a str) -> &'a str {
        if namespace.is_empty() {
            &self.primary_namespace
        } else {
            namespace
        }
    }

    fn sqlite_path(store: &RuntimeStore) -> Option<PathBuf> {
        match &store.db {
            Conn::Sqlite(conn) if conn.path() != Path::new(":memory:") => {
                Some(conn.path().to_owned())
            }
            _ => None,
        }
    }

    fn namespace_db_path(&self, namespace: &str) -> Option<PathBuf> {
        if let Some(dir) = &self.namespace_dir {
            return Some(dir.join(format!("{namespace}.db")));
        }
        self.sqlite_path.as_ref().map(|path| {
            PathBuf::from(format!("{}.namespaces", path.display())).join(format!("{namespace}.db"))
        })
    }

    pub(crate) fn store_for_ref(&self, namespace: &str) -> Option<&RuntimeStore> {
        let ns = self.effective_namespace(namespace);
        #[cfg(feature = "server")]
        self.dispatch.check(ns).ok()?;
        if ns == self.primary_namespace {
            Some(&self.store)
        } else {
            self.namespaces.get(ns)
        }
    }

    pub(crate) fn store_for_mut(
        &mut self,
        namespace: &str,
        create: bool,
    ) -> Result<Option<&mut RuntimeStore>, Refusal> {
        let ns = self.effective_namespace(namespace).to_owned();
        if !is_valid_namespace(&ns) {
            return Err(Refusal::invalid_argument(format!(
                "Invalid namespace {ns:?}: must be 1..=128 ASCII letters, digits, '-', '_', or '.' without '..'"
            )));
        }
        #[cfg(feature = "server")]
        self.dispatch.check(&ns)?;
        if ns == self.primary_namespace {
            return Ok(Some(&mut self.store));
        }
        if self.namespaces.contains_key(&ns) {
            return Ok(self.namespaces.get_mut(&ns));
        }
        if let Some(path) = self.namespace_db_path(&ns) {
            if !create && !path.exists() {
                return Ok(None);
            }
            if create {
                if let Some(parent) = path.parent() {
                    std::fs::create_dir_all(parent).map_err(|error| {
                        values::internal(format!(
                            "could not create namespace directory {}: {error}",
                            parent.display()
                        ))
                    })?;
                }
            }
            let conn = Conn::Sqlite(SqliteConn::open(&path)?);
            self.mount_conn(ns.clone(), conn)?;
            return Ok(self.namespaces.get_mut(&ns));
        }
        if self.dialect == Dialect::Sqlite {
            if !create {
                return Ok(None);
            }
            let conn = Conn::Sqlite(SqliteConn::open(Path::new(":memory:"))?);
            self.mount_conn(ns.clone(), conn)?;
            return Ok(self.namespaces.get_mut(&ns));
        }
        if !create {
            return Ok(None);
        }
        Err(Refusal::invalid_argument(format!(
            "namespace {ns} has no mounted database on this runtime: mount it before publishing"
        )))
    }

    /// The host whose core and declarations run the declarative behaviors
    /// (D103's step 5) of declaration files, each whole, after the core's
    /// own: a project whose compiler registers them, so its publish plans
    /// their columns and sub-tables, serves them through the core here. A
    /// file the vocabulary does not read, one that names a behavior the
    /// core implements, and two files of one name that differ are refused
    /// as `invalid_argument`.
    pub fn declaring(mut self, declarations: &[Value]) -> Result<Self, Refusal> {
        let refused = |reason: String| Refusal::invalid_argument(format!("declarations: {reason}"));
        let core = Arc::new(
            superschematic_rules_behaviors::core_declaring(declarations).map_err(refused)?,
        );
        let declared = Arc::new(
            Declarations::ported_with(declarations)
                .and_then(|declared| {
                    declared.with_invocation_policy(self.declarations.invocation_policy().clone())
                })
                .map_err(refused)?,
        );
        self.store.core = core.clone();
        self.store.declarations = declared.clone();
        for store in self.namespaces.values_mut() {
            store.core = core.clone();
            store.declarations = declared.clone();
        }
        self.core = core;
        self.declarations = declared;
        Ok(self)
    }

    /// The host whose MCP tools carry an extension's invocation policy in
    /// place of the core's (D93), as the registry of a project whose
    /// compiler registers one holds it (acme's `confirm`: `never` or
    /// `always`): each operation's tool its declared value or the policy's
    /// default under the policy's key, every other tool the default, and a
    /// tool whose value the policy confirms runs only once the person
    /// confirms the call. A later [`Runtime::declaring`] keeps it. A
    /// policy the registry would refuse is refused as `invalid_argument`.
    pub fn with_invocation_policy(mut self, policy: InvocationPolicy) -> Result<Self, Refusal> {
        let declared = Arc::new(
            (*self.declarations)
                .clone()
                .with_invocation_policy(policy)
                .map_err(Refusal::invalid_argument)?,
        );
        self.store.declarations = declared.clone();
        for store in self.namespaces.values_mut() {
            store.declarations = declared.clone();
        }
        self.declarations = declared;
        Ok(self)
    }

    /// The core the host runs.
    pub fn core(&self) -> &Core {
        &self.core
    }

    /// The host with the binaries a publish runs.
    pub fn with_binaries(mut self, binaries: Binaries) -> Self {
        self.binaries = binaries;
        self
    }

    /// The host with the runner that applies its publishes' plans, such as
    /// a [`JobRunner`], whose job applies them on another machine. Without
    /// one a plan is applied in process, the Rust runner on a SQLite file
    /// and the Go runner's binary beside a Postgres database.
    pub fn with_plan_runner(mut self, runner: impl PlanRunner + 'static) -> Self {
        self.plans = Some(Arc::new(Mutex::new(runner)));
        self
    }

    /// The host with a clock of its own, in epoch milliseconds.
    pub fn with_clock(mut self, clock: impl Fn() -> i64 + Send + 'static) -> Self {
        let clock = Mutex::new(clock);
        self.clock = Arc::new(move || (clock.lock().unwrap_or_else(PoisonError::into_inner))());
        self
    }

    /// The host with the caller its runner runs the queues as.
    pub fn with_runner(mut self, runner: Caller) -> Self {
        self.runner = runner;
        self
    }

    /// The host with when it runs its queues.
    pub fn with_drain(mut self, drain: Drain) -> Self {
        self.drain = drain;
        self
    }

    /// The host with the access policy its handler asks before each request
    /// (D58's form); `"allowAll"` unless given.
    pub fn with_policy(mut self, policy: Policy) -> Self {
        self.policy = policy;
        self
    }

    /// The host with the bucket that holds its rows' files (D154, #1325):
    /// every object of the runtime's is below `attachments/` in it, whatever
    /// its namespace. A publish that declares `@attachments` is refused
    /// without one. The bucket is asked on the thread that calls the
    /// runtime, but for a request [`server`] serves; one whose client needs
    /// an async runtime needs a thread of it that may block.
    pub fn with_bucket(mut self, bucket: Arc<dyn Bucket>) -> Self {
        for store in self.namespaces.values_mut() {
            store.bucket = Some(Arc::clone(&bucket));
        }
        self.bucket = Some(Arc::clone(&bucket));
        self.store.bucket = Some(bucket);
        self
    }

    /// The access policy the host's handler asks.
    pub fn policy(&self) -> &Policy {
        &self.policy
    }

    /// The streams open with signals, which a transport subscribes to
    /// ([`hub::Subscription`]).
    pub fn hub(&self) -> &hub::SharedHub {
        &self.hub
    }

    /// Hands signals a committed request sent to the streams open with
    /// signals that deliver them.
    pub fn publish_signals(&self, signals: &[HostSignal]) {
        if signals.is_empty() {
            return;
        }
        let handler = Handler::new(&self.core, &self.declarations).with_policy(&self.policy);
        self.hub
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .publish(signals, |caller, query, signal| {
                handler.delivers(caller, query, signal)
            });
    }

    /// What the host does once a unit it served commits: hands its signals
    /// to the streams that deliver them, and wakes every event stream it
    /// serves when the unit wrote or signalled, so a stream reads the event
    /// queue at once rather than at its next poll (D117). The poll stays
    /// for a write another server makes over the same database.
    pub(crate) fn announce(&self, wrote: bool, signals: &[HostSignal]) {
        self.publish_signals(signals);
        if wrote || !signals.is_empty() {
            self.hub
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .wake();
        }
    }

    /// Enables Cranelift JIT acceleration for dynamic schema validation and
    /// filter evaluation, pre-compiling live models at startup, on each
    /// publish, and whenever the runtime store reloads a new model hash.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub fn with_jit(self) -> Self {
        self.with_jit_cache(Arc::new(JitCache::new()))
    }

    /// Enables Cranelift JIT acceleration using a caller-supplied shared cache,
    /// immediately pre-compiling any live models recorded in the database.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub fn with_jit_cache(mut self, cache: Arc<JitCache>) -> Self {
        self.store.attach_jit(Arc::clone(&cache));
        for store in self.namespaces.values_mut() {
            store.attach_jit(Arc::clone(&cache));
        }
        self.jit = Some(cache);
        self
    }

    /// The shared Cranelift JIT cache attached to this runtime host, if any.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub fn jit_cache(&self) -> Option<&Arc<JitCache>> {
        self.jit.as_ref()
    }

    pub fn store(&mut self) -> &mut RuntimeStore {
        &mut self.store
    }

    /// The serving connection of a SQLite file, for a test's or an
    /// operator's own SQL; `None` on Postgres.
    pub fn sqlite(&self) -> Option<&rusqlite::Connection> {
        match &self.store.db {
            Conn::Sqlite(conn) => Some(conn.connection()),
            #[cfg(feature = "postgres")]
            Conn::Postgres(_) => None,
        }
    }

    /// The serving connection of a Postgres database, for a test's or an
    /// operator's own SQL; `None` on SQLite.
    #[cfg(feature = "postgres")]
    pub fn postgres_client(&mut self) -> Option<&mut postgres::Client> {
        match &mut self.store.db {
            Conn::Postgres(conn) => Some(conn.client()),
            Conn::Sqlite(_) => None,
        }
    }

    pub fn dialect(&self) -> Dialect {
        self.dialect
    }

    /// Serves one of the handler's requests as a caller, then, unless the
    /// host drains when asked, runs the queues. A define and the handler's
    /// publish of one type are refused: runtime mode publishes a database's
    /// schemas whole, as a migration ([`Runtime::publish`]).
    pub fn request(&mut self, caller: &Caller, request: &Request) -> Result<Value, Refusal> {
        let request_id = uuid::Uuid::new_v4().to_string();
        self.request_as(caller, request, &request_id)
    }

    /// Runs the change queue and the deadlines due across the primary and all
    /// mounted namespaces by the host's clock, as its runner, then the queues
    /// of the tables' features ([`Runtime::run_due_in`]).
    pub fn run_due(&mut self) -> Result<Vec<RanDue>, Refusal> {
        let mut names = vec![self.primary_namespace.clone()];
        names.extend(self.namespaces.keys().cloned());
        let mut all = Vec::new();
        for name in names {
            all.extend(self.run_due_in(&name)?);
        }
        Ok(all)
    }

    /// Runs the change queue and the deadlines due in `namespace` by the
    /// host's clock, as its runner, after a page of the rows a publish left
    /// to compute again, on a host with a formula evaluator (#1314), and
    /// then what a build's generated workers run (#1325), by the database's
    /// clock: an audience a queue passes down.
    ///
    /// The changes and the deadlines run again between two pieces of the
    /// rest, so a long one holds up neither.
    pub fn run_due_in(&mut self, namespace: &str) -> Result<Vec<RanDue>, Refusal> {
        self.background(namespace, DrainFrom::Worker)
    }

    /// Has the background write the index row of every row of `namespace`'s
    /// searchable tables again (#1325), as a build's `reindex_search` does.
    /// A publish that changes what a table is searched by does so for that
    /// table on its own.
    pub fn reindex_search_in(&mut self, namespace: &str) -> Result<(), Refusal> {
        match self.store_for_mut(namespace, false)? {
            Some(store) => store.reindex(),
            None => Ok(()),
        }
    }

    /// The transaction has finished. A failed drain must not prompt the
    /// caller to retry a committed write or mask the original refusal.
    /// Explicit drains still return their failures to the host.
    fn drain_after_response(&mut self, namespace: &str, from: DrainFrom) {
        if self.drain == Drain::AfterEachRequest {
            if let Err(refusal) = self.background(namespace, from) {
                use std::io::Write;
                // Both the database error and the queued payload can contain
                // user data. Report only the namespace and refusal code.
                let _ = writeln!(
                    std::io::stderr().lock(),
                    "runtime background drain failed for namespace {namespace:?} ({})",
                    refusal.code
                );
            }
        }
    }

    /// What runs after a request: a page of the rows a publish left to
    /// compute again, the changes and the deadlines due, and a few rounds
    /// of the features' steps. What is left waits for the next request, or
    /// for [`Runtime::run_due`].
    pub(crate) fn after_request(&mut self, namespace: &str) -> Result<Vec<RanDue>, Refusal> {
        self.background(namespace, DrainFrom::DetachedRequest)
    }

    fn background(&mut self, namespace: &str, from: DrainFrom) -> Result<Vec<RanDue>, Refusal> {
        let rounds = (from != DrainFrom::Worker).then_some(AFTER_REQUEST);
        self.recalculate_pass(namespace);
        let core = self.core.clone();
        let declarations = self.declarations.clone();
        let policy = self.policy.clone();
        let formulas = self.formulas.clone();
        let runner = self.runner.clone();
        let handler = {
            let h = Handler::new(&core, &declarations)
                .with_policy(&policy)
                .with_reading(Reading::Queries);
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            let h = match &self.jit {
                Some(jit) => h.with_jit_cache(jit.clone()),
                None => h,
            };
            match &formulas {
                Some(formulas) => h.with_formulas(&**formulas, &runner),
                None => h,
            }
        };
        let mut fresh = || {
            (
                uuid::Uuid::new_v4().to_string(),
                uuid::Uuid::new_v4().as_u128(),
            )
        };
        let ns = self.effective_namespace(namespace).to_owned();
        match self.store_for_mut(&ns, false) {
            Ok(Some(_)) => {}
            Ok(None) => return Ok(Vec::new()),
            Err(refusal) if refusal.code == Code::Busy => return Ok(Vec::new()),
            Err(refusal) => return Err(refusal),
        }
        let clock = &self.clock;
        let store = if ns == self.primary_namespace {
            &mut self.store
        } else {
            self.namespaces
                .get_mut(&ns)
                .ok_or_else(|| values::internal("namespace store missing"))?
        };
        // The queues are the types', and this store may have read none yet,
        // or older ones: a request inside a host's transaction (#1325) left
        // it as it was. A publish that runs ends the pass, as below.
        if from != DrainFrom::CurrentRequest {
            match store.refresh() {
                Err(refusal) if refusal.code == Code::Busy => return Ok(Vec::new()),
                read => read?,
            }
        }
        let mut ran = run_due(&handler, store, clock(), &runner, &mut fresh)?;
        let features = store.run_features(&mut Pass {
            rounds,
            between: &mut |store| {
                ran.extend(run_due(&handler, store, clock(), &runner, &mut fresh)?);
                Ok(())
            },
        });
        for one in &ran {
            self.announce(one.wrote, &one.signals);
        }
        features?;
        Ok(ran)
    }

    /// Answers a request as its JSON: `plan` and `publish` with a
    /// [`Publish`]'s members, a plan with its `sample` too, the routes and
    /// the tools of runtime mode ([`tools`]), and any other kind as the
    /// handler's [`Request`].
    pub fn answer(&mut self, caller: &Caller, request: &Value) -> Result<Value, Refusal> {
        match request.get("kind").and_then(Value::as_str) {
            Some("plan") => {
                let (publish, sample) = plan_of(request)?;
                let primary = self.primary_namespace.clone();
                self.plan_sampled_in(&primary, caller, &publish, sample)
            }
            Some("publish") => {
                let publish = publish_of(request)?;
                self.publish_as(caller, &publish)
            }
            _ => {
                if let Some(feature) = requests::FeatureRequest::of(request)? {
                    let primary = self.primary_namespace.clone();
                    return self.feature_in(&primary, caller, &feature);
                }
                let request: Request =
                    serde_json::from_value(request.clone()).map_err(|error| {
                        Refusal::invalid_argument(format!("not a request: {error}"))
                    })?;
                self.request(caller, &request)
            }
        }
    }

    /// The model a store recorded for a service, as its canonical JSON, and
    /// its hash; `None` for a database no plan has taken anywhere.
    fn recorded_model_on(
        store: &mut RuntimeStore,
        service: &str,
    ) -> Result<Option<(String, String)>, Refusal> {
        if !store.db.has_table("superschematic_schema_state")? {
            return Ok(None);
        }
        let p = db::placeholder(store.dialect(), 1);
        let rows = store.db.query(
            &format!(
                "SELECT model, model_hash FROM superschematic_schema_state WHERE service = {p}"
            ),
            &[Value::String(service.to_owned())],
        )?;
        Ok(rows.into_iter().next().and_then(|row| {
            let model = row.get("model").and_then(Value::as_str)?.to_owned();
            let hash = row.get("model_hash").and_then(Value::as_str)?.to_owned();
            (!model.is_empty()).then_some((model, hash))
        }))
    }

    /// Plans a publish and checks the plan against `store` (`None` for an
    /// uninitialized namespace whose database has no recorded model yet).
    fn check_on(
        store: Option<&mut RuntimeStore>,
        dialect: Dialect,
        binaries: &Binaries,
        publish: &Publish,
        has_bucket: bool,
        compiled: Option<&beside::Compiled>,
        host: sources::Host<'_>,
    ) -> Result<Checked, Refusal> {
        let service = record::service_of(&publish.documents, publish.service.as_deref())?;
        let mut store = store;
        let (recorded, model) = match store.as_deref_mut() {
            Some(store) => {
                let recorded = store.read_record()?;
                if let Some(recorded) = &recorded {
                    if recorded.service != service {
                        return Err(Refusal::invalid_argument(format!(
                            "the database holds {}, and the documents are of {service}: a runtime database holds one DB service",
                            recorded.service
                        )));
                    }
                }
                let model = Self::recorded_model_on(store, &service)?;
                (recorded, model)
            }
            None => (None, None),
        };
        let asked = beside::asked(compiled, recorded.as_ref(), store.as_deref_mut())?;
        let (plan_value, layout_value) = match &publish.planned {
            Some(planned) => (planned.plan.clone(), planned.layout.clone()),
            None => Self::ask_planner_with(
                dialect,
                binaries,
                publish,
                model.as_ref().map(|(model, _)| model.as_str()),
                asked,
                host,
            )?,
        };
        let document = serde_json::to_vec(&plan_value)
            .map_err(|error| values::internal(format!("the plan is no JSON: {error}")))?;
        let plan = superschematic_migrate::read_plan(&document).map_err(|error| Refusal {
            class: "PlanError".to_owned(),
            ..Refusal::invalid_argument(format!("the plan does not read: {error}"))
        })?;
        if plan.dialect.to_string() != dialect.as_str() {
            return Err(Refusal::invalid_argument(format!(
                "the plan is for {}, and the database is {}",
                plan.dialect,
                dialect.as_str()
            )));
        }
        if plan.service != service {
            return Err(Refusal::invalid_argument(format!(
                "the plan migrates {}, and the documents are of {service}",
                plan.service
            )));
        }
        let at = model
            .as_ref()
            .map(|(_, hash)| hash.clone())
            .unwrap_or_default();
        if plan.from != at {
            let mut details = Map::new();
            details.insert("from".into(), Value::String(plan.from.clone()));
            details.insert("recorded".into(), Value::String(at.clone()));
            return Err(Refusal {
                class: "PlanBaselineError".to_owned(),
                details: Some(Box::new(details)),
                ..Refusal::new(
                    Code::Conflict,
                    format!(
                        "the plan starts from model {}, and {service} recorded model {}: plan again from the recorded model",
                        shown(&plan.from),
                        shown(&at)
                    ),
                )
            });
        }
        let layout: Layout = serde_json::from_value(layout_value).map_err(|error| {
            values::internal(format!(
                "the planner's layout is no layout document: {error}"
            ))
        })?;
        beside::hold_layout(compiled, &service, &layout, store.as_deref_mut())?;
        if let Some(files) = Features::of(&layout)?.attachments.filter(|_| !has_bucket) {
            let holders: Vec<&str> = files.holders.keys().map(String::as_str).collect();
            return Err(Refusal {
                class: "RuntimeLayoutError".to_owned(),
                ..Refusal::new(
                    Code::InvalidSchema,
                    format!(
                        "@attachments on {}: this server keeps no files, since its host passed it no bucket (Runtime::with_bucket)",
                        holders.join(", ")
                    ),
                )
            });
        }
        let mut hazards = Vec::new();
        let mut refused = Vec::new();
        let mut steps = Vec::new();
        for step in plan_value
            .get("steps")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            let step_hazards: Vec<Value> = step
                .get("hazards")
                .and_then(Value::as_array)
                .cloned()
                .unwrap_or_default();
            for hazard in &step_hazards {
                let id = hazard.get("id").and_then(Value::as_str).unwrap_or_default();
                let class = hazard
                    .get("class")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                if REFUSED_CLASSES.contains(&class)
                    && !publish.allow.iter().any(|allowed| allowed == id)
                {
                    refused.push(hazard.clone());
                }
                hazards.push(hazard.clone());
            }
            steps.push(json!({
                "index": step.get("index").cloned().unwrap_or(Value::Null),
                "phase": step.get("phase").cloned().unwrap_or(Value::Null),
                "op": step.get("op").cloned().unwrap_or(Value::Null),
                "subject": step.get("subject").cloned().unwrap_or(Value::Null),
                "statements": step.get("statements").cloned().unwrap_or_else(|| json!([])),
                "hazards": step_hazards,
            }));
        }
        let refused_ids: Vec<Value> = refused
            .iter()
            .filter_map(|hazard| hazard.get("id").cloned())
            .collect();
        // What the publish moves besides the tables (#1320): the types
        // whose definition changes, and the fields each behavior says its
        // config's change makes stale on every row a recorded type holds.
        // The core's publish check comes first, so a plan answers the
        // refusal of a behavior's config-change rule that its publish
        // would, whether the plan has steps or none. A type the plan
        // renames is asked about as the recorded type whose rows it
        // keeps, and is named as the documents name it; its rows are
        // counted in the recorded table, where they are until the plan is
        // applied.
        let changed = record::changed(
            recorded.as_ref(),
            &record::versions_after(recorded.as_ref(), &publish.documents, &layout),
        );
        let mut stale = Vec::new();
        let mut asked = Vec::new();
        if let (Some(store), Some(recorded)) = (store, recorded.as_ref()) {
            let (core, declarations) = (store.core.clone(), store.declarations.clone());
            let db = &mut store.db;
            let mut has_rows = |table: &superschematic_rules_adapter::Table| {
                let held = db.query(
                    &format!("SELECT 1 AS n FROM {} LIMIT 1", db::quote(&table.table)),
                    &[],
                )?;
                Ok(!held.is_empty())
            };
            asked = record::config_changes(
                recorded,
                &publish.documents,
                &layout,
                &plan.renames,
                &core,
                &declarations,
                &mut has_rows,
            )?;
            for rows in &asked {
                stale.push(json!({
                    "type": rows.type_name,
                    "use": rows.used.use_id,
                    "fields": rows.used.fields,
                    "rows": store.count_rows(&rows.table)?,
                }));
            }
        }
        let summary = json!({
            "service": service,
            "dialect": dialect.as_str(),
            "from": plan.from,
            "to": plan.to,
            "plan": plan.hash,
            "renames": plan.renames,
            "steps": steps,
            "hazards": hazards,
            "refused": refused_ids,
            "changed": changed,
            "stale": stale,
        });
        Ok(Checked {
            service,
            document,
            plan,
            summary,
            layout,
            refused,
            recorded,
            stale: asked,
        })
    }

    /// Runs the planner on a publish's documents from the recorded model:
    /// the plan and the layout document it answers. A type error the planner
    /// finds in a formula's source is refused as `host` refuses a source.
    fn ask_planner_with(
        dialect: Dialect,
        binaries: &Binaries,
        publish: &Publish,
        model: Option<&str>,
        beside: Option<Value>,
        host: sources::Host<'_>,
    ) -> Result<(Value, Value), Refusal> {
        let from = match model {
            Some(model) => serde_json::from_str(model).map_err(|error| {
                values::internal(format!("the recorded model is no JSON: {error}"))
            })?,
            None => Value::Null,
        };
        let mut request = json!({
            "version": REQUEST_VERSION,
            "dialect": dialect.as_str(),
            "documents": publish.documents,
            "from": from,
            "renames": publish.renames,
            "layout": true,
        });
        if let Some(service) = &publish.service {
            request["service"] = Value::String(service.clone());
        }
        if let Some(beside) = beside {
            request["beside"] = beside;
        }
        let body = serde_json::to_vec(&request)
            .map_err(|error| values::internal(format!("the plan request is no JSON: {error}")))?;
        let (_, stdout, stderr) = run_binary(
            &binaries.superschematic,
            &["migrate", "plan", "--request", "-"],
            &body,
        )?;
        let response: Value = serde_json::from_slice(&stdout).map_err(|error| {
            values::internal(format!(
                "the planner answered no JSON ({error}): {}",
                if stderr.is_empty() {
                    String::from_utf8_lossy(&stdout).into_owned()
                } else {
                    stderr.clone()
                }
            ))
        })?;
        if let Some(error) = response.get("error").and_then(Value::as_str) {
            if let Some(refusal) = sources::refusal(&response, &publish.documents, host) {
                return Err(refusal);
            }
            return Err(Refusal {
                class: "PlanError".to_owned(),
                ..Refusal::new(
                    Code::InvalidSchema,
                    format!("the planner refused the documents: {error}"),
                )
            });
        }
        let plan = response
            .get("plan")
            .cloned()
            .ok_or_else(|| values::internal("the planner answered no plan"))?;
        let layout = response
            .get("layout")
            .cloned()
            .ok_or_else(|| values::internal("the planner answered no layout"))?;
        Ok((plan, layout))
    }

    /// The plan a publish would apply in the primary namespace, without
    /// applying it: its service, the models it goes from and to, its steps
    /// in order with each one's statements and hazards, every hazard, the
    /// ids of those a publish refuses unless it allows them, the types
    /// whose definition changes (`changed`), and the fields a behavior
    /// says its config's change makes stale, a formula's say, with the
    /// rows each table holds (`stale`). A change of a behavior's config
    /// that its rule refuses is refused here as the publish refuses it
    /// (`incompatible_change`, class `PlanConfigChangeError`), and so is a
    /// formula's source with a type error (#1314). A type the plan renames
    /// is asked about as the recorded type whose table it keeps, and named
    /// as the documents name it (#1320).
    pub fn plan(&mut self, publish: &Publish) -> Result<Value, Refusal> {
        let primary = self.primary_namespace.clone();
        self.plan_in(&primary, publish)
    }

    /// The plan a publish would apply in `namespace`, without applying it.
    pub fn plan_in(&mut self, namespace: &str, publish: &Publish) -> Result<Value, Refusal> {
        self.plan_with(namespace, publish, None)
    }

    /// The plan of a publish and, for `sampled`, what its draft formulas
    /// compute of so many rows of each type as that caller may read them
    /// ([`samples`], #1320).
    pub(crate) fn plan_with(
        &mut self,
        namespace: &str,
        publish: &Publish,
        sampled: Option<(&Caller, usize)>,
    ) -> Result<Value, Refusal> {
        let dialect = self.dialect();
        let binaries = self.binaries.clone();
        let has_bucket = self.bucket.is_some();
        let (core, declarations) = (self.core.clone(), self.declarations.clone());
        let formulas = self.formulas.clone();
        let host = sources::Host {
            core: &core,
            declarations: &declarations,
            formulas: formulas.as_deref(),
        };
        let (policy, runner, now) = (self.policy.clone(), self.runner.clone(), (self.clock)());
        let beside = self.beside.clone();
        let ns = self.effective_namespace(namespace).to_owned();
        let mut store = self.store_for_mut(&ns, false)?;
        let mut checked = Self::check_on(
            store.as_deref_mut(),
            dialect,
            &binaries,
            publish,
            has_bucket,
            beside.as_deref(),
            host,
        )?;
        let mut summary = std::mem::take(&mut checked.summary);
        if let (Some(store), Some((caller, rows))) = (store, sampled) {
            let sampling = samples::Sampling {
                caller,
                namespace: &ns,
                rows,
                core: &core,
                declarations: &declarations,
                policy: &policy,
                formulas: formulas.as_deref(),
                runner: &runner,
                now,
            };
            let drafted = samples::Drafted {
                record: checked.record(publish),
                stale: &checked.stale,
                subjects: checked
                    .plan
                    .steps
                    .iter()
                    .map(|step| step.subject.as_str())
                    .collect(),
            };
            samples::sample(store, &sampling, &drafted, &mut summary["stale"])?;
        }
        if let Value::Object(members) = &mut summary {
            members.insert("applies".into(), Value::Bool(checked.refused.is_empty()));
        }
        Ok(summary)
    }

    /// Publishes the database's schema documents in the primary namespace:
    /// plans from the recorded model, refuses what the plan does not allow,
    /// applies the plan through the runner, records the documents and the
    /// layout next to the model, and serves the new layout from the next
    /// request. Each behavior's rule for a change of its config is asked
    /// first, of every type the database holds, whichever way the plan is
    /// applied (#1320). A plan with no step from the model the database is at
    /// migrates nothing (#1320): the server records the documents alone, and
    /// answers `migrated` false. One whose role may not write the record, as
    /// D46's grants leave a server beside a job, gives the runner that plan
    /// as any other.
    pub fn publish(&mut self, publish: &Publish) -> Result<Value, Refusal> {
        let primary = self.primary_namespace.clone();
        self.publish_in(&primary, publish)
    }

    /// Publishes the database's schema documents in `namespace`.
    pub fn publish_in(&mut self, namespace: &str, publish: &Publish) -> Result<Value, Refusal> {
        let ns = self.effective_namespace(namespace).to_owned();
        // Ensure the namespace store exists (creating its isolated DB if needed).
        let _ = self.store_for_mut(&ns, true)?;
        let has_plan_runner = self.plans.is_some();
        if has_plan_runner {
            return self.publish_locked_in(&ns, publish);
        }
        self.store_for_mut(&ns, true)?
            .ok_or_else(|| values::internal("namespace store missing"))?
            .db
            .lock_publish()?;
        let published = self.publish_locked_in(&ns, publish);
        let unlocked = self
            .store_for_mut(&ns, false)?
            .map(|store| store.db.unlock_publish())
            .transpose()
            .map(|_| ());
        let published = published?;
        unlocked?;
        Ok(published)
    }

    fn publish_locked_in(&mut self, namespace: &str, publish: &Publish) -> Result<Value, Refusal> {
        let binaries = self.binaries.clone();
        let core = self.core.clone();
        let declarations = self.declarations.clone();
        let formulas = self.formulas.clone();
        let store = if namespace == self.primary_namespace {
            &mut self.store
        } else {
            self.namespaces
                .get_mut(namespace)
                .ok_or_else(|| values::internal("namespace store missing"))?
        };
        let dialect = store.dialect();
        let has_bucket = store.bucket.is_some();
        let host = sources::Host {
            core: &core,
            declarations: &declarations,
            formulas: formulas.as_deref(),
        };
        let checked = Self::check_on(
            Some(store),
            dialect,
            &binaries,
            publish,
            has_bucket,
            self.beside.as_deref(),
            host,
        )?;
        if !checked.refused.is_empty() {
            let ids: Vec<String> = checked
                .refused
                .iter()
                .filter_map(|hazard| hazard.get("id").and_then(Value::as_str).map(str::to_owned))
                .collect();
            let mut details = Map::new();
            details.insert("hazards".into(), Value::Array(checked.refused.clone()));
            return Err(Refusal {
                class: "PlanHazardError".to_owned(),
                details: Some(Box::new(details)),
                ..Refusal::new(
                    Code::IncompatibleChange,
                    format!(
                        "the plan has hazards the publish does not allow: {}; allow each by its id to publish",
                        ids.join(", ")
                    ),
                )
            });
        }
        let record = checked.record(publish);
        // The handler must serve every table over the plan's layout before
        // the plan runs.
        let sources = match &formulas {
            Some(formulas) => record::Sources::Checked(&**formulas),
            None => record::Sources::Refused,
        };
        let beside = store.beside(record.layout.borrowed.as_ref())?;
        let types = record::serve(&record, &core, &declarations, sources, beside)?;
        // The compiler holds what a formula or a derivation reads of another
        // table to its rules as it plans. A plan made elsewhere says nothing
        // of what the documents beside it were held to, so they are here.
        if publish.planned.is_some() {
            superschematic_rules_handler::linked_check(&types.models)?;
        }
        // The messages of a queued audience are of the tables as they are,
        // and a plan may rename a table or drop its queue, so they run
        // first.
        store.pass_audiences_down()?;
        // A plan with no step from the model the database is at migrates
        // nothing (#1320): what changed is what a behavior is configured
        // with, a formula's function or its revision say. The server then
        // writes the record alone, with no runner, where its role may: a
        // job is an execution on another machine, for one row. The planner
        // decides what is nothing to migrate.
        let nothing_to_migrate =
            checked.plan.steps.is_empty() && checked.plan.from == checked.plan.to;
        let recorded_alone = match &checked.recorded {
            Some(before) if nothing_to_migrate => store.record_alone(&record, before)?,
            _ => false,
        };
        let migrated = !recorded_alone;
        // The runner writes the record in the transaction that finishes
        // the plan, so no server reads the model moved before its layout.
        match &mut self.plans {
            _ if !migrated => {}
            None => store
                .db
                .apply_plan(&checked.document, &checked.plan, &record, &binaries)?,
            Some(runner) => {
                let document = record.document()?;
                let applying = Applying {
                    service: &checked.service,
                    dialect,
                    plan: &checked.document,
                    plan_hash: &checked.plan.hash,
                    from: &checked.plan.from,
                    to: &checked.plan.to,
                    record: &document,
                };
                // PlanRunner is Send, not Sync. Share only the launch. A
                // job may take an hour, during which another can launch.
                let applied = runner
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner)
                    .apply(&applying)?;
                match applied {
                    Applied::Done => {}
                    Applied::Started(started) => {
                        #[cfg(feature = "server")]
                        self.dispatch.waiting();
                        Self::wait_on(store, &record, &checked.plan.hash, started)?;
                    }
                }
            }
        }
        store.serve_record(&record)?;
        let before = match &checked.recorded {
            Some(before) => features::Features::of(&before.layout)?,
            None => features::Features::default(),
        };
        let indexed = store.refresh().and_then(|()| store.index_again(&before));
        if formulas.is_some() {
            self.recalculations
                .published(namespace, &checked.summary, &record.documents);
        }
        indexed?;
        let mut answer = checked.summary;
        if let Value::Object(members) = &mut answer {
            members.insert("applied".into(), Value::Bool(true));
            members.insert("migrated".into(), Value::Bool(migrated));
            members.insert("versions".into(), json!(record.versions));
        }
        Ok(answer)
    }

    /// Moves a development store to this runtime database (D117): publishes
    /// its schemas, the ones `publish` gives or else the ones the store's
    /// types are live at ([`development_documents`]), and then replays its
    /// rows as creates through each type's rules, as the host's runner.
    /// Each row carries its own fields and its id alone, and a behavior's
    /// state starts fresh. A row comes after the rows its relations point
    /// at. A row the runtime refuses is listed, with its refusal, and the
    /// rest move. The answer is the publish's, with `rows`: how many were
    /// replayed and the ones refused.
    ///
    /// It is refused unless the database is empty, one no publish has
    /// reached. It reads the development store in a transaction it rolls
    /// back.
    pub fn publish_from<S: Store>(
        &mut self,
        development: &mut S,
        publish: &Publish,
    ) -> Result<Value, Refusal> {
        if let Some(record) = self.store.read_record()? {
            return Err(replay::not_empty(&record.service, &record.model_hash));
        }
        if let Some((service, hash)) = self.any_recorded_model()? {
            return Err(replay::not_empty(&service, &hash));
        }
        let held = replay::read(development)?;
        let mut publish = publish.clone();
        if publish.documents.is_empty() {
            publish.documents = replay::documents_of(&held.versions);
        }
        let mut answer = self.publish(&publish)?;
        let rows = replay::ordered(&held.rows, &publish.documents, &self.declarations);
        // A row of a type with an audience is held to no one's as it moves
        // (D156), whoever the host's runner is: the declaration's default
        // is its audience, and its owner its own field's.
        let runner = if self.store.holds_audiences() {
            superschematic_rules_handler::access::system_caller()
        } else {
            self.runner.clone()
        };
        let mut replayed = 0;
        let mut refused = Vec::new();
        for row in &rows {
            let create = Request::Create {
                type_name: row.type_name.clone(),
                data: row.data.clone(),
                params: Map::new(),
            };
            match self.request(&runner, &create) {
                Ok(_) => replayed += 1,
                Err(refusal) => refused.push(replay::refused(row, &refusal)),
            }
        }
        if let Value::Object(members) = &mut answer {
            members.insert(
                "rows".into(),
                json!({"replayed": replayed, "refused": refused}),
            );
        }
        Ok(answer)
    }

    /// A model the runner recorded for any service, with its service, as a
    /// database a deploy migrated holds one with no record of runtime
    /// mode's; `None` when there is none, or only that of the compiled
    /// service the host publishes beside.
    fn any_recorded_model(&mut self) -> Result<Option<(String, String)>, Refusal> {
        if !self.store.db.has_table("superschematic_schema_state")? {
            return Ok(None);
        }
        let rows = self.store.db.query(
            "SELECT service, model_hash FROM superschematic_schema_state ORDER BY service",
            &[],
        )?;
        Ok(rows.into_iter().find_map(|row| {
            let hash = row.get("model_hash").and_then(Value::as_str)?.to_owned();
            let service = row.get("service").and_then(Value::as_str)?.to_owned();
            let beside = self.beside.as_ref();
            let compiled = beside.is_some_and(|beside| beside.service == service);
            (!hash.is_empty() && !compiled).then_some((service, hash))
        }))
    }

    /// Waits for a job to land a publish on `store`: polls the model the
    /// database records until it is the plan's `to` with no plan in progress
    /// and the record is this publish's, or the execution reports a failure,
    /// or the wait times out.
    fn wait_on(
        store: &mut RuntimeStore,
        record: &Record,
        plan: &str,
        mut started: Started,
    ) -> Result<(), Refusal> {
        let deadline = Instant::now() + started.timeout;
        loop {
            if store.published(record)? {
                return Ok(());
            }
            if let Some(failure) = started.execution.failure()? {
                // A job may fail after the transaction that finished its plan.
                if store.published(record)? {
                    return Ok(());
                }
                return Err(conn::apply_refusal(format!(
                    "{} failed: {failure}",
                    started.execution.name()
                )));
            }
            if Instant::now() >= deadline {
                return Err(Refusal {
                    class: "PlanTimeoutError".to_owned(),
                    ..Refusal::new(
                        Code::Busy,
                        format!(
                            "{} did not finish plan {plan} within {:?}: it may still be running; the database serves the new tables once it does, and a publish of the same documents waits for it again",
                            started.execution.name(),
                            started.timeout
                        ),
                    )
                });
            }
            std::thread::sleep(
                started
                    .poll
                    .min(deadline.saturating_duration_since(Instant::now())),
            );
        }
    }
}

/// A hash as a message shows it: an empty database for none.
fn shown(hash: &str) -> String {
    if hash.is_empty() {
        "\"\" (an empty database)".to_owned()
    } else {
        hash.to_owned()
    }
}

/// The publish a plan is of, and the rows of each type it computes with its
/// draft formulas (`sample`, #1320); `None` for none.
fn plan_of(request: &Value) -> Result<(Publish, Option<usize>), Refusal> {
    let publish = members_of(request)?;
    let sample = match request.get("sample") {
        None | Some(Value::Null) => None,
        Some(given) => Some(
            given
                .as_u64()
                .and_then(|rows| usize::try_from(rows).ok())
                .filter(|rows| (1..=MAX_SAMPLE).contains(rows))
                .ok_or_else(|| {
                    Refusal::invalid_argument(format!(
                        "not a plan: sample is {given}; want a whole number of rows, 1 to {MAX_SAMPLE}"
                    ))
                })?,
        ),
    };
    Ok((publish, sample))
}

/// A publish by its members. It computes no sample, which its plan does.
fn publish_of(request: &Value) -> Result<Publish, Refusal> {
    if request.get("sample").is_some_and(|given| !given.is_null()) {
        return Err(Refusal::invalid_argument(
            "not a publish: sample is a plan's member; plan the documents to try their formulas on rows",
        ));
    }
    members_of(request)
}

fn members_of(request: &Value) -> Result<Publish, Refusal> {
    serde_json::from_value(request.clone()).map_err(|error| {
        Refusal::invalid_argument(format!(
            "not a publish: {error}; want documents, and service, renames, allow and planned if any"
        ))
    })
}

/// The tools of runtime mode an MCP server lists beside the handler's:
/// `plan`, which answers a publish's plan without applying it, and
/// `publish`, which applies it. Each takes a [`Publish`]'s members, and
/// `plan` the rows its draft formulas are tried on (`sample`, #1320).
pub fn tools() -> Vec<Value> {
    let input = json!({
        "type": "object",
        "required": ["documents"],
        "properties": {
            "documents": {
                "type": "array",
                "description": "Every schema document of the database's DB service, each as format --to=json writes it, or development mode's General documents, which publish as its tables.",
                "items": {"type": "object"}
            },
            "service": {
                "type": "string",
                "description": "The DB service General documents publish as the tables of; with none, the name they share."
            },
            "renames": {
                "type": "array",
                "description": "The renames the publish means: old=new for a table, table.old=table.new for a column.",
                "items": {"type": "string"}
            },
            "allow": {
                "type": "array",
                "description": "The ids of the destructive or data-dependent hazards the publish allows, as the plan lists them.",
                "items": {"type": "string"}
            },
            "planned": {
                "type": "object",
                "description": "A plan made where the compiler is, with its layout, as migrate plan --request answers them.",
                "required": ["plan", "layout"],
                "properties": {"plan": {"type": "object"}, "layout": {"type": "object"}}
            }
        }
    });
    let mut planned = input.clone();
    planned["properties"]["sample"] = json!({
        "type": "integer",
        "minimum": 1,
        "maximum": MAX_SAMPLE,
        "description": "The rows of each type to try the documents' formula sources on, the first in key order the caller may read: each stale entry then gives samples, with the value or the error each source computes of a row beside the value the row holds, or samplesSkipped, why it computes none. Nothing is written."
    });
    vec![
        json!({
            "name": "plan",
            "description": "The plan a publish of the schema documents would apply to the database, without applying it: its steps in order, each with its SQL and its hazards, the ids of the hazards a publish refuses unless it allows them, the types whose definition changes, and the fields a behavior's config change makes stale, a formula's say, with the rows each table holds. With sample, it also gives what the documents' formula sources compute of a few of those rows. A change of a behavior's config that its rule refuses is refused as the publish would refuse it.",
            "inputSchema": planned,
            "annotations": superschematic_rules_handler::tools::annotations(true, false, false),
        }),
        json!({
            "name": "publish",
            "description": "Publishes the database's schema documents: plans the migration from the model the database recorded, refuses a destructive or data-dependent hazard it does not allow and a change of a behavior's config that its rule refuses, applies the plan and serves the new tables from the next request. A plan with no step migrates nothing: the documents are recorded alone.",
            "inputSchema": input,
            "annotations": superschematic_rules_handler::tools::annotations(false, false, false),
        }),
    ]
}

#[cfg(test)]
mod audience_tests;

#[cfg(test)]
mod beside_tests;

#[cfg(test)]
mod walk_tests;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn runtime_tools_carry_d123_annotations() {
        let listed = tools();
        let names: Vec<&str> = listed
            .iter()
            .filter_map(|tool| tool["name"].as_str())
            .collect();
        assert_eq!(names, ["plan", "publish"]);
        assert_eq!(
            listed[0]["annotations"],
            json!({
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": false,
            })
        );
        assert_eq!(
            listed[1]["annotations"],
            json!({
                "readOnlyHint": false,
                "destructiveHint": true,
                "idempotentHint": false,
            })
        );
    }

    /// The plan's tool takes a sample and the publish's does not (#1320).
    #[test]
    fn the_plan_tool_alone_takes_a_sample() {
        let listed = tools();
        let properties = |at: usize| listed[at]["inputSchema"]["properties"].clone();
        let mut plan = properties(0);
        let sample = plan
            .as_object_mut()
            .and_then(|members| members.shift_remove("sample"))
            .expect("the plan's sample");
        assert_eq!(sample["type"], "integer");
        assert_eq!(
            (&sample["minimum"], &sample["maximum"]),
            (&json!(1), &json!(20))
        );
        assert_eq!(plan, properties(1));
        assert!(listed[0]["description"]
            .as_str()
            .is_some_and(|said| said.contains("With sample")));
    }

    /// A plan of no step is recorded over the record it was checked
    /// against alone (#1320): a host whose runner is a job holds no lock
    /// between its check and its write. A plan in progress and another
    /// model are the runner's.
    #[test]
    fn a_record_written_alone_replaces_the_one_it_was_checked_against() {
        let mut rt = Runtime::open(":memory:").expect("open in-memory sqlite");
        let record = |revision: &str, version: i64| Record {
            service: "shop-db".into(),
            model_hash: "m1".into(),
            documents: vec![json!({"name": "shop-db", "revision": revision})],
            layout: serde_json::from_value(json!({"types": {}})).expect("a layout"),
            versions: std::collections::BTreeMap::from([("Line".into(), version)]),
        };
        let (first, second, third) = (record("1", 1), record("2", 2), record("3", 2));
        rt.sqlite()
            .expect("sqlite connection")
            .execute_batch(&format!(
                "CREATE TABLE superschematic_schema_state (service TEXT PRIMARY KEY, model_hash TEXT NOT NULL, plan_hash TEXT NOT NULL DEFAULT '');
                 INSERT INTO superschematic_schema_state (service, model_hash) VALUES ('shop-db', 'm1');
                 INSERT INTO {RECORD_TABLE} (service, model_hash, documents, layout, versions)
                 VALUES ('shop-db', 'm1', '{}', '{{\"types\": {{}}}}', '{{\"Line\": 1}}');",
                json!(first.documents)
            ))
            .expect("the record");
        let held = |rt: &mut Runtime| rt.store.read_record().expect("reads").expect("a record");

        assert_eq!(rt.store.record_alone(&second, &first), Ok(true));
        assert!(held(&mut rt).same(&second));
        // Another publish checked against the first record too: its versions
        // say 2 of other documents.
        let refused = rt
            .store
            .record_alone(&third, &first)
            .expect_err("the record moved since the check");
        assert_eq!(refused.code, Code::Conflict);
        assert_eq!(refused.class, "PlanBaselineError");
        assert!(held(&mut rt).same(&second));

        for state in ["plan_hash = 'p1'", "plan_hash = '', model_hash = 'm2'"] {
            rt.sqlite()
                .expect("sqlite connection")
                .execute_batch(&format!("UPDATE superschematic_schema_state SET {state}"))
                .expect("the runner's state");
            assert_eq!(rt.store.record_alone(&third, &second), Ok(false), "{state}");
            assert!(held(&mut rt).same(&second), "{state}");
        }
    }

    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    #[test]
    fn runtime_with_jit_attaches_shared_cache_and_prewarms_on_reload() {
        let mut rt = Runtime::open(":memory:")
            .expect("open in-memory sqlite")
            .with_jit();
        let cache = rt.jit_cache().expect("JIT cache attached").clone();
        assert_eq!(cache.compiled_models(), 0);
        assert_eq!(cache.compiled_filters(), 0);

        let record = Record {
            service: "shop-db".into(),
            model_hash: "hash-v1".into(),
            documents: vec![json!({
                "name": "shop-db",
                "kind": "DB",
                "types": {
                    "Order": {
                        "name": "Order",
                        "role": "DBTable",
                        "fields": [
                            {"name": "title", "typeRef": {"name": "string"}, "required": true},
                            {"name": "amount", "typeRef": {"name": "Generic.Int64"}}
                        ]
                    }
                }
            })],
            layout: serde_json::from_value(json!({
                "database": "shop-db",
                "types": {
                    "Order": {
                        "type": "Order",
                        "table": "orders",
                        "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                        "version": "",
                        "own": [
                            {"field": "title", "column": "title", "type": "string"},
                            {"field": "amount", "column": "amount", "type": "Generic.Int64"}
                        ],
                        "uses": [],
                        "spec": {
                            "name": "Order",
                            "fields": [
                                {"name": "title", "type": "string"},
                                {"name": "amount", "type": "Generic.Int64"}
                            ],
                            "uses": []
                        }
                    }
                }
            }))
            .expect("layout parses"),
            versions: std::collections::BTreeMap::from([("Order".into(), 1)]),
        };

        // Serving a published record pre-warms the JIT cache immediately.
        rt.store.serve_record(&record).expect("serve record");
        assert_eq!(cache.compiled_models(), 1);

        // Simulate an external migration writing superschematic_schema_state +
        // superschematic_runtime for a new model hash and verify `refresh()`
        // reloads and pre-warms the new schema automatically.
        let conn = rt.sqlite().expect("sqlite connection");
        conn.execute_batch(
            "CREATE TABLE IF NOT EXISTS superschematic_schema_state (
                 service TEXT PRIMARY KEY,
                 model_hash TEXT NOT NULL,
                 plan_hash TEXT NOT NULL DEFAULT ''
             );",
        )
        .expect("create schema state");
        let record_v2 = Record {
            service: "shop-db".into(),
            model_hash: "hash-v2".into(),
            documents: vec![json!({
                "name": "shop-db",
                "kind": "DB",
                "types": {
                    "Order": {
                        "name": "Order",
                        "role": "DBTable",
                        "fields": [
                            {"name": "title", "typeRef": {"name": "string"}, "required": true},
                            {"name": "amount", "typeRef": {"name": "Generic.Int64"}},
                            {"name": "priority", "typeRef": {"name": "Generic.Int64"}}
                        ]
                    }
                }
            })],
            layout: serde_json::from_value(json!({
                "database": "shop-db",
                "types": {
                    "Order": {
                        "type": "Order",
                        "table": "orders",
                        "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                        "version": "",
                        "own": [
                            {"field": "title", "column": "title", "type": "string"},
                            {"field": "amount", "column": "amount", "type": "Generic.Int64"},
                            {"field": "priority", "column": "priority", "type": "Generic.Int64"}
                        ],
                        "uses": [],
                        "spec": {
                            "name": "Order",
                            "fields": [
                                {"name": "title", "type": "string"},
                                {"name": "amount", "type": "Generic.Int64"},
                                {"name": "priority", "type": "Generic.Int64"}
                            ],
                            "uses": []
                        }
                    }
                }
            }))
            .expect("layout v2 parses"),
            versions: std::collections::BTreeMap::from([("Order".into(), 2)]),
        };
        conn.execute(
            "INSERT OR REPLACE INTO superschematic_schema_state (service, model_hash, plan_hash) VALUES (?1, ?2, '')",
            rusqlite::params![record_v2.service, record_v2.model_hash],
        )
        .expect("insert schema state");
        conn.execute(
            &format!(
                "INSERT OR REPLACE INTO {RECORD_TABLE} (service, model_hash, documents, layout, versions) VALUES (?1, ?2, ?3, ?4, ?5)"
            ),
            rusqlite::params![
                record_v2.service,
                record_v2.model_hash,
                serde_json::to_string(&record_v2.documents).unwrap(),
                serde_json::to_string(&record_v2.layout).unwrap(),
                serde_json::to_string(&record_v2.versions).unwrap(),
            ],
        )
        .expect("insert runtime record");

        rt.store.refresh().expect("refresh reloads hash-v2");
        assert_eq!(
            cache.compiled_models(),
            2,
            "external reload should eagerly pre-compile the updated model"
        );
    }
}
