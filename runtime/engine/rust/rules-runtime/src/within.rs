//! A request inside a transaction the host opened (#1325): a compiled
//! server that serves runtime mode over its own database writes a row of
//! its own and a row of a published type together, or neither.
//!
//! [`Runtime::request_within`] answers a request over the transaction the
//! host hands it, the `&rusqlite::Connection` or the
//! `&tokio_postgres::Transaction` a generated Rust repository is opened
//! over, and commits nothing. What the request did not write it says in
//! [`Within::response`], and what runs after it is held in
//! [`Within::after`], which the host gives back once it has committed:
//!
//! ```no_run
//! use serde_json::json;
//! use superschematic_rules::Caller;
//! use superschematic_rules_runtime::{HostTransaction, Runtime};
//!
//! # fn main() -> Result<(), Box<dyn std::error::Error>> {
//! let mut runtime = Runtime::open("shop.db")?;
//! let mut database = rusqlite::Connection::open("shop.db")?;
//! database.execute_batch("PRAGMA foreign_keys = ON")?;
//! let me = Caller::new("alice", Vec::<String>::new());
//!
//! let transaction =
//!     database.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
//! transaction.execute("INSERT INTO invoice (id, total) VALUES ('i1', 120)", [])?;
//! let within = runtime.answer_within(
//!     HostTransaction::Sqlite(&transaction),
//!     "",
//!     &me,
//!     &json!({"kind": "create", "type": "Order", "data": {"title": "Desk"}}),
//! )?;
//! // A refusal here drops the transaction, which rolls the invoice back.
//! let order = within.response?;
//! transaction.commit()?;
//! runtime.committed(within.after)?;
//! # Ok(())
//! # }
//! ```
//!
//! # What holds
//!
//! The request is one savepoint of the transaction. One that is refused,
//! or that stops at an error or a panic, leaves the transaction usable and
//! nothing of itself in it, so the host may go on and commit its own rows
//! alone. What a refused request writes on its own, a deadline's spend, it
//! writes here too, and the host's commit keeps it.
//!
//! It takes the lock every request of the runtime's takes, in the host's
//! transaction and to its end: on Postgres the advisory lock, on SQLite the
//! file's write lock, which the host holds already. So no other request
//! and no publish runs between the request and the host's commit, and
//! several requests in one transaction see each other's rows and the
//! host's.
//!
//! # What the host keeps to
//!
//! - The transaction is on the namespace's own database. Another one is
//!   refused.
//! - On SQLite the transaction holds the write lock, as `BEGIN IMMEDIATE`
//!   takes it, and the connection enforces foreign keys. On Postgres it is
//!   `READ COMMITTED`: a snapshot taken before the lock would hide what
//!   another request committed while this one waited.
//! - A Postgres request blocks the thread it is called on, which must be
//!   one of a multi-threaded tokio runtime's, outside a `LocalSet`, and the
//!   connection must be driven by a task of its own, as a pool's is: one
//!   joined to the calling task would never answer.
//! - [`Runtime::committed`] comes after the commit, since what it runs
//!   waits for the lock the transaction holds. A host that rolls back drops
//!   [`After`].
//! - The runtime serves nothing else for the host between the transaction's
//!   first request and its commit: a [`Runtime::request`] or a publish
//!   there waits for a lock that the same thread holds. A host that shares
//!   the runtime (`server::Shared`) locks it before it opens the
//!   transaction and lets it go after the commit, so that no other thread
//!   holds the runtime while it waits for the transaction.

use serde_json::{Map, Value};
use superschematic_rules::{Caller, Refusal};
use superschematic_rules_handler::access::{Action, Question};
use superschematic_rules_handler::{Context, HostSignal, RanDue, Request};

use crate::conn::{self, Conn};
use crate::db::Db;
use crate::http::refuse_publish;
use crate::orm::Asking;
use crate::requests::{nothing_published, FeatureRequest, Step};
use crate::store::RuntimeStore;
use crate::values::{internal, Dialect};
use crate::{Drain, Runtime};

/// The class of the refusal of a transaction no request may run in: the
/// host's mistake, and no caller's.
const HOST_TRANSACTION_ERROR: &str = "HostTransactionError";

fn misused(text: impl std::fmt::Display) -> Refusal {
    Refusal {
        class: HOST_TRANSACTION_ERROR.to_owned(),
        ..internal(text)
    }
}

/// A transaction the host opened on a runtime database, and commits or
/// rolls back itself.
#[derive(Clone, Copy)]
pub enum HostTransaction<'t> {
    /// A SQLite connection inside `BEGIN IMMEDIATE`: a
    /// `rusqlite::Transaction` is one too.
    Sqlite(&'t rusqlite::Connection),
    /// A Postgres transaction, as a pool's client and the generated ORM
    /// hand one out.
    #[cfg(feature = "postgres")]
    Postgres(&'t tokio_postgres::Transaction<'t>),
}

/// What a request inside the host's transaction came to.
#[derive(Debug)]
#[must_use = "the response may be a refusal, and what runs after the commit is in `after`"]
pub struct Within {
    /// The answer, or why the request was refused: nothing of a refused
    /// request is in the transaction, but for what one writes on its own (a
    /// deadline's spend).
    pub response: Result<Value, Refusal>,
    /// What the host gives [`Runtime::committed`] once it has committed.
    pub after: After,
}

/// What runs once the host has committed: the signals the request sent and
/// the queues it may have filled. Dropped, nothing of it runs, which is
/// what a host that rolled back wants; one that committed and dropped it
/// leaves the queues to the next request or to [`Runtime::run_due`], and
/// its signals reach no stream.
#[derive(Debug)]
#[must_use = "give it to Runtime::committed after the commit, or drop it after a rollback"]
pub struct After {
    namespace: String,
    wrote: bool,
    signals: Vec<HostSignal>,
}

impl Runtime {
    /// Serves one of the handler's requests in `namespace` as the caller,
    /// inside a transaction the host opened on the namespace's database.
    /// It commits nothing, and runs nothing that a request runs after
    /// itself until [`Runtime::committed`]. An empty `namespace` is the
    /// primary one. The crate's module on it says what holds and what the
    /// host keeps to.
    ///
    /// # Errors
    ///
    /// A transaction no request may run in, a database that failed or a
    /// publish in progress. Nothing of the request is in the transaction
    /// then, which the host may go on with. A request the runtime refuses
    /// is [`Within::response`]'s.
    pub fn request_within(
        &mut self,
        transaction: HostTransaction<'_>,
        namespace: &str,
        caller: &Caller,
        request: &Request,
    ) -> Result<Within, Refusal> {
        refuse_publish(request)?;
        self.inside(transaction, namespace, |runtime, namespace, store| {
            let context = Context::new(
                caller.clone(),
                (runtime.clock)(),
                uuid::Uuid::new_v4().to_string(),
                uuid::Uuid::new_v4().as_u128(),
            )
            .with_namespace(namespace.to_owned());
            let published = runtime.serves().serve(store, request, &context)?;
            Ok(Within {
                response: published.response,
                after: After {
                    namespace: namespace.to_owned(),
                    wrote: published.wrote,
                    signals: published.signals,
                },
            })
        })
    }

    /// [`Runtime::request_within`] of a request in its JSON form, as
    /// [`Runtime::answer`] takes one: the handler's, a search, and those of
    /// a row's references and files. A plan and a publish are refused, for
    /// a publish is a migration of its own, and so is a request that asks
    /// the bucket (`download`, `beginUpload`, `completeUpload`), which no
    /// transaction waits for.
    ///
    /// # Errors
    ///
    /// As [`Runtime::request_within`]'s, and a request that is none.
    pub fn answer_within(
        &mut self,
        transaction: HostTransaction<'_>,
        namespace: &str,
        caller: &Caller,
        request: &Value,
    ) -> Result<Within, Refusal> {
        let kind = request.get("kind").and_then(Value::as_str);
        if let Some(kind @ ("plan" | "publish")) = kind {
            return Err(Refusal::invalid_argument(format!(
                "a {kind} runs in no transaction of the host's: it migrates the database in transactions of its own"
            )));
        }
        let Some(feature) = FeatureRequest::of(request)? else {
            let request: Request = serde_json::from_value(request.clone())
                .map_err(|error| Refusal::invalid_argument(format!("not a request: {error}")))?;
            return self.request_within(transaction, namespace, caller, &request);
        };
        if feature.asks_bucket() {
            return Err(Refusal::invalid_argument(format!(
                "{} asks the bucket, and a transaction of the host's would wait for it: make the request on its own",
                kind.unwrap_or_default()
            )));
        }
        self.inside(transaction, namespace, |runtime, namespace, store| {
            let response = runtime.feature_within(namespace, caller, &feature, store)?;
            Ok(Within {
                response,
                after: After {
                    namespace: namespace.to_owned(),
                    wrote: false,
                    signals: Vec::new(),
                },
            })
        })
    }

    /// Serves a feature's request over a store in the host's transaction,
    /// in which a refusal is the request's own.
    fn feature_within(
        &self,
        namespace: &str,
        caller: &Caller,
        request: &FeatureRequest,
        store: &mut RuntimeStore<HostConn<'_>>,
    ) -> Result<Result<Value, Refusal>, Refusal> {
        if let Err(refusal) = self.admit_feature(namespace, caller, request) {
            return Ok(Err(refusal));
        }
        let may_read = |name: &str| {
            self.policy.allows(
                &Question::new(caller, Action::Read, name).in_namespace(namespace.to_owned()),
                self.core.matcher(),
            )
        };
        let asking = Asking::new(caller, &may_read);
        match request.step(store, &asking, None)? {
            Ok(Step::Answer(answer)) => Ok(Ok(answer)),
            Ok(Step::Bucket(_)) => Err(internal(
                "a request that asks the bucket was served inside a transaction",
            )),
            Err(refusal) => Ok(Err(refusal)),
        }
    }

    /// What a request inside a transaction runs after itself, once the host
    /// has committed: hands its signals to the streams that deliver them,
    /// wakes the event streams, and, unless the host drains when asked,
    /// runs the queues as after any request. Before the commit it would
    /// wait for the transaction's own lock.
    ///
    /// # Errors
    ///
    /// A failure of the queues' work alone: what the host committed stands,
    /// its signals are sent, and the next request, or [`Runtime::run_due`],
    /// takes the work that is left.
    pub fn committed(&mut self, after: After) -> Result<Vec<RanDue>, Refusal> {
        self.announce(after.wrote, &after.signals);
        if self.drain != Drain::AfterEachRequest {
            return Ok(Vec::new());
        }
        // The runtime's own client of Postgres blocks too, and the host
        // calls this where it committed, on an async worker.
        #[cfg(feature = "postgres")]
        if self.dialect_of(&after.namespace) == Some(Dialect::Postgres) {
            return off_worker(|| self.after_request(&after.namespace));
        }
        self.after_request(&after.namespace)
    }

    #[cfg(feature = "postgres")]
    fn dialect_of(&self, namespace: &str) -> Option<Dialect> {
        self.store_for_ref(namespace).map(RuntimeStore::dialect)
    }

    /// Runs `work` over a store of the namespace's types in the host's
    /// transaction, once the transaction is one a request may run in and
    /// holds the runtime's lock.
    fn inside(
        &mut self,
        transaction: HostTransaction<'_>,
        namespace: &str,
        work: impl FnOnce(&Self, &str, &mut RuntimeStore<HostConn<'_>>) -> Result<Within, Refusal>,
    ) -> Result<Within, Refusal> {
        let namespace = self.effective_namespace(namespace).to_owned();
        let run = |on: On<'_>| {
            let Some(own) = self.store_for_mut(&namespace, false)? else {
                return Err(nothing_published(&namespace));
            };
            let host = HostConn::enter(on, &mut own.db, &namespace)?;
            let mut store = own.over_host(host);
            let done = work(self, &namespace, &mut store);
            store.db.still_open(done)
        };
        match transaction {
            HostTransaction::Sqlite(conn) => run(On::Sqlite(conn)),
            #[cfg(feature = "postgres")]
            HostTransaction::Postgres(transaction) => {
                let runtime = blocking_runtime()?;
                tokio::task::block_in_place(|| {
                    run(On::Postgres {
                        transaction,
                        runtime,
                    })
                })
            }
        }
    }
}

/// The tokio runtime a Postgres request blocks a thread of. One with a
/// single thread is refused: blocking it would stop the connection the
/// request waits for.
#[cfg(feature = "postgres")]
fn blocking_runtime() -> Result<tokio::runtime::Handle, Refusal> {
    let runtime = tokio::runtime::Handle::try_current().map_err(|_| {
        misused("a request inside a Postgres transaction runs on the tokio runtime that drives its connection, and none runs here")
    })?;
    if runtime.runtime_flavor() != tokio::runtime::RuntimeFlavor::MultiThread {
        return Err(misused(
            "a request inside a Postgres transaction blocks its thread until the database answers, and a current-thread tokio runtime has no other to drive the connection: use a multi-threaded one (#[tokio::main], or flavor = \"multi_thread\" in a test)",
        ));
    }
    Ok(runtime)
}

/// Runs work that blocks, off the async worker when it is called on one.
#[cfg(feature = "postgres")]
fn off_worker<T>(work: impl FnOnce() -> T) -> T {
    match tokio::runtime::Handle::try_current() {
        Ok(runtime) if runtime.runtime_flavor() == tokio::runtime::RuntimeFlavor::MultiThread => {
            tokio::task::block_in_place(work)
        }
        _ => work(),
    }
}

/// The host's client.
enum On<'t> {
    Sqlite(&'t rusqlite::Connection),
    #[cfg(feature = "postgres")]
    Postgres {
        transaction: &'t tokio_postgres::Transaction<'t>,
        runtime: tokio::runtime::Handle,
    },
}

/// A host's transaction as a store's connection, in which a request's own
/// transaction is a savepoint.
pub(crate) struct HostConn<'t> {
    on: On<'t>,
    /// Whether the request's savepoint is open.
    open: bool,
    /// Why the database ended the host's transaction, once it has.
    lost: Option<String>,
}

impl<'t> HostConn<'t> {
    fn over(on: On<'t>) -> Self {
        HostConn {
            on,
            open: false,
            lost: None,
        }
    }

    /// Holds the host to a transaction a request may run in, and takes the
    /// runtime's lock in it.
    fn enter(on: On<'t>, own: &mut Conn, namespace: &str) -> Result<Self, Refusal> {
        match (&on, own) {
            (On::Sqlite(host), Conn::Sqlite(own)) => {
                enter_sqlite(host, own.connection(), namespace)?;
            }
            #[cfg(feature = "postgres")]
            (On::Postgres { .. }, Conn::Postgres(own)) => {
                let mut host = HostConn::over(on);
                host.enter_postgres(own, namespace)?;
                return Ok(host);
            }
            #[cfg(feature = "postgres")]
            (On::Sqlite(_), Conn::Postgres(_)) => {
                return Err(misused(format!(
                    "the transaction is SQLite's, and {namespace} is served from Postgres"
                )));
            }
            #[cfg(feature = "postgres")]
            (On::Postgres { .. }, Conn::Sqlite(_)) => {
                return Err(misused(format!(
                    "the transaction is Postgres's, and {namespace} is served from a SQLite file"
                )));
            }
        }
        Ok(HostConn::over(on))
    }

    /// Checks the transaction, then takes the advisory lock a request and a
    /// publish take, to the transaction's end.
    #[cfg(feature = "postgres")]
    fn enter_postgres(&mut self, own: &mut conn::PgConn, namespace: &str) -> Result<(), Refusal> {
        let rows = self.query(
            "SELECT current_setting('transaction_read_only') AS read_only, current_setting('transaction_isolation') AS isolation, current_database()::text AS database, current_schema()::text AS schema",
            &[],
        )?;
        let settings = rows.into_iter().next().unwrap_or_default();
        let setting = |name: &str| settings.get(name).and_then(Value::as_str).unwrap_or("none");
        if setting("read_only") != "off" {
            return Err(misused(
                "the host's Postgres transaction is read only, and a request takes the runtime's lock and may write",
            ));
        }
        if setting("isolation") != "read committed" {
            return Err(misused(format!(
                "the host's Postgres transaction is {}: a request inside one needs READ COMMITTED, since a snapshot taken before the runtime's lock hides what another request committed while this one waited",
                setting("isolation")
            )));
        }
        let (database, schema) = own.place()?;
        if (setting("database"), setting("schema")) != (database, schema) {
            return Err(misused(format!(
                "the transaction is on database {} and schema {}, and {namespace} is served from database {database} and schema {schema}",
                setting("database"),
                setting("schema")
            )));
        }
        // In a savepoint, so a wait that fails (a lock_timeout, a deadlock)
        // leaves the host's transaction usable, and released, so the lock
        // is the transaction's: a savepoint rolled back gives up the locks
        // taken in it, which the request's own may be.
        self.batch("SAVEPOINT runtime_within")?;
        self.open = true;
        let locked = self.batch(&format!(
            "SELECT pg_advisory_xact_lock({})",
            conn::pg::LOCK_KEY
        ));
        match locked {
            Ok(()) => self.commit(),
            Err(refusal) => {
                self.rollback()?;
                Err(refusal)
            }
        }
    }

    /// Whether the database has ended the host's transaction by itself, as
    /// SQLite does when a disk is full or fails.
    fn ended(&self) -> bool {
        match &self.on {
            On::Sqlite(conn) => conn.is_autocommit(),
            #[cfg(feature = "postgres")]
            On::Postgres { .. } => false,
        }
    }

    /// Keeps why a statement failed that took the host's transaction with
    /// it: every statement after it says only that nothing is open.
    fn heard<T>(&mut self, answer: Result<T, Refusal>) -> Result<T, Refusal> {
        if let Err(refusal) = &answer {
            if self.lost.is_none() && self.ended() {
                self.lost = Some(refusal.message.clone());
            }
        }
        answer
    }

    /// What a request came to, where the host still has its transaction.
    fn still_open(&self, done: Result<Within, Refusal>) -> Result<Within, Refusal> {
        if !self.ended() {
            return done;
        }
        Err(misused(format!(
            "SQLite rolled the host's transaction back, and nothing of it stands: {}",
            self.lost.as_deref().unwrap_or("it said nothing of why")
        )))
    }
}

/// Holds a SQLite connection to what a request needs of the transaction it
/// is in, and gives it the functions a list's filter calls.
fn enter_sqlite(
    host: &rusqlite::Connection,
    own: &rusqlite::Connection,
    namespace: &str,
) -> Result<(), Refusal> {
    let failed = conn::sqlite_failed;
    if host.is_readonly(rusqlite::MAIN_DB).map_err(failed)? {
        return Err(misused(
            "the host's SQLite connection is read only, and a request takes the file's write lock and may write",
        ));
    }
    if host.is_autocommit() {
        return Err(misused(
            "the host's SQLite connection is in no transaction: open one with BEGIN IMMEDIATE (rusqlite's TransactionBehavior::Immediate)",
        ));
    }
    if host
        .transaction_state(Some(rusqlite::MAIN_DB))
        .map_err(failed)?
        != rusqlite::TransactionState::Write
    {
        return Err(misused(
            "the host's SQLite transaction does not hold the file's write lock, so another request may write between its reads and this one: open it with BEGIN IMMEDIATE (rusqlite's TransactionBehavior::Immediate)",
        ));
    }
    if host.path() != own.path() {
        let shown = |conn: &rusqlite::Connection| match conn.path() {
            Some(path) if !path.is_empty() => path.to_owned(),
            _ => "a database in memory".to_owned(),
        };
        return Err(misused(format!(
            "the transaction is on {}, and {namespace} is served from {}",
            shown(host),
            shown(own)
        )));
    }
    let enforced: i64 = host
        .pragma_query_value(None, "foreign_keys", |row| row.get(0))
        .map_err(failed)?;
    if enforced != 1 {
        return Err(misused(
            "the host's SQLite connection enforces no foreign key, and a published table's deletes cascade by them: run PRAGMA foreign_keys = ON as it opens, since SQLite ignores it inside a transaction",
        ));
    }
    // Registered once a connection: registering again would fail while a
    // statement of the host's runs.
    if !conn::has_functions(host) {
        conn::register_functions(host).map_err(failed)?;
    }
    Ok(())
}

impl Db for HostConn<'_> {
    fn dialect(&self) -> Dialect {
        match &self.on {
            On::Sqlite(_) => Dialect::Sqlite,
            #[cfg(feature = "postgres")]
            On::Postgres { .. } => Dialect::Postgres,
        }
    }

    fn batch(&mut self, sql: &str) -> Result<(), Refusal> {
        match &self.on {
            On::Sqlite(conn) => {
                let done = conn.execute_batch(sql).map_err(conn::sqlite_failed);
                self.heard(done)
            }
            #[cfg(feature = "postgres")]
            On::Postgres {
                transaction,
                runtime,
            } => runtime
                .block_on(transaction.batch_execute(sql))
                .map_err(conn::pg::failed),
        }
    }

    fn query(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Map<String, Value>>, Refusal> {
        match &self.on {
            On::Sqlite(conn) => {
                let answer = conn::sqlite_query(conn, sql, params);
                self.heard(answer)
            }
            #[cfg(feature = "postgres")]
            On::Postgres {
                transaction,
                runtime,
            } => {
                let texts = conn::pg::texts(params);
                let rows = runtime
                    .block_on(transaction.query_typed(
                        &conn::pg::as_objects(sql),
                        &superschematic_engine_pg::inferred(&texts),
                    ))
                    .map_err(conn::pg::failed)?;
                conn::pg::objects_of(&rows)
            }
        }
    }

    fn cells(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Vec<Value>>, Refusal> {
        match &self.on {
            On::Sqlite(conn) => {
                let answer = conn::sqlite_cells(conn, sql, params);
                self.heard(answer)
            }
            #[cfg(feature = "postgres")]
            On::Postgres {
                transaction,
                runtime,
            } => {
                let texts = conn::pg::texts(params);
                let rows = runtime
                    .block_on(
                        transaction.query_typed(sql, &superschematic_engine_pg::inferred(&texts)),
                    )
                    .map_err(conn::pg::failed)?;
                conn::pg::cells_of(&rows)
            }
        }
    }

    fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64, Refusal> {
        match &self.on {
            On::Sqlite(conn) => {
                let answer = conn::sqlite_execute(conn, sql, params);
                self.heard(answer)
            }
            #[cfg(feature = "postgres")]
            On::Postgres {
                transaction,
                runtime,
            } => {
                let texts = conn::pg::texts(params);
                runtime
                    .block_on(
                        transaction.execute_typed(sql, &superschematic_engine_pg::inferred(&texts)),
                    )
                    .map_err(conn::pg::failed)
            }
        }
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        self.batch("SAVEPOINT runtime_within")?;
        self.open = true;
        Ok(())
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        self.batch("RELEASE SAVEPOINT runtime_within")?;
        self.open = false;
        Ok(())
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        self.open = false;
        if self.ended() {
            return Ok(());
        }
        self.batch("ROLLBACK TO SAVEPOINT runtime_within; RELEASE SAVEPOINT runtime_within")
    }

    fn has_table(&mut self, table: &str) -> Result<bool, Refusal> {
        match &self.on {
            On::Sqlite(conn) => conn::sqlite_has_table(conn, table),
            #[cfg(feature = "postgres")]
            On::Postgres { .. } => conn::pg::has_table(self, table),
        }
    }
}

/// A request that stopped with its savepoint open, at a panic or at a
/// release that failed, takes back what it wrote.
impl Drop for HostConn<'_> {
    fn drop(&mut self) {
        if self.open {
            // The host learns of a transaction that is lost from its own
            // next statement.
            let _ = self.rollback();
        }
    }
}
