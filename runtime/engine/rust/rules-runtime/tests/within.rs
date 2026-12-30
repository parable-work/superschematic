//! A request inside a transaction the host opened (#1325), on a SQLite file
//! and, with `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`, in a Postgres
//! database of the test's own: the host's row and a published type's row
//! stand together or not at all, and nothing a request runs after itself
//! runs before the host's commit. The host's connection is its own, as a
//! compiled server's pool or file is, of the clients the generated Rust
//! ORM is opened over.

mod common;

use std::panic::{catch_unwind, AssertUnwindSafe};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc::{channel, RecvTimeoutError};
use std::sync::Arc;
use std::time::Duration;

use serde_json::{json, Map, Value};
use superschematic_rules::formulas::{FormulaError, FormulaRunner};
use superschematic_rules::{Code, Refusal};
use superschematic_rules_handler::http::HttpRequest;
use superschematic_rules_handler::Policy;
use superschematic_rules_runtime::{
    hub, Binaries, Drain, HostTransaction, Publish, Runtime, Served, Within,
};

use common::{ask, binaries, caller, create, host, key, ok, scalars, skipped, Clock, Open};

/// A compiled server's own connection to the database a runtime serves.
enum Host {
    Sqlite(rusqlite::Connection),
    /// With one worker, which the connection is driven on.
    #[cfg(feature = "postgres")]
    Postgres(tokio::runtime::Runtime, tokio_postgres::Client),
}

/// A transaction of the host's.
#[derive(Clone, Copy)]
enum Tx<'t> {
    Sqlite(&'t rusqlite::Connection),
    #[cfg(feature = "postgres")]
    Postgres(&'t tokio_postgres::Transaction<'t>),
}

/// How a transaction of the host's ends.
#[derive(Clone, Copy, Debug, PartialEq)]
enum End {
    Commit,
    Rollback,
}

impl<'t> Tx<'t> {
    fn handed(self) -> HostTransaction<'t> {
        match self {
            Tx::Sqlite(conn) => HostTransaction::Sqlite(conn),
            #[cfg(feature = "postgres")]
            Tx::Postgres(transaction) => HostTransaction::Postgres(transaction),
        }
    }

    fn execute(self, sql: &str) {
        match self {
            Tx::Sqlite(conn) => conn.execute_batch(sql).expect("the host's statement"),
            #[cfg(feature = "postgres")]
            Tx::Postgres(transaction) => tokio::task::block_in_place(|| {
                tokio::runtime::Handle::current()
                    .block_on(transaction.batch_execute(sql))
                    .expect("the host's statement");
            }),
        }
    }

    fn count(self, sql: &str) -> i64 {
        match self {
            Tx::Sqlite(conn) => conn
                .query_row(sql, [], |row| row.get(0))
                .expect("the host's count"),
            #[cfg(feature = "postgres")]
            Tx::Postgres(transaction) => tokio::task::block_in_place(|| {
                tokio::runtime::Handle::current()
                    .block_on(transaction.query_one(sql, &[]))
                    .expect("the host's count")
                    .get(0)
            }),
        }
    }

    /// Writes a row of the host's own table.
    fn note(self, id: &str) {
        self.execute(&format!("INSERT INTO ledger (id) VALUES ('{id}')"));
    }

    fn notes(self) -> i64 {
        self.count("SELECT count(*) FROM ledger")
    }

    /// A request in this transaction, as the scenarios' caller.
    fn answers(self, runtime: &mut Runtime, request: &Value) -> Result<Within, Refusal> {
        runtime.answer_within(self.handed(), "", &caller(), request)
    }

    /// A request the runtime answers in this transaction.
    fn does(self, runtime: &mut Runtime, request: &Value) -> Within {
        let within = self
            .answers(runtime, request)
            .unwrap_or_else(|refusal| panic!("{request} stopped: {refusal:?}"));
        if let Err(refusal) = &within.response {
            panic!("{request} was refused: {refusal:?}");
        }
        within
    }
}

impl Host {
    /// Opens the host's connection, and makes its own table on it.
    fn with_ledger(mut self) -> Self {
        self.commits(|tx| tx.execute("CREATE TABLE ledger (id TEXT PRIMARY KEY)"));
        self
    }

    /// Runs `work` in a transaction of the host's, which ends as it says.
    fn transact<T>(&mut self, work: impl FnOnce(Tx<'_>) -> (T, End)) -> T {
        match self {
            Host::Sqlite(conn) => {
                let transaction = conn
                    .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
                    .expect("the host's transaction");
                let (done, end) = work(Tx::Sqlite(&transaction));
                match end {
                    End::Commit => transaction.commit(),
                    End::Rollback => transaction.rollback(),
                }
                .unwrap_or_else(|error| panic!("the host's {end:?}: {error}"));
                done
            }
            #[cfg(feature = "postgres")]
            Host::Postgres(runtime, client) => runtime.block_on(async {
                let transaction = client.transaction().await.expect("the host's transaction");
                let (done, end) = work(Tx::Postgres(&transaction));
                match end {
                    End::Commit => transaction.commit().await,
                    End::Rollback => transaction.rollback().await,
                }
                .unwrap_or_else(|error| panic!("the host's {end:?}: {error}"));
                done
            }),
        }
    }

    fn commits<T>(&mut self, work: impl FnOnce(Tx<'_>) -> T) -> T {
        self.transact(|tx| (work(tx), End::Commit))
    }

    fn rolls_back<T>(&mut self, work: impl FnOnce(Tx<'_>) -> T) -> T {
        self.transact(|tx| (work(tx), End::Rollback))
    }

    /// What is committed, read outside the runtime.
    fn count(&mut self, sql: &str) -> i64 {
        self.rolls_back(|tx| tx.count(sql))
    }

    fn notes(&mut self) -> i64 {
        self.rolls_back(|tx| tx.notes())
    }
}

/// A desk: projects of a unique name, and tickets whose Workflow hears each
/// change, whose first answer is due in an hour, and whose Comments send
/// signals, beside invoices numbered in turn.
fn desk() -> Value {
    let text = |name: &str| json!({"name": name, "typeRef": {"name": "string"}, "required": true});
    json!({"name": "desk-db", "kind": "DB", "scalars": scalars(), "types": {
        "Project": {"name": "Project", "role": "DBTable", "fields": [
            key(), {"name": "name", "typeRef": {"name": "string"}, "required": true, "unique": true}]},
        "Task": {"name": "Task", "role": "DBTable", "fields": [
            key(), text("title"),
            {"name": "project", "typeRef": {"name": "Project"}, "relation": {"type": "Project"}}]},
        "Ticket": {"name": "Ticket", "role": "DBTable",
            "behaviors": [
                {"name": "Timers", "implements": true, "config": {
                    "deadlines": {"respond": {"start": {"create": true}, "afterMs": 3_600_000, "then": {"transition": "escalated"}, "until": {"leaves": "open"}}},
                    "permission": "tickets.timers"}},
                {"name": "Comments", "implements": true, "config": {}},
                {"name": "Workflow", "field": "status", "config": {
                    "states": ["open", "waiting", "escalated"],
                    "transitions": [{"from": "open", "to": "waiting"}, {"from": "open", "to": "escalated"}]}}
            ],
            "fields": [key(), text("title")]},
        "Invoice": {"name": "Invoice", "role": "DBTable",
            "behaviors": [{"name": "Numbering", "field": "number", "config": {"format": "INV-{seq:2}"}}],
            "fields": [key(), {"name": "title", "typeRef": {"name": "string"}}]}
    }})
}

fn publish(runtime: &mut Runtime, document: Value) {
    runtime
        .publish(&Publish::of(vec![document]))
        .unwrap_or_else(|refusal| panic!("the publish was refused: {refusal:?}"));
}

/// A runtime over an empty database with the desk published.
fn at_the_desk(open: Open<'_>, binaries: &Binaries, clock: &Clock) -> Runtime {
    let mut runtime = host(open, binaries, clock);
    publish(&mut runtime, desk());
    runtime
}

fn creates(type_name: &str, data: Value) -> Value {
    json!({"kind": "create", "type": type_name, "data": data})
}

fn project(name: &str) -> Value {
    creates("Project", json!({"name": name}))
}

fn projects(runtime: &mut Runtime) -> Vec<String> {
    let listed = ok(
        runtime,
        json!({"kind": "list", "type": "Project", "sort": [{"field": "name"}]}),
    );
    listed["items"]
        .as_array()
        .unwrap_or_else(|| panic!("{listed} lists nothing"))
        .iter()
        .map(|row| row["name"].as_str().expect("a name").to_owned())
        .collect()
}

fn id(row: &Value) -> &str {
    row["id"].as_str().expect("a key")
}

/// Why a request stopped or was refused.
fn refused(within: Result<Within, Refusal>) -> Refusal {
    match within.map(|within| within.response) {
        Err(refusal) | Ok(Err(refusal)) => refusal,
        Ok(Ok(answer)) => panic!("answered {answer}"),
    }
}

/// The host's row and the published type's stand together, neither stands
/// once the host rolls back, and a request that is refused, or that the
/// database refuses, leaves the host its transaction and its own row.
fn rows_stand_together(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let mut runtime = at_the_desk(open, binaries, &Clock::now());

    let after = host.commits(|tx| {
        tx.note("both");
        tx.does(&mut runtime, &project("both")).after
    });
    runtime.committed(after).expect("the queues run");
    assert_eq!(host.notes(), 1);
    assert_eq!(projects(&mut runtime), ["both"]);

    drop(host.rolls_back(|tx| {
        tx.note("neither");
        let within = tx.does(&mut runtime, &project("neither"));
        assert_eq!(
            tx.count("SELECT count(*) FROM project WHERE name = 'neither'"),
            1,
            "the host reads the request's row"
        );
        within.after
    }));
    assert_eq!(host.notes(), 1);
    assert_eq!(projects(&mut runtime), ["both"]);
    // The runtime serves as before.
    create(&mut runtime, "Project", json!({"name": "neither"}));

    // Refused by a rule, and by the handler before any statement.
    for (request, code) in [
        (project("both"), Code::Conflict),
        (creates("Task", json!({})), Code::InvalidInstance),
        (creates("Elsewhere", json!({})), Code::NotFound),
    ] {
        let before = host.notes();
        host.commits(|tx| {
            tx.note(&format!("alone-{before}"));
            let refusal = refused(tx.answers(&mut runtime, &request));
            assert_eq!(refusal.code, code, "{refusal:?}");
        });
        assert_eq!(host.notes(), before + 1, "{request}");
    }

    // An item of a batch refused takes back the items before it, and a
    // write the database itself refuses, in the middle of the request, takes
    // back the request alone.
    host.commits(|tx| match tx {
        Tx::Sqlite(_) => tx.execute("CREATE TRIGGER no_boom BEFORE INSERT ON project WHEN NEW.name = 'boom' BEGIN SELECT RAISE(ABORT, 'no boom'); END"),
        #[cfg(feature = "postgres")]
        Tx::Postgres(_) => {
            tx.execute("ALTER TABLE project ADD CONSTRAINT no_boom CHECK (name <> 'boom')");
        }
    });
    for last in [creates("Task", json!({})), project("boom")] {
        let batch = json!({"kind": "batch", "items": [project("first"), last]});
        let before = host.notes();
        host.commits(|tx| {
            tx.note(&format!("batch-{before}"));
            refused(tx.answers(&mut runtime, &batch));
            assert_eq!(
                tx.count("SELECT count(*) FROM project WHERE name = 'first'"),
                0,
                "{batch}"
            );
            // The transaction takes another request.
            drop(tx.does(&mut runtime, &project(&format!("after {before}"))));
        });
        assert_eq!(host.notes(), before + 1, "{batch}");
    }
    assert_eq!(
        projects(&mut runtime),
        ["after 4", "after 5", "both", "neither"]
    );
}

/// The requests of one transaction read each other's rows and the host's,
/// and what they count goes back with it.
fn requests_see_each_other(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let mut runtime = at_the_desk(open, binaries, &Clock::now());
    let hosts = "5f0c1a52-4b0e-4f7e-9d1c-0a4f5d2b6c11";
    let invoice = creates("Invoice", json!({}));
    let numbers = |tx: Tx<'_>, runtime: &mut Runtime| -> Vec<Value> {
        (0..2)
            .map(|_| {
                let made = tx.does(runtime, &invoice).response.expect("an invoice");
                made["number"].clone()
            })
            .collect()
    };
    host.rolls_back(|tx| {
        assert_eq!(
            numbers(tx, &mut runtime),
            [json!("INV-01"), json!("INV-02")]
        );
    });
    let after = host.commits(|tx| {
        assert_eq!(
            numbers(tx, &mut runtime),
            [json!("INV-01"), json!("INV-02")]
        );
        tx.execute(&format!(
            "INSERT INTO project (id, name) VALUES ('{hosts}', 'the host''s')"
        ));
        let read = tx
            .does(
                &mut runtime,
                &json!({"kind": "get", "type": "Project", "id": hosts}),
            )
            .response
            .expect("the host's row");
        assert_eq!(read["name"], "the host's");
        let refusal = refused(tx.answers(&mut runtime, &project("the host's")));
        assert_eq!(refusal.code, Code::Conflict, "{refusal:?}");

        let made = tx
            .does(&mut runtime, &project("made"))
            .response
            .expect("a project");
        let task = tx
            .does(
                &mut runtime,
                &creates("Task", json!({"title": "Desk", "projectId": id(&made)})),
            )
            .response
            .expect("a task of the project");
        let read = tx.does(
            &mut runtime,
            &json!({"kind": "get", "type": "Task", "id": id(&task)}),
        );
        assert_eq!(
            read.response.expect("the task")["projectId"],
            made["id"],
            "a request reads the one before it"
        );
        read.after
    });
    runtime.committed(after).expect("the queues run");
    assert_eq!(projects(&mut runtime), ["made", "the host's"]);
    let next = create(&mut runtime, "Invoice", json!({}));
    assert_eq!(next["number"], "INV-03");
}

/// A stream open with signals, and how often the streams were woken.
struct Watching {
    heard: hub::Subscription,
    woken: Arc<AtomicUsize>,
    _watch: hub::Watch,
}

impl Watching {
    fn open(runtime: &mut Runtime) -> Self {
        let request = HttpRequest {
            method: "GET".into(),
            path: "/namespaces/default/events".into(),
            query: "signals=1&after=head".into(),
            headers: vec![("Accept".into(), "text/event-stream".into())],
            body: None,
        };
        let heard = match runtime.http(Some(&caller()), &request, "req-1") {
            Served::Stream { query, caller } => {
                hub::Subscription::open(runtime.hub(), &caller, &query)
            }
            other => panic!("no stream: {other:?}"),
        };
        let woken = Arc::new(AtomicUsize::new(0));
        let wakes = Arc::clone(&woken);
        let watch = hub::Watch::open(
            runtime.hub(),
            Arc::new(move || {
                wakes.fetch_add(1, Ordering::SeqCst);
            }),
        );
        Watching {
            heard,
            woken,
            _watch: watch,
        }
    }

    /// How many signals came and how often a stream was woken since the
    /// last look.
    fn look(&self) -> (usize, bool) {
        (
            self.heard.drain().len(),
            self.woken.swap(0, Ordering::SeqCst) > 0,
        )
    }
}

const CHANGES: &str = "SELECT count(*) FROM ticket_change_queue";
const DEADLINES: &str = "SELECT count(*) FROM ticket_deadline_queue";

/// The change a behavior hears, a deadline and a signal wait for the host's
/// commit and for what it gives back, and go with a rollback.
fn nothing_runs_before_the_commit(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = at_the_desk(open, binaries, &clock);
    let first = create(&mut runtime, "Ticket", json!({"title": "Printer"}));
    let status = |runtime: &mut Runtime, id: &str| {
        ok(runtime, json!({"kind": "get", "type": "Ticket", "id": id}))["status"].clone()
    };
    assert_eq!(status(&mut runtime, id(&first)), "open");
    let quiet = host.count(CHANGES);
    // The first ticket's deadline is due, and no request has run it yet.
    clock.advance(3_600_001);
    let watching = Watching::open(&mut runtime);
    let opens = creates("Ticket", json!({"title": "Phone"}));
    let typing = json!({"kind": "signal", "type": "Ticket", "id": id(&first), "behavior": "Comments", "name": "typing", "data": {}});

    for end in [End::Rollback, End::Commit] {
        let (second, afters) = host.transact(|tx| {
            let made = tx.does(&mut runtime, &opens);
            let second = made.response.expect("a ticket");
            let moved = tx.does(
                &mut runtime,
                &json!({"kind": "operation", "type": "Ticket", "id": id(&second), "use": "status", "operation": "transition", "params": {"to": "waiting"}}),
            );
            let signalled = tx.does(&mut runtime, &typing);
            assert!(tx.count(CHANGES) > quiet, "the changes wait in the queue");
            assert_eq!(tx.count(DEADLINES), 1, "the first ticket's is armed");
            assert_eq!(watching.look(), (0, false), "nothing is sent");
            ((second, [made.after, moved.after, signalled.after]), end)
        });
        if end == End::Rollback {
            drop(afters);
            assert_eq!(watching.look(), (0, false));
            assert_eq!(host.count(CHANGES), quiet);
            continue;
        }
        // Committed, and what runs after the requests has not been asked.
        assert!(host.count(CHANGES) > quiet);
        assert_eq!(host.count(DEADLINES), 1);
        assert_eq!(watching.look(), (0, false));
        let mut ran = 0;
        for after in afters {
            ran += runtime.committed(after).expect("the queues run").len();
        }
        assert!(ran > 0, "the changes and the deadline ran");
        assert_eq!(watching.look(), (1, true));
        assert_eq!(host.count(CHANGES), quiet);
        assert_eq!(host.count(DEADLINES), 0);
        assert_eq!(status(&mut runtime, id(&first)), "escalated");
        assert_eq!(status(&mut runtime, id(&second)), "waiting");
    }

    // A host that drains when asked is left its queues.
    let mut asked = common::host(open, binaries, &clock).with_drain(Drain::WhenAsked);
    let after = host.commits(|tx| tx.does(&mut asked, &opens).after);
    assert!(asked.committed(after).expect("nothing runs").is_empty());
    assert!(host.count(CHANGES) > quiet);
    // A server that has served nothing yet finds the work a host left.
    let mut fresh = common::host(open, binaries, &clock);
    assert!(!fresh.run_due().expect("the queues run").is_empty());
    assert_eq!(host.count(CHANGES), quiet);
}

/// What a refused request writes on its own, the later time a deadline is
/// tried again at, is the host's to commit or to roll back.
fn a_refused_deadline_is_put_off(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let clock = Clock::now();
    create(
        &mut at_the_desk(open, binaries, &clock),
        "Ticket",
        json!({"title": "Printer"}),
    );
    // A policy that lets the runner write no ticket.
    let policy = Policy::from_json(&json!({"rules": [
        {"subject": "system", "allow": false}, {"allow": true}]}))
    .expect("a policy");
    let mut runtime = common::host(open, binaries, &clock).with_policy(policy);
    let tickets = ok(&mut runtime, json!({"kind": "list", "type": "Ticket"}));
    let at = host.count("SELECT at FROM ticket_deadline_queue");
    let due = match host {
        Host::Sqlite(_) => {
            "SELECT count(*) FROM ticket_deadline_queue WHERE julianday(due_at) > julianday(created_at) + 61.0 / 1440"
        }
        #[cfg(feature = "postgres")]
        Host::Postgres(..) => {
            "SELECT count(*) FROM ticket_deadline_queue WHERE due_at > created_at + interval '61 minutes'"
        }
    };
    clock.advance(3_660_001);
    assert_eq!(host.count(due), 0);
    let deadline = json!({"kind": "deadline", "type": "Ticket", "id": id(&tickets["items"][0]), "use": "Timers", "name": "respond", "at": at});
    let mut refuse = |tx: Tx<'_>| {
        let within = tx.answers(&mut runtime, &deadline).expect("a response");
        let refusal = within.response.expect_err("the policy refuses it");
        assert_eq!(refusal.code, Code::Forbidden, "{refusal:?}");
        assert_eq!(tx.count(due), 1);
    };
    host.rolls_back(&mut refuse);
    assert_eq!(host.count(due), 0);
    host.commits(refuse);
    assert_eq!(host.count(due), 1);
}

/// Another server's request waits for the host's transaction to end, then
/// reads what it committed.
fn another_server_waits(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = at_the_desk(open, binaries, &clock);
    for (end, name) in [(End::Commit, "committed"), (End::Rollback, "rolled back")] {
        let mut other = common::host(open, binaries, &clock);
        // It has read the types, so what it waits for is the lock.
        projects(&mut other);
        std::thread::scope(|scope| {
            let (says, hears) = channel();
            host.transact(|tx| {
                drop(tx.does(&mut runtime, &project(name)));
                scope.spawn(move || {
                    let _ = says.send(ask(&mut other, project(name)));
                });
                assert!(
                    matches!(
                        hears.recv_timeout(Duration::from_millis(400)),
                        Err(RecvTimeoutError::Timeout)
                    ),
                    "the other server waits"
                );
                ((), end)
            });
            let answered = hears
                .recv_timeout(Duration::from_secs(20))
                .expect("the other server's answer");
            match end {
                End::Commit => {
                    let refusal = answered.expect_err("the name is taken");
                    assert_eq!(refusal.code, Code::Conflict, "{refusal:?}");
                }
                End::Rollback => {
                    answered.expect("the name is free");
                }
            }
        });
    }
}

/// An evaluator that breaks when told to.
struct Breaks(Arc<AtomicBool>);

impl FormulaRunner for Breaks {
    fn check(&self, _source: &str) -> Result<(), FormulaError> {
        Ok(())
    }

    fn evaluate(&self, _source: &str, inputs: &Map<String, Value>) -> Result<Value, FormulaError> {
        assert!(!self.0.load(Ordering::SeqCst), "the evaluator broke");
        Ok(inputs["quantity"].clone())
    }
}

/// A panic once the request has written its row takes the row back, and
/// leaves the host its transaction and the runtime serving.
fn a_panic_leaves_the_transaction(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let broken = Arc::new(AtomicBool::new(false));
    let mut runtime = common::host(open, binaries, &Clock::now())
        .with_formulas(Arc::new(Breaks(Arc::clone(&broken))));
    let number = |name: &str| json!({"name": name, "typeRef": {"name": "number"}});
    publish(
        &mut runtime,
        json!({"name": "lines-db", "kind": "DB", "scalars": scalars(), "types": {
        "Line": {"name": "Line", "role": "DBTable",
            "behaviors": [{"name": "Formulas", "implements": true, "config": {
                "permission": "lines.compute",
                "fields": {"total": {"from": ["quantity"], "source": "({ quantity }) => quantity"}}}}],
            "fields": [key(), number("quantity"), number("total")]}}}),
    );
    let line = creates("Line", json!({"quantity": 3}));
    let lines = "SELECT count(*) FROM line";
    assert_eq!(ok(&mut runtime, line.clone())["total"], json!(3));
    broken.store(true, Ordering::SeqCst);
    host.commits(|tx| {
        tx.note("alone");
        let stopped = catch_unwind(AssertUnwindSafe(|| tx.answers(&mut runtime, &line)));
        assert!(stopped.is_err(), "the evaluator broke in the middle");
        assert_eq!(tx.count(lines), 1, "the request's row is taken back");
        assert_eq!(tx.notes(), 1);
        broken.store(false, Ordering::SeqCst);
        drop(tx.does(&mut runtime, &line));
    });
    assert_eq!(host.notes(), 1);
    assert_eq!(host.count(lines), 2);
    ok(&mut runtime, line);
}

/// A publish another server made is followed in the host's transaction, and
/// a plan in progress serves no request there and leaves it usable.
fn a_publish_is_followed(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = common::host(open, binaries, &clock);
    publish(&mut runtime, common::v1());
    let mut other = common::host(open, binaries, &clock);
    publish(&mut other, common::v2());

    let task = creates("Task", json!({"title": "Desk", "estimate": 3}));
    // Rolled back, the runtime's own store has followed nothing yet.
    drop(host.rolls_back(|tx| tx.does(&mut runtime, &task).after));
    let after = host.commits(|tx| {
        let within = tx.does(&mut runtime, &task);
        assert_eq!(within.response.expect("a task")["estimate"], json!(3));
        within.after
    });
    runtime.committed(after).expect("the queues run");
    assert_eq!(host.count("SELECT count(*) FROM task"), 1);

    host.commits(|tx| tx.execute("UPDATE superschematic_schema_state SET plan_hash = 'abc'"));
    host.commits(|tx| {
        tx.note("alone");
        let refusal = tx
            .answers(&mut runtime, &task)
            .expect_err("a plan in progress");
        assert_eq!(refusal.code, Code::Busy, "{refusal:?}");
        assert!(refusal.message.contains("plan abc is in progress"));
        tx.execute("UPDATE superschematic_schema_state SET plan_hash = NULL");
        // The host's own transaction ended it.
        drop(tx.does(&mut runtime, &task));
    });
    assert_eq!(host.notes(), 1);
    assert_eq!(host.count("SELECT count(*) FROM task"), 2);
}

/// The features' requests run in the transaction too, and those that ask
/// the bucket or migrate the database do not.
fn features_run_within(open: Open<'_>, host: &mut Host, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime =
        common::host(open, binaries, &clock).with_bucket(common::bucket::MemoryBucket::shared());
    let text = |name: &str| json!({"name": name, "typeRef": {"name": "string"}});
    publish(
        &mut runtime,
        json!({"name": "wiki-db", "kind": "DB", "scalars": scalars(), "types": {
        "Topic": {"name": "Topic", "role": "DBTable", "rowReferences": {"cleared": "Cleared"},
            "fields": [key(), text("title")]},
        "Cleared": {"name": "Cleared", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []}}}),
    );
    let made: Vec<Value> = ["Gardens", "Trees"]
        .iter()
        .map(|title| create(&mut runtime, "Topic", json!({"title": title})))
        .collect();
    let (from, to) = (id(&made[0]), id(&made[1]));
    let row = |table: &str, key: &str| json!({"table": table, "key": key});
    let points =
        json!({"kind": "addReference", "type": "Topic", "id": from, "to": row("Topic", to)});
    let held = json!({"kind": "references", "type": "Topic", "id": from});
    let count = |answer: &Value| answer.as_array().expect("references").len();

    host.rolls_back(|tx| {
        drop(tx.does(&mut runtime, &points));
        let read = tx.does(&mut runtime, &held).response.expect("references");
        assert_eq!(count(&read), 1);
    });
    assert_eq!(count(&ok(&mut runtime, held.clone())), 0);
    host.commits(|tx| {
        tx.note("alone");
        let missing = json!({"kind": "addReference", "type": "Topic", "id": from, "to": row("Topic", "5f0c1a52-4b0e-4f7e-9d1c-0a4f5d2b6c11")});
        let refusal = refused(tx.answers(&mut runtime, &missing));
        assert_eq!(refusal.status, 404, "{refusal:?}");
        drop(tx.does(&mut runtime, &points));
    });
    assert_eq!(host.notes(), 1);
    assert_eq!(count(&ok(&mut runtime, held)), 1);

    let file = |kind: &str, more: Value| {
        let mut request = json!({"kind": kind, "type": "Topic", "id": from});
        for (name, value) in more.as_object().expect("members") {
            request[name] = value.clone();
        }
        request
    };
    let bucket = "asks the bucket";
    for (request, says) in [
        (
            file(
                "beginUpload",
                json!({"name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": "00"}),
            ),
            bucket,
        ),
        (file("completeUpload", json!({"file": "f"})), bucket),
        (file("download", json!({"file": "f"})), bucket),
        (
            json!({"kind": "publish", "documents": [desk()]}),
            "a publish runs in no transaction",
        ),
        (
            json!({"kind": "plan", "documents": [desk()]}),
            "a plan runs in no transaction",
        ),
        (
            json!({"kind": "define", "document": {}}),
            "runtime mode defines and publishes no type on its own",
        ),
    ] {
        host.commits(|tx| {
            let refusal = tx
                .answers(&mut runtime, &request)
                .expect_err("no request inside a transaction");
            assert_eq!(refusal.code, Code::InvalidArgument, "{refusal:?}");
            assert!(refusal.message.contains(says), "{}", refusal.message);
        });
    }
}

type Scenario = fn(Open<'_>, &mut Host, &Binaries);

/// The path of a SQLite file of a test's own.
fn file(name: &str) -> PathBuf {
    let dir = Path::new(env!("CARGO_TARGET_TMPDIR")).join("rules-runtime-within");
    std::fs::create_dir_all(&dir).expect("the test's directory");
    let path = dir.join(format!("{name}-{}.db", std::process::id()));
    let _ = std::fs::remove_file(&path);
    path
}

/// The host's connection to a file, as a generated server opens it.
fn connected(path: &Path) -> rusqlite::Connection {
    let conn = rusqlite::Connection::open(path).expect("the host's connection");
    conn.busy_timeout(Duration::from_secs(5))
        .and_then(|()| conn.execute_batch("PRAGMA foreign_keys = ON"))
        .expect("the host's settings");
    conn
}

fn on_sqlite(name: &str, scenario: Scenario) {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file(name);
    let mut host = Host::Sqlite(connected(&path)).with_ledger();
    scenario(
        &|| Runtime::open(&path).expect("the file opens"),
        &mut host,
        &binaries,
    );
}

/// A SQLite transaction no request may run in is refused with what to do,
/// and the host goes on with it.
#[test]
fn a_sqlite_transaction_is_held_to_its_lock() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("held");
    let mut runtime = host(
        &|| Runtime::open(&path).expect("the file opens"),
        &binaries,
        &Clock::now(),
    );
    publish(&mut runtime, desk());
    let mut refuse = |conn: &rusqlite::Connection, says: &str| {
        let refusal = runtime
            .answer_within(HostTransaction::Sqlite(conn), "", &caller(), &project("x"))
            .expect_err("no transaction for a request");
        assert_eq!(refusal.class, "HostTransactionError", "{refusal:?}");
        assert!(refusal.message.contains(says), "{}", refusal.message);
    };

    let conn = connected(&path);
    conn.execute_batch("CREATE TABLE ledger (id TEXT PRIMARY KEY)")
        .expect("the host's table");
    refuse(&conn, "is in no transaction");
    conn.execute_batch("BEGIN; SELECT count(*) FROM ledger")
        .expect("a transaction that reads");
    refuse(&conn, "does not hold the file's write lock");
    // The lock its own write takes will do.
    conn.execute_batch("INSERT INTO ledger (id) VALUES ('late')")
        .expect("the host's row");
    let within = Tx::Sqlite(&conn);
    conn.execute_batch("ROLLBACK").expect("the host's end");

    let reads =
        rusqlite::Connection::open_with_flags(&path, rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY)
            .expect("a connection that reads");
    reads.execute_batch("BEGIN").expect("a transaction");
    refuse(&reads, "read only");

    let lax = rusqlite::Connection::open(&path).expect("a connection");
    lax.execute_batch("PRAGMA foreign_keys = OFF; BEGIN IMMEDIATE")
        .expect("a transaction");
    refuse(&lax, "PRAGMA foreign_keys = ON");
    lax.execute_batch("ROLLBACK").expect("the end");

    let elsewhere = connected(&file("elsewhere"));
    elsewhere
        .execute_batch("BEGIN IMMEDIATE")
        .expect("a transaction");
    refuse(&elsewhere, "is served from");

    // The connection it refused before serves once it holds the lock, taken
    // by its own write, and a statement of the host's that is running keeps
    // the functions a filter calls.
    conn.execute_batch("BEGIN; INSERT INTO ledger (id) VALUES ('late')")
        .expect("the host's row");
    drop(within.does(&mut runtime, &project("late")));
    let mut statement = conn.prepare("SELECT id FROM ledger").expect("a query");
    let mut rows = statement.query([]).expect("its rows");
    assert!(rows.next().expect("a row").is_some());
    let listed = within.does(
        &mut runtime,
        &json!({"kind": "list", "type": "Project", "filter": {"name": {"ilike": "LAT"}}}),
    );
    assert_eq!(
        listed.response.expect("a page")["items"]
            .as_array()
            .map(Vec::len),
        Some(1)
    );
    drop(rows);
    drop(statement);
    conn.execute_batch("COMMIT").expect("the host's commit");
    assert_eq!(projects(&mut runtime), ["late"]);

    // A namespace of its own is a database of its own.
    let refusal = runtime
        .answer_within(
            HostTransaction::Sqlite(&conn),
            "elsewhere",
            &caller(),
            &project("x"),
        )
        .expect_err("a namespace with no database");
    assert_eq!(refusal.code, Code::NotFound, "{refusal:?}");
}

/// A transaction SQLite ends by itself in the middle of a request is said to
/// be gone, so the host does not go on as if its rows stood.
#[test]
fn a_sqlite_transaction_that_is_lost_is_told() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("lost");
    let mut runtime = host(
        &|| Runtime::open(&path).expect("the file opens"),
        &binaries,
        &Clock::now(),
    );
    publish(&mut runtime, desk());
    let conn = connected(&path);
    conn.execute_batch("CREATE TABLE ledger (id TEXT PRIMARY KEY); CREATE TRIGGER lost BEFORE INSERT ON project BEGIN SELECT RAISE(ROLLBACK, 'the disk is full'); END; BEGIN IMMEDIATE; INSERT INTO ledger (id) VALUES ('gone')")
        .expect("the host's transaction");
    let refusal = Tx::Sqlite(&conn)
        .answers(&mut runtime, &project("x"))
        .expect_err("the transaction is gone");
    assert!(
        refusal
            .message
            .contains("rolled the host's transaction back")
            && refusal.message.contains("the disk is full"),
        "{}",
        refusal.message
    );
    assert!(conn.is_autocommit());
    let notes: i64 = conn
        .query_row("SELECT count(*) FROM ledger", [], |row| row.get(0))
        .expect("a count");
    assert_eq!(notes, 0);
    assert!(projects(&mut runtime).is_empty());
}

/// The host's own Postgres client, driven by a task of its own as a pool's
/// is.
#[cfg(feature = "postgres")]
async fn driven(url: &str) -> tokio_postgres::Client {
    let (url, tls) = superschematic_engine_pg::tls_for(url).expect("the TLS");
    let (client, connection) = tokio_postgres::connect(&url, tls)
        .await
        .expect("the host's connection");
    tokio::spawn(connection);
    client
}

#[cfg(feature = "postgres")]
fn workers() -> tokio::runtime::Runtime {
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(1)
        .enable_all()
        .build()
        .expect("the host's async runtime")
}

#[cfg(feature = "postgres")]
fn on_postgres(name: &str, scenario: Scenario) {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = common::database::Database::new(name) else {
        return;
    };
    let runtime = workers();
    let client = runtime.block_on(driven(&database.url));
    let mut host = Host::Postgres(runtime, client).with_ledger();
    scenario(&database.open(), &mut host, &binaries);
}

/// A Postgres transaction no request may run in is refused with what to
/// do, and the host goes on with it, after a wait for the lock that failed
/// too.
#[cfg(feature = "postgres")]
#[test]
fn a_postgres_transaction_is_held_to_its_lock() {
    use tokio_postgres::IsolationLevel;

    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = common::database::Database::new("within_held") else {
        return;
    };
    let mut runtime = host(&database.open(), &binaries, &Clock::now());
    publish(&mut runtime, desk());
    let workers = workers();
    let mut client = workers.block_on(driven(&database.url));
    let ledger = "SELECT count(*) FROM ledger";
    workers
        .block_on(
            client.batch_execute("CREATE TABLE ledger (id TEXT PRIMARY KEY); CREATE SCHEMA aside"),
        )
        .expect("the host's table");
    let refused = |runtime: &mut Runtime, transaction: &tokio_postgres::Transaction<'_>| {
        let refusal = runtime
            .answer_within(
                HostTransaction::Postgres(transaction),
                "",
                &caller(),
                &project("x"),
            )
            .expect_err("no transaction for a request");
        (refusal.class, refusal.message)
    };

    workers.block_on(async {
        // Each with the host's own row, which it commits alone.
        for (level, sets, says) in [
            (IsolationLevel::RepeatableRead, "SELECT 1", "needs READ COMMITTED"),
            (IsolationLevel::Serializable, "SELECT 1", "needs READ COMMITTED"),
            (
                IsolationLevel::ReadCommitted,
                "SET LOCAL search_path = aside, public",
                "is served from database",
            ),
        ] {
            let transaction = client
                .build_transaction()
                .isolation_level(level)
                .start()
                .await
                .expect("a transaction");
            transaction
                .batch_execute(&format!(
                    "INSERT INTO ledger (id) VALUES (gen_random_uuid()::text); {sets}"
                ))
                .await
                .expect("the host's row");
            let (class, message) = refused(&mut runtime, &transaction);
            assert_eq!(class, "HostTransactionError", "{message}");
            assert!(message.contains(says), "{message}");
            transaction.commit().await.expect("the host's commit");
        }
        let transaction = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .expect("a transaction");
        let (class, message) = refused(&mut runtime, &transaction);
        assert_eq!(class, "HostTransactionError");
        assert!(message.contains("read only"), "{message}");
        transaction.commit().await.expect("the host's end");

        // Another transaction holds the lock past the host's lock_timeout.
        let mut other = driven(&database.url).await;
        let holds = other.transaction().await.expect("another transaction");
        holds
            .batch_execute("SELECT pg_advisory_xact_lock(hashtext('superschematic_runtime:' || current_schema()))")
            .await
            .expect("the lock");
        let transaction = client.transaction().await.expect("a transaction");
        transaction
            .batch_execute("INSERT INTO ledger (id) VALUES ('waited'); SET LOCAL lock_timeout = '100ms'")
            .await
            .expect("the host's row");
        let (class, message) = refused(&mut runtime, &transaction);
        assert_ne!(class, "HostTransactionError", "{message}");
        assert!(message.contains("lock timeout"), "{message}");
        transaction.commit().await.expect("the host's commit");
        holds.rollback().await.expect("the other's end");
    });
    let notes: i64 = workers
        .block_on(client.query_one(ledger, &[]))
        .expect("a count")
        .get(0);
    assert_eq!(notes, 4);

    // The transaction of another database, of another dialect, and one
    // called for outside the runtime that drives it.
    let transaction = workers
        .block_on(client.transaction())
        .expect("a transaction");
    let (class, message) = refused(&mut runtime, &transaction);
    assert_eq!(class, "HostTransactionError");
    assert!(message.contains("none runs here"), "{message}");
    let path = file("mismatched");
    let mut on_a_file = Runtime::open(&path).expect("the file opens");
    workers.block_on(async {
        let (_, message) = refused(&mut on_a_file, &transaction);
        assert!(
            message.contains("is served from a SQLite file"),
            "{message}"
        );
    });
    let conn = connected(&path);
    let refusal = runtime
        .answer_within(HostTransaction::Sqlite(&conn), "", &caller(), &project("x"))
        .expect_err("another dialect");
    assert!(
        refusal.message.contains("is served from Postgres"),
        "{}",
        refusal.message
    );
    workers
        .block_on(transaction.rollback())
        .expect("the host's end");
    assert!(projects(&mut runtime).is_empty());
}

/// A runtime with one thread is refused rather than stopped for good, and
/// its transaction stays usable.
#[cfg(feature = "postgres")]
#[test]
fn a_current_thread_runtime_is_refused() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = common::database::Database::new("within_current_thread") else {
        return;
    };
    let mut runtime = host(&database.open(), &binaries, &Clock::now());
    publish(&mut runtime, desk());
    let alone = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .expect("a runtime of one thread");
    alone.block_on(async {
        let mut client = driven(&database.url).await;
        let transaction = client.transaction().await.expect("a transaction");
        let refusal = runtime
            .answer_within(
                HostTransaction::Postgres(&transaction),
                "",
                &caller(),
                &project("x"),
            )
            .expect_err("a runtime of one thread");
        assert_eq!(refusal.class, "HostTransactionError", "{refusal:?}");
        assert!(
            refusal
                .message
                .contains("a current-thread tokio runtime has no other"),
            "{}",
            refusal.message
        );
        transaction
            .batch_execute("CREATE TABLE ledger (id TEXT PRIMARY KEY)")
            .await
            .expect("the transaction is usable");
        transaction.commit().await.expect("the host's commit");
    });
    assert!(projects(&mut runtime).is_empty());
}

/// A handler's task on the only worker, as an API's is: the request blocks
/// it off the worker that drives the connection, and what runs after the
/// commit, which the runtime's own blocking client runs, does too.
#[cfg(feature = "postgres")]
#[test]
fn a_task_on_the_only_worker_serves_a_request() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = common::database::Database::new("within_task") else {
        return;
    };
    let clock = Clock::now();
    let mut runtime = host(&database.open(), &binaries, &clock);
    publish(&mut runtime, desk());
    let workers = workers();
    let mut client = workers.block_on(driven(&database.url));
    let (runtime, ran) = workers
        .block_on(async {
            tokio::spawn(async move {
                let transaction = client.transaction().await.expect("a transaction");
                let opens = creates("Ticket", json!({"title": "Phone"}));
                let within = Tx::Postgres(&transaction).does(&mut runtime, &opens);
                transaction.commit().await.expect("the host's commit");
                let ran = runtime.committed(within.after).expect("the queues run");
                (runtime, ran.len())
            })
            .await
        })
        .expect("the task");
    assert!(ran > 0, "the ticket's changes ran");
    // The runtime's own client is no async worker's to drop.
    drop(runtime);
}

macro_rules! scenarios {
    ($($test:ident => $scenario:ident),+ $(,)?) => {
        mod on_a_sqlite_file {
            $(#[test]
            fn $test() {
                super::on_sqlite(stringify!($test), super::$scenario);
            })+
        }

        #[cfg(feature = "postgres")]
        mod in_postgres {
            $(#[test]
            fn $test() {
                super::on_postgres(stringify!($test), super::$scenario);
            })+
        }
    };
}

scenarios! {
    within_rows_stand => rows_stand_together,
    within_two_requests => requests_see_each_other,
    within_after => nothing_runs_before_the_commit,
    within_deadline => a_refused_deadline_is_put_off,
    within_lock => another_server_waits,
    within_panic => a_panic_leaves_the_transaction,
    within_publish => a_publish_is_followed,
    within_features => features_run_within,
}
