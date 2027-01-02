//! Runs every scenario in runtime/versiongraph/testdata/scenarios through the
//! engine, on each backend a scenario may name. The format is
//! runtime/versiongraph/README.md ("Scenarios").
//!
//! On Postgres each scenario runs through the Postgres adapter, in a schema
//! of its own that holds the fixture's DDL. It needs the Postgres
//! SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names, and skips without it.
//!
//! On SQLite (D32), with the `rusqlite` feature, each scenario runs through
//! the SQLite adapter over the fixed layout, under its default names, in an
//! in-memory database of its own, and needs no server.
//!
//! Inside a host's transaction (D58), each scenario runs again on the fixed
//! layout, on SQLite over plain rusqlite (with the `rusqlite` feature) and
//! on Postgres over the synchronous `postgres` client, in a schema of its
//! own (with the database variable): each step in a transaction of the
//! host's, each operation through `Engine::run_on` over a storage bound to
//! it, synchronously, with no executor. Both run the steps a runner on
//! `sqlite` runs, since the backend names the layout, and an sql step's
//! `sqlite` statement; on Postgres with its placeholders numbered `$1`
//! and SQLite's own words for JSON members and truth values in Postgres's
//! ([`postgres_words`]).

mod support;

use std::collections::{BTreeMap, HashMap};
use std::fs;
use std::sync::Arc;
use std::time::Duration;

use serde::{Deserialize, Deserializer};
use serde_json::{json, Map, Value};
use superschematic_versiongraph_engine::fixed::{self, Dialect, FixedLayout, HostClient, HostTx};
use superschematic_versiongraph_engine::postgres::{self, PostgresStorage, TokioPostgres};
#[cfg(feature = "rusqlite")]
use superschematic_versiongraph_engine::sqlite::{self, Rusqlite, SqliteStorage};
use superschematic_versiongraph_engine::storage::{Storage, Tx};
use superschematic_versiongraph_engine::{
    ready, Change, Commit, CommitOptions, Conflict, Edits, Engine, EngineOn, EntityChange, Error,
    KindEdits, Options, Ref, Release, Resolution, SaveOptions, SweepOptions, SweepReport,
    TreeResult,
};
#[cfg(feature = "rusqlite")]
use support::hosts::RusqliteHost;
use support::hosts::{PostgresHost, PostgresSchema};

/// The backends a runner runs the scenarios on. A step that lists its
/// backends runs on a runner's only when it lists it, and an sql step runs
/// its statement for the runner's backend.
const POSTGRES: &str = "postgres";
const SQLITE: &str = "sqlite";

/// The backends a scenario may name.
const KNOWN_BACKENDS: [&str; 2] = [POSTGRES, SQLITE];

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Scenario {
    name: String,
    #[allow(dead_code)]
    description: String,
    #[serde(default, deserialize_with = "root_names")]
    roots: Option<Vec<String>>,
    /// The import permission of every engine the runner builds for the
    /// scenario; none for engines with no import permission.
    #[serde(
        default,
        rename = "importPermission",
        deserialize_with = "import_permission"
    )]
    import_permission: Option<String>,
    /// The columns the scenario's descriptor declares beside the fixture's,
    /// by kind, each with its value class.
    #[serde(default)]
    columns: BTreeMap<String, BTreeMap<String, String>>,
    steps: Vec<Step>,
}

impl Scenario {
    /// The descriptor of the scenario's graph.
    fn descriptor(&self) -> String {
        support::descriptor_with(&self.columns)
    }
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct Step {
    op: String,
    #[serde(deserialize_with = "backend_names")]
    backends: Option<Vec<String>>,
    #[serde(rename = "as")]
    as_: String,
    actor: Option<String>,
    root: String,
    name: String,
    #[serde(rename = "ref")]
    ref_: String,
    from: String,
    /// A branch step's base commit, by name; none is the head of `from`.
    base: Option<String>,
    to: String,
    source: String,
    target: String,
    commit: String,
    #[serde(rename = "toCommit")]
    to_commit: String,
    version: Option<i64>,
    edits: BTreeMap<String, StepEdits>,
    message: String,
    tag: bool,
    /// The time a save, commit or merge step is written at, passed to the
    /// engine as written; none names no time.
    #[serde(deserialize_with = "step_time")]
    at: Option<String>,
    /// The permissions the step's caller holds; none holds none.
    #[serde(deserialize_with = "step_permissions")]
    permissions: Option<Vec<String>>,
    resolutions: Vec<Resolution>,
    #[serde(rename = "walkCeiling")]
    walk_ceiling: usize,
    #[serde(rename = "schemaEpoch")]
    schema_epoch: Option<i64>,
    epochs: Option<Value>,
    #[serde(rename = "snapshotEvery")]
    snapshot_every: usize,
    sweep: Option<StepSweep>,
    kind: String,
    parent: String,
    keys: Vec<String>,
    key: String,
    #[serde(deserialize_with = "statements")]
    statement: Option<BTreeMap<String, String>>,
    args: Vec<SqlArg>,
    expect: Expect,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct StepEdits {
    upsert: Vec<Value>,
    delete: Vec<String>,
    unset: Vec<String>,
}

/// A sweep step's options; durations are in seconds.
#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct StepSweep {
    #[serde(rename = "discardGraceSeconds")]
    discard_grace_seconds: u64,
    #[serde(rename = "abandonAfterSeconds")]
    abandon_after_seconds: u64,
    #[serde(rename = "pruneBatch")]
    prune_batch: i64,
    #[serde(rename = "backfillSnapshots")]
    backfill_snapshots: bool,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct SqlArg {
    uuid: String,
    #[serde(rename = "ref")]
    ref_: String,
    commit: String,
}

type PartialRow = Map<String, Value>;

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct Expect {
    error: String,
    #[serde(rename = "ref")]
    ref_: Option<RefExpect>,
    #[serde(deserialize_with = "present")]
    commit: Option<Value>,
    tree: Option<BTreeMap<String, Vec<PartialRow>>>,
    saved: Option<BTreeMap<String, Vec<PartialRow>>>,
    #[serde(rename = "contentHash")]
    content_hash: String,
    #[serde(rename = "contentHashOf")]
    content_hash_of: String,
    findings: Option<Vec<PartialRow>>,
    conflicts: Option<Vec<PartialRow>>,
    changes: Option<Vec<PartialRow>>,
    commits: Option<Vec<String>>,
    #[serde(rename = "entityHistory")]
    entity_history: Option<Vec<EntityChangeExpect>>,
    rows: Option<Vec<PartialRow>>,
    patches: Option<Vec<PartialRow>>,
    snapshot: Option<Vec<PartialRow>>,
    release: Option<ReleaseExpect>,
    report: Option<PartialRow>,
}

/// One entry of an entityHistory step's result: the commit, by name, what
/// it did to the entity, and the entity's row as of it. A row that is
/// absent is not checked, `null` is an entry with no row, and an object
/// lists the columns the entry's row is compared by.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct EntityChangeExpect {
    commit: String,
    operation: String,
    #[serde(default, deserialize_with = "present")]
    row: Option<Value>,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct ReleaseExpect {
    commit: String,
    version: Option<i64>,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct RefExpect {
    version: Option<i64>,
    sealed: Option<bool>,
    name: Option<String>,
    #[serde(deserialize_with = "present")]
    parent: Option<Value>,
    #[serde(deserialize_with = "present")]
    base: Option<Value>,
    #[serde(deserialize_with = "present")]
    head: Option<Value>,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct CommitExpect {
    #[serde(rename = "ref")]
    ref_: Option<String>,
    #[serde(deserialize_with = "present")]
    parent: Option<Value>,
    message: Option<String>,
    #[serde(deserialize_with = "present")]
    sequence: Option<Value>,
    #[serde(rename = "schemaEpoch")]
    schema_epoch: Option<i64>,
    /// The commit's time, as its canonical dateTime, compared as text.
    #[serde(rename = "createdAt")]
    created_at: Option<String>,
    #[serde(rename = "contentHash")]
    content_hash: String,
    #[serde(rename = "contentHashOf")]
    content_hash_of: String,
}

impl Step {
    /// Whether the step runs on the backend: a step runs on every backend
    /// unless it lists the ones it runs on.
    fn runs_on(&self, backend: &str) -> bool {
        self.backends
            .as_ref()
            .is_none_or(|backends| backends.iter().any(|name| name == backend))
    }
}

/// Reads an sql step's statement as an object of one statement per
/// backend, each a string, and refuses any other form: a plain string, and
/// an object with a null or another value that is not text. A null
/// statement is none.
fn statements<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Option<BTreeMap<String, String>>, D::Error> {
    let value = Value::deserialize(deserializer)?;
    let refused = || {
        serde::de::Error::custom(format!(
            "a statement is an object of one statement per backend, not {value}"
        ))
    };
    match &value {
        Value::Null => Ok(None),
        Value::Object(members) => members
            .iter()
            .map(|(name, text)| match text {
                Value::String(text) => Ok((name.clone(), text.clone())),
                _ => Err(refused()),
            })
            .collect::<Result<_, _>>()
            .map(Some),
        _ => Err(refused()),
    }
}

/// Reads a list of names, each a string; a null list is none. Serde calls
/// it only for a member that is present.
fn names<'de, D: Deserializer<'de>>(
    deserializer: D,
    what: &str,
) -> Result<Option<Vec<String>>, D::Error> {
    match Value::deserialize(deserializer)? {
        Value::Null => Ok(None),
        Value::Array(items) => items
            .into_iter()
            .map(|item| match item {
                Value::String(name) => Ok(name),
                other => Err(serde::de::Error::custom(format!(
                    "{what} lists {other}, not a name"
                ))),
            })
            .collect::<Result<_, _>>()
            .map(Some),
        other => Err(serde::de::Error::custom(format!(
            "{what} is a list, not {other}"
        ))),
    }
}

/// A scenario's roots.
fn root_names<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Option<Vec<String>>, D::Error> {
    names(deserializer, "roots")
}

/// The backends a step lists.
fn backend_names<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Option<Vec<String>>, D::Error> {
    names(deserializer, "backends")
}

/// A scenario's import permission: a non-empty name. A null one is none.
fn import_permission<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Option<String>, D::Error> {
    match Value::deserialize(deserializer)? {
        Value::Null => Ok(None),
        Value::String(name) if !name.is_empty() => Ok(Some(name)),
        other => Err(serde::de::Error::custom(format!(
            "importPermission is a permission's name, not {other}"
        ))),
    }
}

/// The time a step names, as text. A null one is none.
fn step_time<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Option<String>, D::Error> {
    match Value::deserialize(deserializer)? {
        Value::Null => Ok(None),
        Value::String(at) => Ok(Some(at)),
        other => Err(serde::de::Error::custom(format!("at is text, not {other}"))),
    }
}

/// The permissions a step's caller holds: a list of text, which may be
/// empty. A null list is none.
fn step_permissions<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Option<Vec<String>>, D::Error> {
    let value = Value::deserialize(deserializer)?;
    let refused =
        || serde::de::Error::custom(format!("permissions are a list of text, not {value}"));
    match &value {
        Value::Null => Ok(None),
        Value::Array(items) => items
            .iter()
            .map(|item| match item {
                Value::String(name) => Ok(name.clone()),
                _ => Err(refused()),
            })
            .collect::<Result<_, _>>()
            .map(Some),
        _ => Err(refused()),
    }
}

/// A member given as `null` is `Some(Value::Null)`; only a missing one is
/// `None`.
fn present<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Option<Value>, D::Error> {
    Value::deserialize(deserializer).map(Some)
}

/// The holder of the graph's sweep lock between `holdSweepLock` and
/// `releaseSweepLock`: a transaction of another connection.
type Holder = Box<dyn Tx + 'static>;

/// A scenario's database on its backend.
enum Database {
    /// A schema of its own that holds the fixture's DDL, and the Postgres
    /// adapter's storage over a connection to it.
    Postgres {
        adapter: Arc<postgres::Adapter>,
        store: Arc<PostgresStorage<TokioPostgres>>,
        // Last, so the connection above closes before the schema drops.
        schema: support::Schema,
    },
    /// An in-memory database with the SQLite adapter's layout under its
    /// default names, and the adapter's storage, graph `recipe`, over it.
    #[cfg(feature = "rusqlite")]
    Sqlite { store: Arc<SqliteStorage<Rusqlite>> },
    /// A host's database, which the runner's [`Host`] holds.
    Host,
}

/// The database of a runner inside a host's transaction: a connection, on
/// which each step runs in a transaction of the host's, and the fixed
/// layout's adapter, graph `recipe`, which binds the transaction for the
/// step.
enum Host {
    /// An in-memory SQLite database with the layout under its default names.
    #[cfg(feature = "rusqlite")]
    Sqlite {
        connection: rusqlite::Connection,
        adapter: Arc<FixedLayout>,
    },
    /// A Postgres schema of its own with the layout under its default names,
    /// and a connection whose search path is the schema.
    Postgres {
        client: Box<::postgres::Client>,
        adapter: Arc<FixedLayout>,
        // Last, so the connection above closes before the schema drops.
        _schema: PostgresSchema,
    },
}

/// One scenario's database, engine and named results.
struct Runner {
    /// The backend the runner runs on, whose steps it runs.
    backend: &'static str,
    descriptor: String,
    /// The engine's storage; none inside a host's transaction, where each
    /// step binds one.
    storage: Option<Arc<dyn Storage>>,
    /// The scenario's engine, at the fixture's schema epoch and snapshot
    /// interval, with the scenario's import permission.
    engine: Engine,
    /// The scenario's import permission, which every engine of the scenario
    /// takes; none for none.
    import_permission: Option<String>,
    refs: HashMap<String, Ref>,
    commits: HashMap<String, Commit>,
    releases: HashMap<String, Release>,
    step: String,
    // A Mutex, so the runner is Sync while a step awaits.
    holder: std::sync::Mutex<Option<Holder>>,
    /// The host's database, inside a host's transaction; taken while a step
    /// runs. A Mutex, so the runner is Sync, as a connection is not.
    host: std::sync::Mutex<Option<Host>>,
    // Last, so the engines above let go of the storage before it closes.
    database: Database,
}

/// The fixture's engine over a storage.
fn fixture_engine(descriptor: &str, storage: Arc<dyn Storage>) -> Engine {
    Engine::new(descriptor, storage, fixture_options()).expect("the fixture's engine")
}

/// The fixture graph's schema epoch and snapshot interval.
fn fixture_options() -> Options {
    Options {
        schema_epoch: support::FIXTURE_SCHEMA_EPOCH,
        snapshot_every: support::FIXTURE_SNAPSHOT_EVERY,
        ..Options::default()
    }
}

/// The fixed layout's adapter of the graph `descriptor` describes, `recipe`,
/// in `dialect`.
fn fixed_adapter(dialect: Dialect, descriptor: &str) -> Arc<FixedLayout> {
    let options = fixed::Options {
        graph: "recipe".to_owned(),
        ..fixed::Options::default()
    };
    Arc::new(
        FixedLayout::with_dialect(dialect, descriptor, options).expect("the descriptor's adapter"),
    )
}

/// What a step returned, for its expectations.
#[derive(Default)]
struct Returned {
    ref_: Option<Ref>,
    commit: Option<Commit>,
    commit_aware: bool,
    tree: Option<TreeResult>,
    saved: Option<superschematic_versiongraph_engine::Tree>,
    conflicts: Vec<Conflict>,
    changes: Vec<Change>,
    history: Vec<Commit>,
    /// An entity's history; none when the step's op reads none.
    entity_history: Option<Vec<EntityChange>>,
    rows: Vec<Value>,
    patches: Vec<Value>,
    snapshot: Vec<Value>,
    release: Option<Release>,
    report: Option<SweepReport>,
}

macro_rules! fail {
    ($runner:expr, $($arg:tt)*) => {
        panic!("{}: {}", $runner.step, format!($($arg)*))
    };
}

impl Runner {
    fn with(
        backend: &'static str,
        storage: Arc<dyn Storage>,
        database: Database,
        descriptor: String,
    ) -> Runner {
        Runner {
            backend,
            engine: fixture_engine(&descriptor, storage.clone()),
            import_permission: None,
            descriptor,
            storage: Some(storage),
            refs: HashMap::new(),
            commits: HashMap::new(),
            releases: HashMap::new(),
            step: String::new(),
            holder: std::sync::Mutex::new(None),
            host: std::sync::Mutex::new(None),
            database,
        }
    }

    /// A runner inside a host's transaction: an engine with no storage of
    /// its own, over the host's database. It runs the steps a runner on
    /// `sqlite` runs, since its backend is the fixed layout.
    fn inside(host: Host, descriptor: String) -> Runner {
        Runner {
            backend: SQLITE,
            engine: Engine::unbound(&descriptor, fixture_options()).expect("the fixture's engine"),
            import_permission: None,
            descriptor,
            storage: None,
            refs: HashMap::new(),
            commits: HashMap::new(),
            releases: HashMap::new(),
            step: String::new(),
            holder: std::sync::Mutex::new(None),
            host: std::sync::Mutex::new(Some(host)),
            database: Database::Host,
        }
    }

    /// A runner on the fixed layout on SQLite, in an in-memory database of
    /// its own, inside a host's transaction over plain rusqlite.
    #[cfg(feature = "rusqlite")]
    fn sqlite_inside_a_host(descriptor: String) -> Runner {
        let connection =
            rusqlite::Connection::open_in_memory().expect("open an in-memory database");
        connection
            .execute_batch("PRAGMA foreign_keys = ON")
            .expect("turn foreign keys on");
        // The released table too: the fixture has a kind that keeps its
        // released rows.
        let name = &fixed::default_table_name;
        let released = sqlite::released_layout(name).expect("the released layout");
        for statement in sqlite::layout(name)
            .expect("the layout")
            .into_iter()
            .chain(released)
        {
            connection
                .execute_batch(&statement)
                .expect("create the layout");
        }
        let adapter = fixed_adapter(Dialect::Sqlite, &descriptor);
        Runner::inside(
            Host::Sqlite {
                connection,
                adapter,
            },
            descriptor,
        )
    }

    /// A runner on the fixed layout on Postgres, in a schema of its own of
    /// the database `dsn` names, inside a host's transaction over the
    /// synchronous `postgres` client.
    fn postgres_inside_a_host(dsn: &str, descriptor: String) -> Runner {
        let schema = PostgresSchema::create(dsn, "vg_rust_fixed_scenario");
        let mut client = schema.connect();
        let mut tx = client.transaction().expect("begin");
        let name = &fixed::default_table_name;
        let released =
            fixed::released_layout(Dialect::Postgres, name).expect("the released layout");
        for statement in fixed::layout(Dialect::Postgres, name)
            .expect("the layout")
            .into_iter()
            .chain(released)
        {
            tx.batch_execute(&statement).expect("create the layout");
        }
        tx.commit().expect("commit the layout");
        let adapter = fixed_adapter(Dialect::Postgres, &descriptor);
        Runner::inside(
            Host::Postgres {
                client: Box::new(client),
                adapter,
                _schema: schema,
            },
            descriptor,
        )
    }

    /// A runner on Postgres, in a schema of its own of the database `dsn`
    /// names.
    async fn new(dsn: &str, descriptor: String) -> Runner {
        let schema = support::Schema::create(dsn, "vg_rust_scenario").await;
        let adapter = support::adapter_of(&descriptor);
        let store = schema.storage(&adapter).await;
        let storage: Arc<dyn Storage> = store.clone();
        let database = Database::Postgres {
            adapter,
            store,
            schema,
        };
        Runner::with(POSTGRES, storage, database, descriptor)
    }

    /// A runner on SQLite, in an in-memory database of its own.
    #[cfg(feature = "rusqlite")]
    async fn sqlite(descriptor: String) -> Runner {
        let connection =
            rusqlite::Connection::open_in_memory().expect("open an in-memory database");
        let client = Rusqlite::new(connection);
        let options = sqlite::Options {
            graph: "recipe".to_owned(),
            ..sqlite::Options::default()
        };
        let adapter =
            Arc::new(sqlite::Adapter::new(&descriptor, options).expect("the descriptor's adapter"));
        adapter
            .create_tables(&client)
            .await
            .expect("create the layout");
        let store = Arc::new(adapter.storage(client).await.expect("bind the client"));
        let storage: Arc<dyn Storage> = store.clone();
        Runner::with(SQLITE, storage, Database::Sqlite { store }, descriptor)
    }

    /// Gives the scenario's import permission to the runner's engine and to
    /// every engine it builds for a step; none leaves them with none, as
    /// every scenario's engines were before the member existed.
    fn import(&mut self, permission: Option<&str>) {
        self.import_permission = permission.map(str::to_owned);
        self.engine = self.with_import(self.engine.clone());
    }

    /// An engine of the scenario with the scenario's import permission.
    fn with_import(&self, engine: Engine) -> Engine {
        match &self.import_permission {
            Some(permission) => engine.with_import_permission(permission),
            None => engine,
        }
    }

    /// The time a save, commit or merge step names and the permissions its
    /// caller holds, each only when the step gives it.
    fn time(st: &Step) -> (Option<String>, Vec<String>) {
        (st.at.clone(), st.permissions.clone().unwrap_or_default())
    }

    /// Seeds the scenario's roots as the backend needs: on SQLite nothing,
    /// since the layout has no root table.
    async fn seed(&self, roots: &[String]) {
        match &self.database {
            Database::Postgres { store, .. } => Runner::seed_postgres(store, roots).await,
            #[cfg(feature = "rusqlite")]
            Database::Sqlite { .. } => {}
            Database::Host => {}
        }
    }

    /// Gives each root the row a root has on Postgres: a recipe whose id is
    /// the root, whose title is the root's name and whose creator is the
    /// default actor, all in one statement.
    async fn seed_postgres(store: &PostgresStorage<TokioPostgres>, roots: &[String]) {
        let mut args = vec![support::hyphenated(support::DEFAULT_ACTOR)];
        let mut values = Vec::new();
        for root in roots {
            args.push(support::hyphenated(root));
            args.push(root.clone());
            values.push(format!(
                "(${}::uuid, ${}, $1::uuid)",
                args.len() - 1,
                args.len()
            ));
        }
        let statement = format!(
            "INSERT INTO recipe (id, title, created_by) VALUES {}",
            values.join(", ")
        );
        let params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = args
            .iter()
            .map(|arg| arg as &(dyn tokio_postgres::types::ToSql + Sync))
            .collect();
        let types = vec![tokio_postgres::types::Type::TEXT; args.len()];
        let client = store.client().client().await;
        let prepared = client
            .prepare_typed(&statement, &types)
            .await
            .unwrap_or_else(|e| panic!("prepare {statement}: {e}"));
        client
            .execute(&prepared, &params)
            .await
            .unwrap_or_else(|e| panic!("seed the roots {roots:?}: {e}"));
    }

    /// A ref named by an earlier step's `as`, or a literal id written
    /// `id:<uuid>`.
    fn ref_id(&self, name: &str) -> String {
        if let Some(literal) = name.strip_prefix("id:") {
            return literal.to_owned();
        }
        match self.refs.get(name) {
            Some(r) => r.id.clone(),
            None => fail!(self, "no ref is named {name:?}"),
        }
    }

    /// A commit named by an earlier step's `as`, or a literal id written
    /// `id:<uuid>`.
    fn commit_id(&self, name: &str) -> String {
        if let Some(literal) = name.strip_prefix("id:") {
            return literal.to_owned();
        }
        match self.commits.get(name) {
            Some(c) => c.id.clone(),
            None => fail!(self, "no commit is named {name:?}"),
        }
    }

    /// The step's version, else the named ref's current one.
    fn version(&self, st: &Step, name: &str) -> i64 {
        if let Some(version) = st.version {
            return version;
        }
        match self.refs.get(name) {
            Some(r) => r.version,
            None => fail!(self, "no ref is named {name:?}"),
        }
    }

    /// Records a ref's new state under every name bound to it.
    fn track_ref(&mut self, r: &Ref) {
        for known in self.refs.values_mut() {
            if known.id == r.id {
                *known = r.clone();
            }
        }
    }

    /// The scenario's engine, at the step's walk ceiling, schema epoch, epoch
    /// steps and snapshot interval when it names them, with the scenario's
    /// import permission whichever it runs on.
    fn engine_for(&self, st: &Step) -> Engine {
        let mut engine = self.engine.clone();
        if st.schema_epoch.is_some() || st.snapshot_every != 0 || st.epochs.is_some() {
            engine = Engine::new(
                &self.descriptor,
                self.engine.storage().clone(),
                Options {
                    schema_epoch: st.schema_epoch.unwrap_or(support::FIXTURE_SCHEMA_EPOCH),
                    snapshot_every: if st.snapshot_every != 0 {
                        st.snapshot_every
                    } else {
                        support::FIXTURE_SNAPSHOT_EVERY
                    },
                    ..Options::default()
                },
            )
            .expect("the step's engine");
            engine = self.with_import(engine);
            if let Some(epochs) = &st.epochs {
                engine = engine
                    .with_epochs(&epochs.to_string())
                    .expect("the step's epoch steps");
            }
        }
        if st.walk_ceiling != 0 {
            engine = engine.with_walk_ceiling(st.walk_ceiling);
        }
        engine
    }

    fn commit_name(&self, id: &str) -> String {
        self.commits
            .iter()
            .find(|(_, c)| c.id == id)
            .map_or_else(|| format!("id:{id}"), |(name, _)| name.clone())
    }

    fn ref_name(&self, id: &str) -> String {
        self.refs
            .iter()
            .find(|(_, r)| r.id == id)
            .map_or_else(|| format!("id:{id}"), |(name, _)| name.clone())
    }

    async fn run(&mut self, st: &Step) {
        let mut out = Returned::default();
        let result = match self.host.get_mut().expect("the host").take() {
            Some(mut host) => {
                let result = self.run_inside(&mut host, st, &mut out);
                *self.host.get_mut().expect("the host") = Some(host);
                result
            }
            None => {
                let storage = self.storage.clone().expect("the runner's storage");
                self.execute(st, &*storage, &mut out).await
            }
        };

        let x = &st.expect;
        if !x.error.is_empty() {
            match result {
                Ok(()) => fail!(self, "succeeded, want error {}", x.error),
                Err(error) if error.code() != Some(x.error.as_str()) => {
                    fail!(self, "error {:?} ({error}), want {}", error.code(), x.error)
                }
                Err(_) => return,
            }
        }
        if let Err(error) = result {
            fail!(self, "{error}");
        }
        if let Some(r) = &out.ref_ {
            self.track_ref(r);
        }
        if let Some(commit) = &out.commit {
            if !st.as_.is_empty() && st.op != "createPrimary" && st.op != "branch" {
                self.commits.insert(st.as_.clone(), commit.clone());
            }
        }
        self.check(st, &out);
    }

    /// Runs a step over `storage`.
    async fn execute(
        &mut self,
        st: &Step,
        storage: &dyn Storage,
        out: &mut Returned,
    ) -> Result<(), Error> {
        let engine = self.engine_for(st);
        let actor = st
            .actor
            .clone()
            .unwrap_or_else(|| support::DEFAULT_ACTOR.to_owned());
        match st.op.as_str() {
            "holdSweepLock" | "releaseSweepLock" | "sql" => self.control(st, out).await,
            "released" | "snapshot" | "materialize" | "compose" | "diff" | "history"
            | "entityHistory" | "rows" | "patches" => {
                self.read(st, engine.on(storage), storage, out).await
            }
            _ => self.write(st, engine.on(storage), &actor, out).await,
        }
    }

    /// Runs a step inside a transaction of the host's, which it commits: an
    /// sql step on the transaction itself, and any other over a storage
    /// bound to it, each engine operation run synchronously through
    /// `Engine::run_on` in a savepoint of its own.
    fn run_inside(&mut self, host: &mut Host, st: &Step, out: &mut Returned) -> Result<(), Error> {
        match host {
            #[cfg(feature = "rusqlite")]
            Host::Sqlite {
                connection,
                adapter,
            } => {
                let tx = connection
                    .transaction()
                    .expect("begin the host's transaction");
                let result = if st.op == "sql" {
                    let (text, args) = self.sql_step(st);
                    self.sql_rusqlite(&tx, &text, &args)
                        .map(|rows| out.rows = rows)
                } else {
                    self.step_inside(adapter, &mut RusqliteHost { connection: &tx }, st, out)
                };
                tx.commit().expect("commit the host's transaction");
                result
            }
            Host::Postgres {
                client, adapter, ..
            } => {
                let mut tx = client.transaction().expect("begin the host's transaction");
                let result = if st.op == "sql" {
                    let (text, args) = self.sql_step(st);
                    self.sql_fixed_postgres(&mut tx, &text, &args, st.expect.rows.is_some())
                        .map(|rows| out.rows = rows)
                } else {
                    self.step_inside(
                        adapter,
                        &mut PostgresHost {
                            transaction: &mut tx,
                        },
                        st,
                        out,
                    )
                };
                tx.commit().expect("commit the host's transaction");
                result
            }
        }
    }

    /// Runs a step that is not sql over a storage bound to the host's
    /// transaction, with no executor: every await in it is ready at once.
    fn step_inside(
        &mut self,
        adapter: &Arc<FixedLayout>,
        host: &mut dyn HostTx,
        st: &Step,
        out: &mut Returned,
    ) -> Result<(), Error> {
        let storage = adapter.bind(HostClient::new(host));
        match ready(self.execute(st, &storage, out)) {
            Ok(result) => result,
            Err(error) => fail!(self, "{error}"),
        }
    }

    /// Runs a step that writes through the engine.
    async fn write(
        &mut self,
        st: &Step,
        engine: EngineOn<'_>,
        actor: &str,
        out: &mut Returned,
    ) -> Result<(), Error> {
        let actor = actor.to_owned();
        match st.op.as_str() {
            "createPrimary" | "branch" => {
                let created = if st.op == "createPrimary" {
                    engine.create_primary(&actor, &st.root, &st.name).await
                } else {
                    let base = st.base.as_deref().map(|base| self.commit_id(base));
                    engine
                        .branch_at(&actor, &self.ref_id(&st.from), &st.name, base.as_deref())
                        .await
                };
                created.map(|created| {
                    if !st.as_.is_empty() {
                        self.refs.insert(st.as_.clone(), created.clone());
                    }
                    out.ref_ = Some(created);
                })
            }
            "save" => {
                let edits: Edits = st
                    .edits
                    .iter()
                    .map(|(kind, e)| {
                        let edits = KindEdits {
                            upsert: e.upsert.clone(),
                            delete: e.delete.clone(),
                            unset: e.unset.clone(),
                        };
                        (kind.clone(), edits)
                    })
                    .collect();
                let (ref_id, version) = (self.ref_id(&st.ref_), self.version(st, &st.ref_));
                // A step with neither a time nor permissions saves as a save
                // did before they existed.
                let saved = if st.at.is_none() && st.permissions.is_none() {
                    engine.save(&actor, &ref_id, version, &edits).await
                } else {
                    let (at, permissions) = Runner::time(st);
                    let options = SaveOptions { at, permissions };
                    engine
                        .save_with(&actor, &ref_id, version, &edits, &options)
                        .await
                };
                saved.map(|saved| {
                    out.ref_ = Some(saved.ref_);
                    out.saved = Some(saved.saved);
                })
            }
            "arrange" => {
                // An empty parent is none, as the Go runner's is.
                let parent = (!st.parent.is_empty()).then_some(st.parent.as_str());
                engine
                    .arrange(
                        &actor,
                        &self.ref_id(&st.ref_),
                        self.version(st, &st.ref_),
                        &st.kind,
                        parent,
                        &st.keys,
                    )
                    .await
                    .map(|arranged| {
                        out.ref_ = Some(arranged.ref_);
                        out.saved = Some(arranged.saved);
                    })
            }
            "commit" | "seal" | "revert" => {
                let (ref_id, version) = (self.ref_id(&st.ref_), self.version(st, &st.ref_));
                let result = match st.op.as_str() {
                    "commit" => {
                        let (at, permissions) = Runner::time(st);
                        let options = CommitOptions {
                            message: st.message.clone(),
                            tag: st.tag,
                            at,
                            permissions,
                        };
                        engine.commit(&actor, &ref_id, version, &options).await
                    }
                    "seal" => engine.seal(&actor, &ref_id, version).await,
                    _ => {
                        let to = self.commit_id(&st.to_commit);
                        engine.revert(&actor, &ref_id, version, &to).await
                    }
                };
                result.map(|r| {
                    out.ref_ = Some(r.ref_);
                    out.commit = r.commit;
                    out.commit_aware = true;
                })
            }
            "merge" | "rebase" => {
                let result = if st.op == "merge" {
                    let (at, permissions) = Runner::time(st);
                    let options = CommitOptions {
                        message: st.message.clone(),
                        tag: st.tag,
                        at,
                        permissions,
                    };
                    let (source, target) = (self.ref_id(&st.source), self.ref_id(&st.target));
                    let version = self.version(st, &st.target);
                    engine
                        .merge(&actor, &source, &target, version, &st.resolutions, &options)
                        .await
                } else {
                    let (draft, version) = (self.ref_id(&st.ref_), self.version(st, &st.ref_));
                    engine
                        .rebase(&actor, &draft, version, &st.resolutions)
                        .await
                };
                result.map(|r| {
                    out.ref_ = Some(r.ref_);
                    out.commit = r.commit;
                    out.conflicts = r.conflicts;
                    out.commit_aware = true;
                })
            }
            "release" => {
                let version = st
                    .version
                    .unwrap_or_else(|| self.releases.get(&st.root).map_or(0, |r| r.version));
                let commit = self.commit_id(&st.commit);
                engine
                    .release(&actor, &st.root, &commit, version)
                    .await
                    .map(|released| {
                        self.releases.insert(st.root.clone(), released.clone());
                        out.release = Some(released);
                    })
            }
            "sweep" => {
                let mut options = SweepOptions {
                    actor: actor.clone(),
                    ..SweepOptions::default()
                };
                if let Some(o) = &st.sweep {
                    options.discard_grace = Duration::from_secs(o.discard_grace_seconds);
                    options.abandon_after = Duration::from_secs(o.abandon_after_seconds);
                    options.prune_batch = o.prune_batch;
                    options.backfill_snapshots = o.backfill_snapshots;
                }
                engine
                    .sweep(&options)
                    .await
                    .map(|report| out.report = Some(report))
            }
            "discard" => {
                let (ref_id, version) = (self.ref_id(&st.ref_), self.version(st, &st.ref_));
                engine.discard(&actor, &ref_id, version).await
            }
            op => fail!(self, "unknown op {op:?}"),
        }
    }

    /// Runs a step that reads through the engine or the adapter.
    async fn read(
        &self,
        st: &Step,
        engine: EngineOn<'_>,
        storage: &dyn Storage,
        out: &mut Returned,
    ) -> Result<(), Error> {
        match st.op.as_str() {
            "released" => engine.released(&st.root).await.map(|released| {
                out.release = Some(released.release);
                out.tree = Some(released.tree);
            }),
            "snapshot" => {
                let commit = self.commit_id(&st.commit);
                in_tx(storage, |tx| Box::pin(async move { tx.snapshot(&commit).await }))
                    .await
                    .map(|mut entries| {
                        entries.sort_by(|a, b| (&a.kind, &a.entity_key).cmp(&(&b.kind, &b.entity_key)));
                        out.snapshot = entries
                            .into_iter()
                            .map(|e| json!({"kind": e.kind, "entityKey": e.entity_key, "entityVersion": e.entity_version}))
                            .collect();
                    })
            }
            "materialize" => engine
                .materialize(&self.commit_id(&st.commit))
                .await
                .map(|tree| out.tree = Some(tree)),
            "compose" => engine
                .compose(&self.ref_id(&st.ref_))
                .await
                .map(|tree| out.tree = Some(tree)),
            "diff" => engine
                .diff(&self.commit_id(&st.from), &self.commit_id(&st.to))
                .await
                .map(|changes| out.changes = changes),
            "history" => engine
                .history(&self.ref_id(&st.ref_))
                .await
                .map(|history| out.history = history),
            "entityHistory" => engine
                .entity_history(&st.root, &st.kind, &st.key)
                .await
                .map(|changes| out.entity_history = Some(changes)),
            "rows" => {
                let (kind, ref_id) = (st.kind.clone(), self.ref_id(&st.ref_));
                in_tx(storage, |tx| {
                    Box::pin(async move { tx.rows(&kind, &ref_id).await })
                })
                .await
                .map(|mut rows| {
                    rows.sort_by_key(|row| row["entity_key"].to_string());
                    out.rows = rows;
                })
            }
            "patches" => {
                let commit = self.commit_id(&st.commit);
                in_tx(storage, |tx| Box::pin(async move { tx.patches(&[commit]).await }))
                    .await
                    .map(|mut patches| {
                        patches.sort_by(|a, b| (&a.kind, &a.entity_key).cmp(&(&b.kind, &b.entity_key)));
                        out.patches = patches
                            .into_iter()
                            .map(|p| {
                                json!({"kind": p.kind, "entityKey": p.entity_key, "operation": p.operation, "entityVersion": p.entity_version})
                            })
                            .collect();
                    })
            }
            op => fail!(self, "unknown op {op:?}"),
        }
    }

    /// Runs a step that takes or releases the sweep lock, or runs SQL. An
    /// `sql` step that expects rows returns the statement's rows, in the
    /// order it returns them, each column read as text.
    async fn control(&mut self, st: &Step, out: &mut Returned) -> Result<(), Error> {
        match st.op.as_str() {
            "holdSweepLock" => {
                self.hold_sweep_lock().await;
                Ok(())
            }
            "releaseSweepLock" => match self.take_holder() {
                Some(holder) => holder.rollback().await,
                None => fail!(self, "no sweep lock is held"),
            },
            "sql" => {
                let (text, args) = self.sql_step(st);
                out.rows = match &self.database {
                    Database::Postgres { store, .. } => {
                        self.sql_postgres(store, &text, &args, st.expect.rows.is_some())
                            .await?
                    }
                    #[cfg(feature = "rusqlite")]
                    Database::Sqlite { store } => {
                        let connection = store.client().connection().await;
                        self.sql_rusqlite(&connection, &text, &args)?
                    }
                    Database::Host => {
                        fail!(self, "an sql step inside a host runs on its transaction")
                    }
                };
                Ok(())
            }
            op => fail!(self, "unknown op {op:?}"),
        }
    }

    /// An sql step's statement for the runner's backend, and its arguments.
    fn sql_step(&self, st: &Step) -> (String, Vec<String>) {
        let args: Vec<String> = st.args.iter().map(|arg| self.sql_arg(arg)).collect();
        let backend = self.backend;
        let text = st
            .statement
            .as_ref()
            .and_then(|statements| statements.get(backend))
            .unwrap_or_else(|| fail!(self, "the sql step has no {backend} statement"));
        (text.clone(), args)
    }

    /// Runs an sql step's statement on Postgres, its arguments as text. With
    /// rows expected, it returns the statement's rows, each column read as
    /// text.
    async fn sql_postgres(
        &self,
        store: &PostgresStorage<TokioPostgres>,
        text: &str,
        args: &[String],
        want_rows: bool,
    ) -> Result<Vec<Value>, Error> {
        let params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = args
            .iter()
            .map(|arg| arg as &(dyn tokio_postgres::types::ToSql + Sync))
            .collect();
        let types = vec![tokio_postgres::types::Type::TEXT; args.len()];
        let client = store.client().client().await;
        let statement = client
            .prepare_typed(text, &types)
            .await
            .unwrap_or_else(|e| fail!(self, "prepare {text}: {e}"));
        if !want_rows {
            return client
                .execute(&statement, &params)
                .await
                .map(|_| Vec::new())
                .map_err(Error::storage);
        }
        let rows = client
            .query(&statement, &params)
            .await
            .map_err(Error::storage)?;
        Ok(rows
            .iter()
            .map(|row| {
                let columns = row.columns().iter().enumerate().map(|(i, column)| {
                    let text: Option<String> = row.try_get(i).unwrap_or_else(|e| {
                        fail!(
                            self,
                            "read {} as text (cast it in the statement): {e}",
                            column.name()
                        )
                    });
                    (
                        column.name().to_owned(),
                        text.map_or(Value::Null, Value::String),
                    )
                });
                Value::Object(columns.collect())
            })
            .collect())
    }

    /// Runs an sql step's statement on SQLite, its arguments as text, and
    /// returns its rows. A column keeps its type there, so one that is not
    /// text or NULL is refused: the statement casts what it selects, as on
    /// Postgres every column reads as text.
    #[cfg(feature = "rusqlite")]
    fn sql_rusqlite(
        &self,
        connection: &rusqlite::Connection,
        text: &str,
        args: &[String],
    ) -> Result<Vec<Value>, Error> {
        let mut statement = connection
            .prepare(text)
            .unwrap_or_else(|e| fail!(self, "prepare {text}: {e}"));
        let names: Vec<String> = statement
            .column_names()
            .iter()
            .map(|name| (*name).to_owned())
            .collect();
        let mut rows = statement
            .query(rusqlite::params_from_iter(args.iter()))
            .map_err(Error::storage)?;
        let mut out = Vec::new();
        while let Some(row) = rows.next().map_err(Error::storage)? {
            let mut columns = Map::new();
            for (i, name) in names.iter().enumerate() {
                let value = match row.get_ref(i).map_err(Error::storage)? {
                    rusqlite::types::ValueRef::Null => Value::Null,
                    rusqlite::types::ValueRef::Text(bytes) => {
                        Value::String(String::from_utf8_lossy(bytes).into_owned())
                    }
                    other => fail!(
                        self,
                        "column {name} is {}, not text: cast it in the statement",
                        other.data_type()
                    ),
                };
                columns.insert(name.clone(), value);
            }
            out.push(Value::Object(columns));
        }
        Ok(out)
    }

    /// Runs an sql step's `sqlite` statement, in Postgres's words
    /// ([`postgres_words`]), on the fixed layout on Postgres, its arguments
    /// as text. With rows expected, it returns the statement's rows, each
    /// column read as text: one that is not text or NULL is refused, as on
    /// SQLite.
    fn sql_fixed_postgres(
        &self,
        tx: &mut ::postgres::Transaction<'_>,
        text: &str,
        args: &[String],
        want_rows: bool,
    ) -> Result<Vec<Value>, Error> {
        let text = postgres_words(text);
        let params: Vec<&(dyn ::postgres::types::ToSql + Sync)> = args
            .iter()
            .map(|arg| arg as &(dyn ::postgres::types::ToSql + Sync))
            .collect();
        let statement = tx
            .prepare(&text)
            .unwrap_or_else(|e| fail!(self, "prepare {text}: {e}"));
        if !want_rows {
            return tx
                .execute(&statement, &params)
                .map(|_| Vec::new())
                .map_err(Error::storage);
        }
        let rows = tx.query(&statement, &params).map_err(Error::storage)?;
        Ok(rows
            .iter()
            .map(|row| {
                let columns = row.columns().iter().enumerate().map(|(i, column)| {
                    if *column.type_() != ::postgres::types::Type::TEXT {
                        fail!(
                            self,
                            "column {} is {}, not text: cast it in the statement",
                            column.name(),
                            column.type_()
                        );
                    }
                    let text: Option<String> = row
                        .try_get(i)
                        .unwrap_or_else(|e| fail!(self, "read {}: {e}", column.name()));
                    (
                        column.name().to_owned(),
                        text.map_or(Value::Null, Value::String),
                    )
                });
                Value::Object(columns.collect())
            })
            .collect())
    }

    fn check(&self, st: &Step, out: &Returned) {
        let x = &st.expect;
        if let Some(want) = &x.ref_ {
            let Some(got) = &out.ref_ else {
                fail!(self, "expects a ref, and {} returns none", st.op);
            };
            self.check_ref(got, want);
        }
        if let Some(want) = &x.commit {
            if !out.commit_aware {
                fail!(self, "expects a commit, and {} returns none", st.op);
            }
            self.check_commit(out.commit.as_ref(), want);
        }
        if let Some(want) = &x.saved {
            let empty = superschematic_versiongraph_engine::Tree::new();
            self.check_tree("saved", out.saved.as_ref().unwrap_or(&empty), want);
        }
        if x.tree.is_some()
            || !x.content_hash.is_empty()
            || !x.content_hash_of.is_empty()
            || x.findings.is_some()
        {
            let Some(tree) = &out.tree else {
                fail!(self, "expects a tree, and {} returns none", st.op);
            };
            if let Some(want) = &x.tree {
                self.check_tree("tree", &tree.tree, want);
            }
            self.check_hash(&tree.content_hash, &x.content_hash, &x.content_hash_of);
            if let Some(want) = &x.findings {
                self.check_list("findings", &to_rows(&tree.findings), want);
            }
        }
        match &x.conflicts {
            Some(want) => self.check_list("conflicts", &to_rows(&out.conflicts), want),
            None if !out.conflicts.is_empty() => fail!(
                self,
                "merge left conflicts {}, and the step expects none",
                serde_json::to_string(&out.conflicts).expect("conflicts")
            ),
            None => {}
        }
        if let Some(want) = &x.changes {
            self.check_list("changes", &to_rows(&out.changes), want);
        }
        if let Some(want) = &x.commits {
            let got: Vec<String> = out
                .history
                .iter()
                .map(|c| self.commit_name(&c.id))
                .collect();
            if got != *want {
                fail!(self, "history {got:?}, want {want:?}");
            }
        }
        if let Some(want) = &x.entity_history {
            let Some(changes) = &out.entity_history else {
                fail!(
                    self,
                    "expects an entity's history, and {} returns none",
                    st.op
                );
            };
            // Each entry's commit, by name, and its operation, in order.
            let got: Vec<(String, &str)> = changes
                .iter()
                .map(|change| {
                    (
                        self.commit_name(&change.commit.id),
                        change.operation.as_str(),
                    )
                })
                .collect();
            let wanted: Vec<(String, &str)> = want
                .iter()
                .map(|entry| (entry.commit.clone(), entry.operation.as_str()))
                .collect();
            if got != wanted {
                fail!(self, "entity history {got:?}, want {wanted:?}");
            }
            for (i, (change, entry)) in changes.iter().zip(want).enumerate() {
                match (&entry.row, &change.row) {
                    (None, _) | (Some(Value::Null), None) => {}
                    (Some(Value::Null), Some(row)) => fail!(
                        self,
                        "entity history[{i}] has the row {row}, and the step expects none"
                    ),
                    (Some(wanted), None) => {
                        fail!(self, "entity history[{i}] has no row, want {wanted}")
                    }
                    (Some(Value::Object(wanted)), Some(row)) => self.check_list(
                        &format!("entity history[{i}] row"),
                        std::slice::from_ref(row),
                        std::slice::from_ref(wanted),
                    ),
                    (Some(wanted), Some(_)) => fail!(
                        self,
                        "entity history[{i}] expects the row {wanted}, which is not an object"
                    ),
                }
            }
        }
        if let Some(want) = &x.rows {
            self.check_list("rows", &out.rows, want);
        }
        if let Some(want) = &x.snapshot {
            self.check_list("snapshot", &out.snapshot, want);
        }
        if let Some(want) = &x.release {
            let Some(got) = &out.release else {
                fail!(self, "expects a release, and {} returns none", st.op);
            };
            let name = self.commit_name(&got.commit);
            if name != want.commit {
                fail!(
                    self,
                    "the release names commit {name:?}, want {:?}",
                    want.commit
                );
            }
            if want.version.is_some_and(|v| v != got.version) {
                fail!(
                    self,
                    "release version {}, want {:?}",
                    got.version,
                    want.version
                );
            }
        }
        if let Some(want) = &x.report {
            let Some(report) = &out.report else {
                fail!(self, "expects a report, and {} returns none", st.op);
            };
            let got = serde_json::to_value(report).expect("report");
            self.check_list("report", &[got], std::slice::from_ref(want));
        }
        if let Some(want) = &x.patches {
            self.check_list("patches", &out.patches, want);
        }
    }

    /// Takes the graph's sweep lock through the adapter in a transaction of
    /// another connection, and keeps it open until `releaseSweepLock`.
    async fn hold_sweep_lock(&mut self) {
        if self.holder.lock().expect("holder").is_some() {
            fail!(self, "the sweep lock is already held");
        }
        let (adapter, schema) = match &self.database {
            Database::Postgres { adapter, schema, .. } => (adapter, schema),
            #[cfg(feature = "rusqlite")]
            Database::Sqlite { .. } => fail!(
                self,
                "the sweep lock steps run on postgres only: under SQLite's one writer no transaction holds the lock while a sweep runs"
            ),
            Database::Host => fail!(
                self,
                "the sweep lock steps run on postgres only: the fixed layout has one writer, as SQLite does"
            ),
        };
        // The holder's storage lives as long as the test process, so its
        // transaction outlives this step.
        let store: &'static PostgresStorage<TokioPostgres> = Box::leak(Box::new(
            adapter.storage(TokioPostgres::new(schema.connect().await)),
        ));
        let mut holder = store
            .begin()
            .await
            .unwrap_or_else(|e| fail!(self, "begin: {e}"));
        match holder.sweep_lock().await {
            Ok(true) => *self.holder.lock().expect("holder") = Some(holder),
            other => fail!(self, "take the sweep lock: {other:?}"),
        }
    }

    fn take_holder(&self) -> Option<Holder> {
        self.holder.lock().expect("holder").take()
    }

    /// An sql step's UUID argument: hyphenated on Postgres, and in its
    /// canonical form on SQLite, as the layout stores it.
    fn sql_arg(&self, arg: &SqlArg) -> String {
        let id = if !arg.uuid.is_empty() {
            arg.uuid.clone()
        } else if !arg.ref_.is_empty() {
            self.ref_id(&arg.ref_)
        } else if !arg.commit.is_empty() {
            self.commit_id(&arg.commit)
        } else {
            fail!(self, "an sql argument names a uuid, a ref or a commit")
        };
        if self.backend == POSTGRES {
            support::hyphenated(&id)
        } else {
            superschematic_versiongraph_engine::canonical::uuid(&id).expect("a UUID")
        }
    }

    /// Compares an id with an expectation that names a ref or a commit, or
    /// is null for none.
    fn check_name(
        &self,
        what: &str,
        id: Option<&str>,
        want: Option<&Value>,
        name: impl Fn(&str) -> String,
    ) {
        let Some(want) = want else {
            return;
        };
        match (want, id) {
            (Value::Null, None) => {}
            (Value::Null, Some(id)) => fail!(self, "{what} is {}, want none", name(id)),
            (Value::String(want), Some(id)) if name(id) == *want => {}
            (Value::String(want), id) => {
                fail!(self, "{what} is {:?}, want {want:?}", id.map(&name))
            }
            (other, _) => fail!(self, "{what} expectation {other}"),
        }
    }

    fn check_ref(&self, got: &Ref, want: &RefExpect) {
        if want.version.is_some_and(|v| v != got.version) {
            fail!(self, "ref version {}, want {:?}", got.version, want.version);
        }
        if want.sealed.is_some_and(|s| s != got.sealed) {
            fail!(self, "ref sealed {}, want {:?}", got.sealed, want.sealed);
        }
        if want.name.as_ref().is_some_and(|n| *n != got.name) {
            fail!(self, "ref name {:?}, want {:?}", got.name, want.name);
        }
        self.check_name(
            "the ref's parent",
            got.parent.as_deref(),
            want.parent.as_ref(),
            |id| self.ref_name(id),
        );
        self.check_name(
            "the ref's base",
            got.base.as_deref(),
            want.base.as_ref(),
            |id| self.commit_name(id),
        );
        self.check_name(
            "the ref's head",
            got.head.as_deref(),
            want.head.as_ref(),
            |id| self.commit_name(id),
        );
    }

    fn check_commit(&self, got: Option<&Commit>, want: &Value) {
        if want.is_null() {
            if let Some(got) = got {
                fail!(self, "wrote commit {}, want none", got.id);
            }
            return;
        }
        let Some(got) = got else {
            fail!(self, "wrote no commit, want one");
        };
        let want: CommitExpect = serde_json::from_value(want.clone())
            .unwrap_or_else(|e| fail!(self, "commit expectation: {e}"));
        if want
            .ref_
            .as_ref()
            .is_some_and(|r| *r != self.ref_name(&got.ref_id))
        {
            fail!(
                self,
                "commit ref {:?}, want {:?}",
                self.ref_name(&got.ref_id),
                want.ref_
            );
        }
        self.check_name(
            "the commit's parent",
            got.parent.as_deref(),
            want.parent.as_ref(),
            |id| self.commit_name(id),
        );
        if want.message.as_ref().is_some_and(|m| *m != got.message) {
            fail!(
                self,
                "commit message {:?}, want {:?}",
                got.message,
                want.message
            );
        }
        if let Some(sequence) = &want.sequence {
            let got_sequence = got.sequence.map_or(Value::Null, Value::from);
            if got_sequence != *sequence {
                fail!(self, "commit sequence {got_sequence}, want {sequence}");
            }
        }
        if want.schema_epoch.is_some_and(|e| e != got.schema_epoch) {
            fail!(
                self,
                "commit schema epoch {}, want {:?}",
                got.schema_epoch,
                want.schema_epoch
            );
        }
        if want
            .created_at
            .as_ref()
            .is_some_and(|at| *at != got.created_at)
        {
            fail!(
                self,
                "commit createdAt {:?}, want {:?}",
                got.created_at,
                want.created_at
            );
        }
        self.check_hash(&got.content_hash, &want.content_hash, &want.content_hash_of);
    }

    fn check_hash(&self, got: &str, want: &str, want_of: &str) {
        if !want.is_empty() && got != want {
            fail!(self, "content hash {got}, want {want}");
        }
        if !want_of.is_empty() {
            let Some(commit) = self.commits.get(want_of) else {
                fail!(self, "no commit is named {want_of:?}");
            };
            if got != commit.content_hash {
                fail!(
                    self,
                    "content hash {got}, want {want_of}'s, {}",
                    commit.content_hash
                );
            }
        }
    }

    /// Compares every kind of a tree with the expected rows: the same kinds,
    /// and per kind the same number of rows in the same order, each with the
    /// listed columns' values.
    fn check_tree(
        &self,
        what: &str,
        got: &superschematic_versiongraph_engine::Tree,
        want: &BTreeMap<String, Vec<PartialRow>>,
    ) {
        for (kind, rows) in got {
            if !want.contains_key(kind) {
                fail!(
                    self,
                    "{what} has {kind} rows {}, and the step expects none",
                    Value::Array(rows.clone())
                );
            }
        }
        for (kind, rows) in want {
            let empty = Vec::new();
            self.check_list(
                &format!("{what} {kind}"),
                got.get(kind).unwrap_or(&empty),
                rows,
            );
        }
    }

    /// Compares a list of JSON objects with expected ones: the same length,
    /// and each object with the listed members' values. A listed null also
    /// matches an absent member.
    fn check_list(&self, what: &str, got: &[Value], want: &[PartialRow]) {
        if got.len() != want.len() {
            fail!(
                self,
                "{what}: {}, want {}: {}",
                got.len(),
                want.len(),
                Value::Array(got.to_vec())
            );
        }
        for (i, (got, want)) in got.iter().zip(want).enumerate() {
            for (column, value) in want {
                match got.get(column) {
                    None if value.is_null() => {}
                    Some(have) if have == value => {}
                    have => fail!(
                        self,
                        "{what}[{i}].{column} is {have:?}, want {value} ({got})"
                    ),
                }
            }
        }
    }
}

/// Runs `f` in a transaction of `storage`.
async fn in_tx<T>(
    storage: &dyn Storage,
    f: impl for<'t> FnOnce(
        &'t mut (dyn Tx + '_),
    ) -> std::pin::Pin<
        Box<dyn std::future::Future<Output = Result<T, Error>> + Send + 't>,
    >,
) -> Result<T, Error> {
    let mut tx = storage.begin().await?;
    let result = f(&mut *tx).await;
    match result {
        Ok(value) => {
            tx.commit().await?;
            Ok(value)
        }
        Err(error) => {
            let _ = tx.rollback().await;
            Err(error)
        }
    }
}

/// An sql step's `sqlite` statement in Postgres's words, for the fixed
/// layout on Postgres: its numbered placeholders (`?1`) as `$1`; a JSON
/// member SQLite reads with `json_extract(data, '$.name')` as
/// `(CAST(data AS JSONB) ->> 'name')`; and a truth SQLite writes with
/// `CASE a = b WHEN 1 THEN 'true' WHEN 0 THEN 'false' END` as the boolean
/// cast to text, which Postgres writes `true` or `false`. The scenarios'
/// other `sqlite` statements are Postgres already.
fn postgres_words(sqlite: &str) -> String {
    let placeholders = regex::Regex::new(r"\?(\d+)").expect("a pattern");
    let members = regex::Regex::new(r"json_extract\((\w+), '\$\.(\w+)'\)").expect("a pattern");
    let truths = regex::Regex::new(r"CASE (\S+ = \S+) WHEN 1 THEN 'true' WHEN 0 THEN 'false' END")
        .expect("a pattern");
    let text = placeholders.replace_all(sqlite, "$$$1");
    let text = members.replace_all(&text, "(CAST($1 AS JSONB) ->> '$2')");
    truths.replace_all(&text, "CAST($1 AS TEXT)").into_owned()
}

fn to_rows<T: serde::Serialize>(values: &[T]) -> Vec<Value> {
    values
        .iter()
        .map(|v| serde_json::to_value(v).expect("serialize"))
        .collect()
}

fn scenario_files() -> Vec<std::path::PathBuf> {
    let dir = support::testdata().join("scenarios");
    let mut files: Vec<_> = fs::read_dir(&dir)
        .unwrap_or_else(|e| panic!("read {}: {e}", dir.display()))
        .map(|entry| entry.expect("directory entry").path())
        .filter(|path| path.extension().is_some_and(|ext| ext == "json"))
        .collect();
    files.sort();
    files
}

fn read_scenario(path: &std::path::Path, backend: &str) -> Scenario {
    let text = fs::read_to_string(path).expect("read a scenario");
    let scenario =
        parse_scenario(&text, backend).unwrap_or_else(|e| panic!("{}: {e}", path.display()));
    let stem = path
        .file_stem()
        .and_then(|s| s.to_str())
        .expect("a file name");
    assert_eq!(
        scenario.name,
        stem,
        "{}: the scenario's name is its file's",
        path.display()
    );
    scenario
}

/// Reads a scenario as the format says (runtime/versiongraph/README.md,
/// "Scenarios") for a runner of `backend`. It refuses an unknown member; a
/// scenario with no steps or no roots; a list of roots or backends that
/// holds a value other than a name or names one twice; an empty backends
/// list or one that names a backend no runner knows; a statement, on any
/// step, that is not an object of one string per backend or that names an
/// unknown backend; an sql step that runs on `backend` with no statement for
/// it; an `importPermission` that is not a name; an `at` that is not text;
/// and `permissions` that are not a list of text. A null `backends`,
/// `statement`, `importPermission`, `at` or `permissions` is none.
fn parse_scenario(text: &str, backend: &str) -> Result<Scenario, String> {
    let scenario: Scenario = serde_json::from_str(text).map_err(|e| e.to_string())?;
    if scenario.steps.is_empty() {
        return Err("a scenario has steps".to_owned());
    }
    let Some(roots) = &scenario.roots else {
        return Err("a scenario names its roots".to_owned());
    };
    if roots.is_empty() {
        return Err("a scenario names at least one root".to_owned());
    }
    if let Some(root) = repeated(roots) {
        return Err(format!("the scenario names root {root:?} twice"));
    }
    for (i, st) in scenario.steps.iter().enumerate() {
        check_step(st, backend).map_err(|e| format!("step {i} ({}): {e}", st.op))?;
    }
    Ok(scenario)
}

/// Checks a step's backends and statement.
fn check_step(st: &Step, backend: &str) -> Result<(), String> {
    if let Some(backends) = &st.backends {
        if backends.is_empty() {
            return Err("backends lists no backend".to_owned());
        }
        if let Some(name) = backends
            .iter()
            .find(|name| !KNOWN_BACKENDS.contains(&name.as_str()))
        {
            return Err(format!("backends lists unknown backend {name:?}"));
        }
        if let Some(name) = repeated(backends) {
            return Err(format!("backends lists {name:?} twice"));
        }
    }
    if let Some(name) = st
        .statement
        .iter()
        .flatten()
        .map(|(name, _)| name)
        .find(|name| !KNOWN_BACKENDS.contains(&name.as_str()))
    {
        return Err(format!("a statement for unknown backend {name:?}"));
    }
    let has_statement = st
        .statement
        .as_ref()
        .is_some_and(|statements| statements.contains_key(backend));
    if st.op == "sql" && st.runs_on(backend) && !has_statement {
        return Err(format!("the sql step has no {backend} statement"));
    }
    Ok(())
}

/// A name the list holds twice.
fn repeated(names: &[String]) -> Option<&String> {
    names
        .iter()
        .enumerate()
        .find(|(i, name)| names[..*i].contains(name))
        .map(|(_, name)| name)
}

/// Gives the runner's engines the scenario's import permission, seeds the
/// scenario's roots and runs each step that runs on the runner's backend, in
/// order.
async fn run_scenario(runner: &mut Runner, scenario: &Scenario) {
    runner.import(scenario.import_permission.as_deref());
    runner
        .seed(scenario.roots.as_deref().unwrap_or_default())
        .await;
    for (i, step) in scenario.steps.iter().enumerate() {
        if !step.runs_on(runner.backend) {
            continue;
        }
        runner.step = format!("{} step {i} ({})", scenario.name, step.op);
        runner.run(step).await;
    }
}

/// Every scenario file reads as the format says, for a runner of each
/// backend, whether or not a database is there to run it on.
#[test]
fn scenarios_read() {
    let files = scenario_files();
    assert!(!files.is_empty(), "no scenarios found");
    for backend in KNOWN_BACKENDS {
        for path in &files {
            read_scenario(path, backend);
        }
    }
}

/// Runs every scenario on one backend, each on a runner `open` gives its
/// descriptor and in a task of its own, so one that fails reports its step and the rest
/// still run; each database is dropped whatever happened.
async fn every_scenario<F, Opening>(backend: &'static str, open: F)
where
    F: Fn(String) -> Opening,
    Opening: std::future::Future<Output = Runner> + Send + 'static,
{
    let mut failures = Vec::new();
    let files = scenario_files();
    for path in &files {
        let scenario = read_scenario(path, backend);
        let name = scenario.name.clone();
        let opening = open(scenario.descriptor());
        let outcome = tokio::spawn(async move {
            let mut runner = opening.await;
            run_scenario(&mut runner, &scenario).await;
            if let Some(holder) = runner.take_holder() {
                let _ = holder.rollback().await;
            }
            scenario.steps.len()
        })
        .await;
        match outcome {
            Ok(steps) => eprintln!("scenario {name} on {backend}: ok ({steps} steps)"),
            Err(error) => {
                let message = match error.try_into_panic() {
                    Ok(panic) => panic
                        .downcast_ref::<String>()
                        .cloned()
                        .or_else(|| panic.downcast_ref::<&str>().map(|s| (*s).to_owned()))
                        .unwrap_or_else(|| "a panic".to_owned()),
                    Err(error) => error.to_string(),
                };
                eprintln!("scenario {name} on {backend}: FAILED: {message}");
                failures.push(format!("{name}: {message}"));
            }
        }
    }
    assert!(
        failures.is_empty(),
        "{} of {} scenarios failed on {backend}:\n{}",
        failures.len(),
        files.len(),
        failures.join("\n")
    );
}

/// Every scenario through the engine and the Postgres adapter, each in a
/// schema of its own.
#[tokio::test(flavor = "multi_thread")]
async fn scenarios() {
    let Some(dsn) = support::database("scenarios") else {
        return;
    };
    every_scenario(POSTGRES, |descriptor| {
        let dsn = dsn.clone();
        async move { Runner::new(&dsn, descriptor).await }
    })
    .await;
}

/// Every scenario through the engine and the SQLite adapter, each in an
/// in-memory database of its own.
#[cfg(feature = "rusqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn scenarios_on_sqlite() {
    every_scenario(SQLITE, Runner::sqlite).await;
}

/// The message of a panic's payload.
fn panic_message(panic: &(dyn std::any::Any + Send)) -> String {
    panic
        .downcast_ref::<String>()
        .cloned()
        .or_else(|| panic.downcast_ref::<&str>().map(|s| (*s).to_owned()))
        .unwrap_or_else(|| "a panic".to_owned())
}

/// Runs every scenario inside a host's transaction, each on a runner `open`
/// gives its descriptor, synchronously: no executor, each scenario polled once to its
/// end, each operation through `Engine::run_on`. One that fails reports its
/// step and the rest still run; each database is dropped whatever
/// happened. It returns how many scenarios ran.
fn every_scenario_inside(label: &str, open: impl Fn(String) -> Runner) -> usize {
    let mut failures = Vec::new();
    let files = scenario_files();
    for path in &files {
        let scenario = read_scenario(path, SQLITE);
        let outcome = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let mut runner = open(scenario.descriptor());
            ready(run_scenario(&mut runner, &scenario))
                .expect("a scenario inside a host's transaction is ready at its first poll");
            scenario.steps.len()
        }));
        match outcome {
            Ok(steps) => eprintln!("scenario {} on {label}: ok ({steps} steps)", scenario.name),
            Err(panic) => {
                let message = panic_message(panic.as_ref());
                eprintln!("scenario {} on {label}: FAILED: {message}", scenario.name);
                failures.push(format!("{}: {message}", scenario.name));
            }
        }
    }
    assert!(
        failures.is_empty(),
        "{} of {} scenarios failed on {label}:\n{}",
        failures.len(),
        files.len(),
        failures.join("\n")
    );
    files.len()
}

/// Every scenario through the fixed layout on SQLite, inside a host's
/// transaction over plain rusqlite, each in an in-memory database of its
/// own.
#[cfg(feature = "rusqlite")]
#[test]
fn scenarios_on_sqlite_inside_a_hosts_transaction() {
    let ran = every_scenario_inside(
        "sqlite inside a host's transaction",
        Runner::sqlite_inside_a_host,
    );
    assert_eq!(ran, scenario_files().len());
}

/// Every scenario through the fixed layout on Postgres, inside a host's
/// transaction over the synchronous `postgres` client, each in a schema of
/// its own.
#[test]
fn scenarios_on_the_fixed_layout_on_postgres_inside_a_hosts_transaction() {
    let Some(dsn) =
        support::database("scenarios_on_the_fixed_layout_on_postgres_inside_a_hosts_transaction")
    else {
        return;
    };
    let ran = every_scenario_inside(
        "the fixed layout on postgres inside a host's transaction",
        |descriptor| Runner::postgres_inside_a_host(&dsn, descriptor),
    );
    assert_eq!(ran, scenario_files().len());
}

/// A scenario of the given roots (raw JSON, or "" for none) and steps.
fn format_scenario(roots: &str, steps: &[&str]) -> String {
    let member = if roots.is_empty() {
        String::new()
    } else {
        format!(r#""roots": {roots}, "#)
    };
    format!(
        r#"{{"name": "format", "description": "", {member}"steps": [{}]}}"#,
        steps.join(", ")
    )
}

/// A scenario of the root Bread with an import permission (raw JSON) and one
/// step.
fn import_scenario(import_permission: &str, step: &str) -> String {
    format!(
        r#"{{"name": "format", "description": "", "roots": ["Bread"], "importPermission": {import_permission}, "steps": [{step}]}}"#
    )
}

/// Scenarios that each break one rule of the format are refused, with an
/// error that says which, and ones that keep them read.
#[test]
fn scenario_format() {
    const CREATE_PRIMARY: &str = r#"{"op": "createPrimary", "root": "Bread", "name": "main"}"#;
    let unknown_member = format!(
        r#"{{"name": "format", "description": "", "roots": ["Bread"], "backend": "postgres", "steps": [{CREATE_PRIMARY}]}}"#
    );
    // Each case's name, its text, and a part of the error it is refused
    // with ("" when it reads).
    let cases: Vec<(&str, String, &str)> = vec![
        (
            "a statement per backend",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": "SELECT 1", "sqlite": "SELECT 1"}}"#],
            ),
            "",
        ),
        (
            "a plain string statement",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": "SELECT 1"}"#],
            ),
            "a statement is an object of one statement per backend",
        ),
        (
            "a statement that is not text",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": 1}}"#],
            ),
            "a statement is an object of one statement per backend",
        ),
        (
            "an sql step without the runner's statement",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"sqlite": "SELECT 1"}}"#],
            ),
            "the sql step has no postgres statement",
        ),
        (
            "an sql step with no statement",
            format_scenario(r#"["Bread"]"#, &[r#"{"op": "sql"}"#]),
            "the sql step has no postgres statement",
        ),
        (
            "a null statement for the runner's backend",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": null}}"#],
            ),
            "a statement is an object of one statement per backend",
        ),
        (
            "a null statement on a step that is not sql",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "createPrimary", "root": "Bread", "name": "main", "statement": null}"#],
            ),
            "",
        ),
        (
            "a statement for an unknown backend on a step that is not sql",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "createPrimary", "root": "Bread", "name": "main", "statement": {"mysql": "x"}}"#,
                ],
            ),
            r#"a statement for unknown backend "mysql""#,
        ),
        (
            "a plain string statement on a step that is not sql",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "createPrimary", "root": "Bread", "name": "main", "statement": "x"}"#],
            ),
            "a statement is an object of one statement per backend",
        ),
        (
            "a statement for an unknown backend",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": "SELECT 1", "mysql": "SELECT 1"}}"#],
            ),
            r#"a statement for unknown backend "mysql""#,
        ),
        (
            "an sql step for another backend, without the runner's statement",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "backends": ["sqlite"], "statement": {"sqlite": "SELECT 1"}}"#],
            ),
            "",
        ),
        (
            "backends listing the runner's",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "createPrimary", "root": "Bread", "name": "main", "backends": ["sqlite", "postgres"]}"#,
                ],
            ),
            "",
        ),
        (
            "backends listing an unknown backend",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "createPrimary", "root": "Bread", "name": "main", "backends": ["postgres", "mysql"]}"#,
                ],
            ),
            r#"backends lists unknown backend "mysql""#,
        ),
        (
            "an empty backends",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "createPrimary", "root": "Bread", "name": "main", "backends": []}"#],
            ),
            "backends lists no backend",
        ),
        (
            "null backends",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "createPrimary", "root": "Bread", "name": "main", "backends": null}"#],
            ),
            "",
        ),
        (
            "backends listing a backend twice",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "createPrimary", "root": "Bread", "name": "main", "backends": ["postgres", "postgres"]}"#,
                ],
            ),
            r#"backends lists "postgres" twice"#,
        ),
        (
            "no roots",
            format_scenario("", &[CREATE_PRIMARY]),
            "a scenario names its roots",
        ),
        (
            "null roots",
            format_scenario("null", &[CREATE_PRIMARY]),
            "a scenario names its roots",
        ),
        (
            "empty roots",
            format_scenario("[]", &[CREATE_PRIMARY]),
            "a scenario names at least one root",
        ),
        (
            "a root named twice",
            format_scenario(r#"["Bread", "Soup", "Bread"]"#, &[CREATE_PRIMARY]),
            r#"the scenario names root "Bread" twice"#,
        ),
        (
            "a null root",
            format_scenario("[null]", &[CREATE_PRIMARY]),
            "roots lists null, not a name",
        ),
        (
            "no steps",
            format_scenario(r#"["Bread"]"#, &[]),
            "a scenario has steps",
        ),
        (
            "an unknown scenario member",
            unknown_member,
            "unknown field `backend`",
        ),
        (
            "an unknown step member",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "createPrimary", "root": "Bread", "name": "main", "backend": "postgres"}"#,
                ],
            ),
            "unknown field `backend`",
        ),
        (
            "an import permission, and a step's time and permissions",
            import_scenario(
                r#""recipes.import""#,
                r#"{"op": "commit", "ref": "main", "at": "2001-02-03T04:05:06Z", "permissions": ["recipes"], "expect": {"commit": {"createdAt": "2001-02-03T04:05:06Z"}}}"#,
            ),
            "",
        ),
        (
            "a time and no permissions, and permissions that list none",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "commit", "ref": "main", "at": ""}"#,
                    r#"{"op": "commit", "ref": "main", "permissions": []}"#,
                ],
            ),
            "",
        ),
        (
            "a null import permission, time and permissions",
            import_scenario(
                "null",
                r#"{"op": "commit", "ref": "main", "at": null, "permissions": null}"#,
            ),
            "",
        ),
        (
            "an empty import permission",
            import_scenario(r#""""#, CREATE_PRIMARY),
            "importPermission is a permission's name",
        ),
        (
            "an import permission that is not text",
            import_scenario(r#"["recipes"]"#, CREATE_PRIMARY),
            "importPermission is a permission's name",
        ),
        (
            "a time that is not text",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "commit", "ref": "main", "at": 981173106}"#],
            ),
            "at is text",
        ),
        (
            "permissions that are not a list",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "commit", "ref": "main", "permissions": "recipes"}"#],
            ),
            "permissions are a list of text",
        ),
        (
            "a permission that is not text",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "commit", "ref": "main", "permissions": ["recipes", 1]}"#],
            ),
            "permissions are a list of text",
        ),
    ];
    // The cases above are for a postgres runner; these, for a sqlite one.
    let sqlite_cases: Vec<(&str, String, &str)> = vec![
        (
            "a statement per backend, for a sqlite runner",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": "SELECT 1", "sqlite": "SELECT 1"}}"#],
            ),
            "",
        ),
        (
            "an sql step without a sqlite runner's statement",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": "SELECT 1"}}"#],
            ),
            "the sql step has no sqlite statement",
        ),
        (
            "an sql step with no statement, for a sqlite runner",
            format_scenario(r#"["Bread"]"#, &[r#"{"op": "sql"}"#]),
            "the sql step has no sqlite statement",
        ),
        (
            "a null statement for a sqlite runner's backend",
            format_scenario(
                r#"["Bread"]"#,
                &[r#"{"op": "sql", "statement": {"postgres": "SELECT 1", "sqlite": null}}"#],
            ),
            "a statement is an object of one statement per backend",
        ),
        (
            "an sql step for postgres alone, for a sqlite runner",
            format_scenario(
                r#"["Bread"]"#,
                &[
                    r#"{"op": "sql", "backends": ["postgres"], "statement": {"postgres": "SELECT 1"}}"#,
                ],
            ),
            "",
        ),
    ];
    let runs = cases
        .into_iter()
        .map(|case| (POSTGRES, case))
        .chain(sqlite_cases.into_iter().map(|case| (SQLITE, case)));
    let mut failures = Vec::new();
    for (backend, (name, text, refused)) in runs {
        match parse_scenario(&text, backend) {
            Ok(_) if refused.is_empty() => {}
            Ok(_) => failures.push(format!("{name}: read, want it refused with {refused:?}")),
            Err(error) if refused.is_empty() => failures.push(format!("{name}: refused: {error}")),
            Err(error) if !error.contains(refused) => {
                failures.push(format!("{name}: refused with {error:?}, want {refused:?}"))
            }
            Err(_) => {}
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

/// A scenario whose steps list their backends, for a runner of `backend`: a
/// save listed for the other backend alone is skipped and leaves no row, and
/// a save listed for both writes its row.
async fn backends_scenario(mut runner: Runner) {
    let other = if runner.backend == POSTGRES {
        SQLITE
    } else {
        POSTGRES
    };
    let skipped = format!(
        r#"{{"op": "save", "ref": "mix", "backends": ["{other}"], "edits": {{"step": {{"upsert": [{{"entity_key": "Mix", "position": 1, "instruction": "Mix", "timings": {{}}}}]}}}}}}"#
    );
    let scenario = parse_scenario(
        &format_scenario(
            r#"["Bread"]"#,
            &[
                r#"{"op": "createPrimary", "root": "Bread", "name": "main", "as": "main"}"#,
                r#"{"op": "branch", "from": "main", "name": "mix", "as": "mix"}"#,
                &skipped,
                r#"{"op": "rows", "ref": "mix", "kind": "step", "expect": {"rows": []}}"#,
                r#"{"op": "save", "ref": "mix", "backends": ["sqlite", "postgres"], "edits": {"step": {"upsert": [{"entity_key": "Rest", "position": 2, "instruction": "Rest", "timings": {}}]}}}"#,
                r#"{"op": "rows", "ref": "mix", "kind": "step", "expect": {"rows": [{"entity_key": "Rest"}]}}"#,
            ],
        ),
        runner.backend,
    )
    .expect("the scenario reads");
    run_scenario(&mut runner, &scenario).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn scenario_backends() {
    let Some(dsn) = support::database("scenario_backends") else {
        return;
    };
    backends_scenario(Runner::new(&dsn, support::descriptor()).await).await;
}

#[cfg(feature = "rusqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn scenario_backends_on_sqlite() {
    backends_scenario(Runner::sqlite(support::descriptor()).await).await;
}

/// Inside a host's transaction the runner runs the steps for `sqlite`, the
/// fixed layout's backend, on Postgres as on SQLite.
#[test]
fn scenario_backends_inside_a_hosts_transaction() {
    #[cfg(feature = "rusqlite")]
    ready(backends_scenario(Runner::sqlite_inside_a_host(
        support::descriptor(),
    )))
    .expect("ready at its first poll");
    if let Some(dsn) = support::database("scenario_backends_inside_a_hosts_transaction") {
        ready(backends_scenario(Runner::postgres_inside_a_host(
            &dsn,
            support::descriptor(),
        )))
        .expect("ready at its first poll");
    }
}

/// On SQLite a scenario's roots need no seeding, since the layout has no
/// root table, and an sql step runs its sqlite statement with its UUID
/// arguments in their canonical form, as the layout stores them.
#[cfg(feature = "rusqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn scenario_roots_and_sql_on_sqlite() {
    let scenario = parse_scenario(
        &format_scenario(
            r#"["Soup", "Pie"]"#,
            &[
                r#"{"op": "createPrimary", "root": "Soup", "name": "main", "as": "soup"}"#,
                r#"{"op": "createPrimary", "root": "Pie", "name": "main"}"#,
                r#"{"op": "sql", "statement": {"postgres": "SELECT 1", "sqlite": "SELECT name, CASE root_id WHEN ?1 THEN 'Soup' ELSE root_id END AS root, CASE id WHEN ?2 THEN 'soup' ELSE 'other' END AS ref FROM graph_ref ORDER BY root"},
                  "args": [{"uuid": "Soup"}, {"ref": "soup"}],
                  "expect": {"rows": [{"name": "main", "root": "Pie", "ref": "other"}, {"name": "main", "root": "Soup", "ref": "soup"}]}}"#,
            ],
        ),
        SQLITE,
    )
    .expect("the scenario reads");
    let mut runner = Runner::sqlite(support::descriptor()).await;
    run_scenario(&mut runner, &scenario).await;
    // A column that is not text or NULL is refused.
    let refused = parse_scenario(
        &format_scenario(
            r#"["Bread"]"#,
            &[r#"{"op": "sql", "statement": {"postgres": "SELECT 1", "sqlite": "SELECT 1 AS one"}, "expect": {"rows": [{"one": "1"}]}}"#],
        ),
        SQLITE,
    )
    .expect("the scenario reads");
    let outcome = tokio::spawn(async move {
        let mut runner = Runner::sqlite(support::descriptor()).await;
        run_scenario(&mut runner, &refused).await;
    })
    .await;
    let message = outcome
        .expect_err("an integer column is refused")
        .into_panic()
        .downcast::<String>()
        .map(|message| *message)
        .unwrap_or_default();
    assert!(
        message.contains("column one is Integer, not text"),
        "{message}"
    );
}

/// A scenario of two roots: each has the recipe row the seeding sql steps
/// gave it (its id, its name as the title and the default actor as its
/// creator) and no other root has one, so a primary line of a root the
/// scenario does not name fails on the foreign key from
/// recipe_ref.root_id.
#[tokio::test(flavor = "multi_thread")]
async fn scenario_roots() {
    let Some(dsn) = support::database("scenario_roots") else {
        return;
    };
    let scenario = parse_scenario(
        &format_scenario(
            r#"["Soup", "Pie"]"#,
            &[
                r#"{"op": "sql", "statement": {"postgres": "SELECT title, CASE id WHEN $1::uuid THEN 'Soup' WHEN $2::uuid THEN 'Pie' ELSE id::text END AS id, CASE created_by WHEN $3::uuid THEN 'Cook' ELSE created_by::text END AS created_by FROM recipe ORDER BY title"},
                  "args": [{"uuid": "Soup"}, {"uuid": "Pie"}, {"uuid": "Cook"}],
                  "expect": {"rows": [{"title": "Pie", "id": "Pie", "created_by": "Cook"}, {"title": "Soup", "id": "Soup", "created_by": "Cook"}]}}"#,
                r#"{"op": "createPrimary", "root": "Soup", "name": "main"}"#,
                r#"{"op": "createPrimary", "root": "Pie", "name": "main"}"#,
            ],
        ),
        POSTGRES,
    )
    .expect("the scenario reads");
    let mut runner = Runner::new(&dsn, support::descriptor()).await;
    run_scenario(&mut runner, &scenario).await;
    match runner
        .engine
        .create_primary(support::DEFAULT_ACTOR, "Bread", "main")
        .await
    {
        Err(error) if error.to_string().contains("SQLSTATE 23503") => {}
        other => panic!(
            "a primary line of a root the scenario does not name: {:?}, want a foreign key violation",
            other.map(|r| r.id)
        ),
    }
}
