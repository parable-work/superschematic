//! The queue client on SQLite (D53, amended), over a file of the test's
//! own holding the tables of `testdata/queue/create_sqlite.sql`, the SQLite
//! model's DDL of the fixture-queue-db schema, with the descriptors of
//! `order_placed.json` and `ping.json`, which carry the queues' statements
//! on SQLite as a Rust types crate's `queues.rs` holds them. Each test opens
//! the file twice, as a worker and the server that enqueues would: two
//! connections, each waiting for the other's write lock. The worker loop
//! runs over the same queue at the end.

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;

use rusqlite::{Connection, TransactionBehavior};
use serde_json::{json, Value};
use superschematic_http_runtime::queue::{
    enqueue_sqlite, enqueue_sqlite_in, QueueDefinition, QueueError, SqliteQueue, UNREADABLE,
};
use superschematic_http_runtime::worker::{run_worker, Options};
use superschematic_http_runtime::{BoxError, Shutdown};

fn testdata(name: &str) -> String {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("tests/testdata/queue")
        .join(name);
    std::fs::read_to_string(&path).unwrap_or_else(|err| panic!("read {}: {err}", path.display()))
}

fn order_placed() -> QueueDefinition {
    QueueDefinition::parse(&testdata("order_placed.json")).unwrap()
}

fn ping() -> QueueDefinition {
    QueueDefinition::parse(&testdata("ping.json")).unwrap()
}

/// A SQLite file of the test's own, holding the fixture's tables, removed
/// when dropped.
struct Db {
    dir: PathBuf,
    path: PathBuf,
}

impl Db {
    fn open(name: &str) -> Db {
        let dir = std::env::temp_dir().join(format!(
            "queue-sqlite-{name}-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("queue.sqlite");
        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch(&testdata("create_sqlite.sql"))
            .unwrap();
        Db { dir, path }
    }

    fn connection(&self) -> Connection {
        let connection = Connection::open(&self.path).unwrap();
        connection.busy_timeout(Duration::from_secs(5)).unwrap();
        connection
    }

    fn queue(&self, definition: QueueDefinition) -> SqliteQueue<Value> {
        SqliteQueue::open(&self.path, definition).unwrap()
    }

    fn enqueue(&self, definition: &QueueDefinition, message: &Value) {
        enqueue_sqlite(&self.connection(), definition, message).unwrap();
    }

    /// A message's state, its attempts, its last error, and the seconds
    /// until it is due, in whole milliseconds: julianday is a double of
    /// days, so a difference of two is off by tens of microseconds, and an
    /// exact 250ms read in the same millisecond comes out as 0.2500087.
    fn row(&self, id: &str) -> (String, i64, Option<String>, f64) {
        self.connection()
            .query_row(
                "SELECT state, attempts, last_error, round((julianday(due_at) - julianday('now')) * 86400, 3) FROM order_placed_queue WHERE id = ?1",
                [id],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
            )
            .unwrap()
    }

    fn exec(&self, sql: &str) {
        self.connection().execute_batch(sql).unwrap();
    }

    fn count(&self, table: &str, condition: &str) -> i64 {
        self.connection()
            .query_row(
                &format!("SELECT COUNT(*) FROM {table} WHERE {condition}"),
                [],
                |row| row.get(0),
            )
            .unwrap()
    }

    fn path(&self) -> &Path {
        &self.path
    }
}

impl Drop for Db {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// An order in Rust's wire form: its UUID in base62 and its timestamp at an
/// offset.
fn an_order(n: u32) -> Value {
    json!({
        "orderId": "3Nf1lmBDcdDKfsC9ccR4DG",
        "placedAt": "2026-10-11T09:15:00.123456+02:00",
        "quantity": n,
        "shipTo": {"line1": "1 Main St", "city": "Springfield"},
        "tags": ["a", "b \"c\"", "x,y"],
    })
}

#[tokio::test]
async fn a_message_commits_with_its_transaction_or_not_at_all() {
    let db = Db::open("tx");
    let def = order_placed();
    let mut connection = db.connection();
    let tx = connection
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .unwrap();
    enqueue_sqlite(&tx, &def, &an_order(1)).unwrap();
    tx.rollback().unwrap();
    assert_eq!(db.count("order_placed_queue", "1"), 0);
    let tx = connection
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .unwrap();
    enqueue_sqlite(&tx, &def, &an_order(1)).unwrap();
    tx.commit().unwrap();
    let row: (String, String, String, i64, Option<String>, String, String) = db
        .connection()
        .query_row(
            "SELECT order_id, placed_at, priority, quantity, note, ship_to, tags FROM order_placed_queue",
            [],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?, r.get(5)?, r.get(6)?)),
        )
        .unwrap();
    assert_eq!(
        row,
        (
            "6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e".to_string(),
            "2026-10-11T07:15:00.123456Z".to_string(),
            "low".to_string(),
            1,
            None,
            r#"{"city":"Springfield","line1":"1 Main St"}"#.to_string(),
            r#"["a","b \"c\"","x,y"]"#.to_string(),
        )
    );
}

/// A message enqueued with a delay is ready, with no attempts, and due that
/// long after the database's clock (D80): no claim takes it before, one
/// enqueued with no delay is claimed past it, and once its delay has passed
/// it is claimed as any ready message is. A delay of zero is an enqueue as
/// it always was, and a descriptor written before a delay existed refuses
/// one rather than enqueue the message due at once.
#[tokio::test]
async fn a_delayed_message_waits_out_its_delay() {
    let db = Db::open("delay");
    let def = order_placed();
    let queue = db.queue(def.clone());
    enqueue_sqlite_in(
        &db.connection(),
        &def,
        &an_order(1),
        Duration::from_secs(300),
    )
    .unwrap();
    let id: String = db
        .connection()
        .query_row("SELECT id FROM order_placed_queue", [], |row| row.get(0))
        .unwrap();
    let (state, attempts, last_error, due_in) = db.row(&id);
    assert_eq!((state.as_str(), attempts, last_error), ("ready", 0, None));
    assert!(
        (295.0..=300.0).contains(&due_in),
        "a message delayed by 300s is due in {due_in}s"
    );
    assert!(queue
        .claim(5, Duration::from_secs(60))
        .await
        .unwrap()
        .is_empty());

    enqueue_sqlite_in(&db.connection(), &def, &an_order(2), Duration::ZERO).unwrap();
    let claims = queue.claim(5, Duration::from_secs(60)).await.unwrap();
    assert_eq!(
        claims.len(),
        1,
        "the message with no delay is claimed past the one that waits"
    );
    assert_eq!(claims[0].message["quantity"], 2);
    queue
        .complete(&claims[0].id, &claims[0].token)
        .await
        .unwrap();

    // A fraction of a second is a delay too.
    enqueue_sqlite_in(
        &db.connection(),
        &def,
        &an_order(3),
        Duration::from_millis(250),
    )
    .unwrap();
    let soonest: f64 = db
        .connection()
        .query_row(
            "SELECT round((julianday(due_at) - julianday('now')) * 86400, 3) FROM order_placed_queue WHERE quantity = 3",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert!(
        (-5.0..=0.25).contains(&soonest),
        "a message delayed by 250ms is due in {soonest}s"
    );

    db.exec("UPDATE order_placed_queue SET due_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds') WHERE state = 'ready'");
    let claims = queue.claim(5, Duration::from_secs(60)).await.unwrap();
    let mut quantities: Vec<i64> = claims
        .iter()
        .map(|claim| claim.message["quantity"].as_i64().unwrap())
        .collect();
    quantities.sort_unstable();
    assert_eq!(quantities, vec![1, 3]);
    assert!(claims.iter().all(|claim| claim.attempt == 1));

    let mut before = def.clone();
    before.sqlite_statements.as_mut().unwrap().due_in.clear();
    let err = enqueue_sqlite_in(
        &db.connection(),
        &before,
        &an_order(4),
        Duration::from_secs(5),
    )
    .unwrap_err();
    assert!(
        err.to_string()
            .contains("holds no dueIn statement, so it cannot delay a message"),
        "{err}"
    );
    assert_eq!(db.count("order_placed_queue", "quantity = 4"), 0);
    enqueue_sqlite(&db.connection(), &before, &an_order(4)).unwrap();
}

#[tokio::test]
async fn two_connections_claim_different_messages_each_read_as_written() {
    let db = Db::open("claim");
    let def = order_placed();
    db.enqueue(&def, &an_order(1));
    db.enqueue(&def, &an_order(2));
    let (one, two) = (db.queue(def.clone()), db.queue(def));
    let first = one.claim(1, Duration::from_secs(60)).await.unwrap();
    let second = two.claim(5, Duration::from_secs(60)).await.unwrap();
    assert_eq!((first.len(), second.len()), (1, 1));
    assert_ne!(first[0].id, second[0].id);
    assert_eq!(first[0].attempt, 1);
    let mut message = first[0].message.clone();
    message["quantity"] = json!(0);
    assert_eq!(
        message,
        json!({
            "orderId": "6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e",
            "placedAt": "2026-10-11T07:15:00.123456Z",
            "priority": "low",
            "quantity": 0,
            "shipTo": {"line1": "1 Main St", "city": "Springfield"},
            "tags": ["a", "b \"c\"", "x,y"],
        })
    );
    assert!(one
        .claim(5, Duration::from_secs(60))
        .await
        .unwrap()
        .is_empty());
}

#[tokio::test]
async fn a_failure_waits_longer_each_time_until_the_message_is_dead() {
    let db = Db::open("backoff");
    let def = order_placed();
    db.enqueue(&def, &an_order(1));
    let queue = db.queue(def);
    for (attempt, wait) in [(1, 60.0), (2, 120.0), (3, 200.0)] {
        let claims = queue.claim(1, Duration::from_secs(60)).await.unwrap();
        assert_eq!(claims[0].attempt, attempt);
        let id = &claims[0].id;
        assert!(!queue.fail(id, &claims[0].token, "no stock").await.unwrap());
        let (state, attempts, error, due_in) = db.row(id);
        assert_eq!(
            (state.as_str(), attempts, error.as_deref()),
            ("ready", i64::from(attempt), Some("no stock"))
        );
        assert!(
            due_in > wait - 5.0 && due_in <= wait + 0.01,
            "due in {due_in}, want about {wait}"
        );
        assert!(queue
            .claim(1, Duration::from_secs(60))
            .await
            .unwrap()
            .is_empty());
        let lost = queue.complete(id, &claims[0].token).await.unwrap_err();
        assert!(lost.is_claim_lost(), "{lost}");
        db.exec("UPDATE order_placed_queue SET due_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds')");
    }
    let last = queue.claim(1, Duration::from_secs(60)).await.unwrap();
    assert!(queue
        .fail(&last[0].id, &last[0].token, "gone")
        .await
        .unwrap());
    assert_eq!(db.row(&last[0].id).0, "dead");
}

#[tokio::test]
async fn extend_release_and_an_expired_claim() {
    let db = Db::open("extend");
    let def = order_placed();
    db.enqueue(&def, &an_order(1));
    let queue = db.queue(def);
    let claim = queue
        .claim(1, Duration::from_secs(10))
        .await
        .unwrap()
        .remove(0);
    queue
        .extend(&claim.id, &claim.token, Duration::from_secs(600))
        .await
        .unwrap();
    let expires: f64 = db
        .connection()
        .query_row(
            "SELECT round((julianday(claim_expires_at) - julianday('now')) * 86400, 3) FROM order_placed_queue",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(expires > 590.0, "{expires}");
    queue.release(&claim.id, &claim.token).await.unwrap();
    assert_eq!(db.row(&claim.id).1, 0);
    assert!(matches!(
        queue.release(&claim.id, &claim.token).await,
        Err(QueueError::ClaimLost(_))
    ));
    let again = queue
        .claim(1, Duration::from_secs(60))
        .await
        .unwrap()
        .remove(0);
    db.exec("UPDATE order_placed_queue SET claim_expires_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds')");
    let taken = queue
        .claim(1, Duration::from_secs(60))
        .await
        .unwrap()
        .remove(0);
    assert_eq!((taken.id.as_str(), taken.attempt), (again.id.as_str(), 2));
    assert_ne!(taken.token, again.token);
    queue.complete(&taken.id, &taken.token).await.unwrap();
    assert_eq!(db.row(&taken.id).0, "done");
}

#[tokio::test]
async fn a_prune_deletes_done_messages_past_the_retention_in_batches() {
    let db = Db::open("prune");
    let def = order_placed();
    let queue = db.queue(def.clone());
    for n in 0..7 {
        db.enqueue(&def, &an_order(n));
    }
    let claims = queue.claim(7, Duration::from_secs(60)).await.unwrap();
    for c in &claims {
        queue.complete(&c.id, &c.token).await.unwrap();
    }
    db.exec("UPDATE order_placed_queue SET updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-2 hours')");
    db.exec(&format!(
        "UPDATE order_placed_queue SET updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 minutes') WHERE id = '{}'",
        claims[0].id
    ));
    db.exec(&format!(
        "UPDATE order_placed_queue SET state = 'dead', updated_at = '2000-01-01T00:00:00.000Z' WHERE id = '{}'",
        claims[1].id
    ));
    for want in [3, 2, 0] {
        assert_eq!(queue.prune(3).await.unwrap(), want);
    }
    assert_eq!(db.count("order_placed_queue", "1"), 2);
    assert_eq!(db.count("order_placed_queue", "state = 'dead'"), 1);
}

#[tokio::test]
async fn a_queue_that_keeps_none_deletes_a_message_as_it_completes_it() {
    let db = Db::open("ping");
    let def = ping();
    db.enqueue(&def, &json!({}));
    let queue = db.queue(def);
    let claim = queue
        .claim(1, Duration::from_secs(60))
        .await
        .unwrap()
        .remove(0);
    assert_eq!(claim.message, json!({}));
    queue.complete(&claim.id, &claim.token).await.unwrap();
    assert_eq!(db.count("ping_queue", "1"), 0);
}

#[tokio::test]
async fn a_row_the_claim_cannot_read_fails_alone() {
    let db = Db::open("unreadable");
    let def = order_placed();
    db.enqueue(&def, &an_order(1));
    db.exec("INSERT INTO order_placed_queue (order_id, priority, quantity, ship_to) VALUES ('0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b', 'low', 1, '{not json')");
    let queue = db.queue(def);
    let claims = queue.claim(5, Duration::from_secs(60)).await.unwrap();
    assert_eq!(claims.len(), 1);
    assert_eq!(claims[0].message["quantity"], json!(1));
    let (state, attempts, error): (String, i64, String) = db
        .connection()
        .query_row(
            "SELECT state, attempts, last_error FROM order_placed_queue WHERE order_id = '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b'",
            [],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .unwrap();
    assert_eq!((state.as_str(), attempts), ("ready", 1));
    assert!(error.starts_with(&format!("{UNREADABLE}: ")), "{error}");
}

#[tokio::test]
async fn an_idle_claim_takes_no_write_lock() {
    let db = Db::open("idle");
    let queue = db.queue(order_placed());
    // Another connection holds the write lock: an idle claim only reads,
    // and returns at once.
    let mut holder = db.connection();
    let tx = holder
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .unwrap();
    let started = std::time::Instant::now();
    assert!(queue
        .claim(5, Duration::from_secs(60))
        .await
        .unwrap()
        .is_empty());
    assert!(
        started.elapsed() < Duration::from_secs(1),
        "{:?}",
        started.elapsed()
    );
    tx.rollback().unwrap();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn enqueues_that_read_first_run_beside_a_polling_worker_never_busy() {
    let db = Db::open("busy");
    let def = order_placed();
    let queue = db.queue(def.clone());
    let done = Arc::new(AtomicUsize::new(0));
    let stop = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let (counting, stopping) = (Arc::clone(&done), Arc::clone(&stop));
    let poller = tokio::spawn(async move {
        while !stopping.load(Ordering::SeqCst) {
            for claim in queue.claim(10, Duration::from_secs(60)).await.unwrap() {
                queue.complete(&claim.id, &claim.token).await.unwrap();
                counting.fetch_add(1, Ordering::SeqCst);
            }
        }
    });
    let path = db.path().to_path_buf();
    let total = 200;
    tokio::task::spawn_blocking(move || {
        let mut connection = Connection::open(&path).unwrap();
        connection.busy_timeout(Duration::from_secs(5)).unwrap();
        for _ in 0..total {
            let tx = connection
                .transaction_with_behavior(TransactionBehavior::Immediate)
                .unwrap();
            let _: i64 = tx
                .query_row("SELECT COUNT(*) FROM order_placed_queue", [], |r| r.get(0))
                .unwrap();
            enqueue_sqlite(&tx, &def, &an_order(1)).unwrap();
            tx.commit().unwrap();
        }
    })
    .await
    .unwrap();
    for _ in 0..400 {
        if done.load(Ordering::SeqCst) == total {
            break;
        }
        tokio::time::sleep(Duration::from_millis(25)).await;
    }
    stop.store(true, Ordering::SeqCst);
    poller.await.unwrap();
    assert_eq!(done.load(Ordering::SeqCst), total);
    let mode: String = db
        .connection()
        .query_row("PRAGMA journal_mode", [], |r| r.get(0))
        .unwrap();
    assert_eq!(mode, "wal");
}

#[tokio::test]
async fn a_descriptor_without_statements_on_sqlite_is_refused() {
    let db = Db::open("refused");
    let mut def = order_placed();
    def.sqlite_statements = None;
    let refused = SqliteQueue::<Value>::open(db.path(), def.clone()).unwrap_err();
    assert!(
        refused
            .to_string()
            .contains("carries no statements on SQLite"),
        "{refused}"
    );
    let refused = enqueue_sqlite(&db.connection(), &def, &an_order(1)).unwrap_err();
    assert!(
        refused
            .to_string()
            .contains("carries no statements on SQLite"),
        "{refused}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn a_worker_handles_every_message_on_sqlite() {
    let db = Db::open("worker");
    let def = order_placed();
    for n in 0..6 {
        db.enqueue(&def, &an_order(n));
    }
    let handled = Arc::new(AtomicUsize::new(0));
    let counting = Arc::clone(&handled);
    let shutdown = Shutdown::new();
    let run = tokio::spawn(run_worker(
        db.queue(def),
        move |message: Value| {
            let counting = Arc::clone(&counting);
            async move {
                if message["quantity"] == json!(3) {
                    return Err::<(), BoxError>("three is out of stock".into());
                }
                counting.fetch_add(1, Ordering::SeqCst);
                Ok(())
            }
        },
        Options {
            concurrency: 2,
            grace: Duration::from_secs(1),
            idle: Duration::from_millis(50),
            ..Options::default()
        },
        shutdown.clone(),
    ));
    for _ in 0..200 {
        if db.count("order_placed_queue", "state = 'done'") == 5
            && db.count("order_placed_queue", "state = 'ready' AND attempts = 1") == 1
        {
            break;
        }
        tokio::time::sleep(Duration::from_millis(25)).await;
    }
    shutdown.cancel();
    run.await.unwrap().unwrap();
    assert_eq!(handled.load(Ordering::SeqCst), 5);
    assert_eq!(db.count("order_placed_queue", "state = 'done'"), 5);
    assert_eq!(
        db.count(
            "order_placed_queue",
            "state = 'ready' AND last_error = 'three is out of stock'"
        ),
        1
    );
}

#[tokio::test]
async fn duration_lists_round_trip_on_sqlite_and_fail_invalid_rows_alone() {
    let db = Db::open("intervals");
    db.exec(
        r"CREATE TABLE intervals_planned_queue (
            id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY,
            seq INTEGER NOT NULL,
            splits TEXT DEFAULT '[]' NOT NULL,
            pauses TEXT,
            state TEXT DEFAULT 'ready' NOT NULL,
            attempts INTEGER DEFAULT 0 NOT NULL,
            due_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
            claim_expires_at TEXT,
            claim_token TEXT,
            last_error TEXT,
            created_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
            updated_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL
        );",
    );
    let mut def = ping();
    def.name = "IntervalsPlanned".into();
    def.table = "intervals_planned_queue".into();
    def.retain_seconds = 3600;
    let rewrite = |sql: &str| {
        sql.replace("ping_queue", "intervals_planned_queue")
            .replace(
                "RETURNING id, claim_token, attempts, sent_at",
                "RETURNING id, claim_token, attempts, seq, splits, pauses",
            )
    };
    let s = def.sqlite_statements.as_mut().unwrap();
    s.insert = rewrite(&s.insert);
    s.expire = rewrite(&s.expire);
    s.claim = rewrite(&s.claim);
    s.complete = rewrite(&s.complete);
    s.fail = rewrite(&s.fail);
    s.extend = rewrite(&s.extend);
    s.release = rewrite(&s.release);
    s.prune = rewrite(&s.prune);
    s.due = rewrite(&s.due);
    def.fields = vec![
        serde_json::from_value(json!({"name": "seq", "column": "seq"})).unwrap(),
        serde_json::from_value(
            json!({"name": "splits", "column": "splits", "list": true, "interval": true}),
        )
        .unwrap(),
        serde_json::from_value(
            json!({"name": "pauses", "column": "pauses", "list": true, "interval": true}),
        )
        .unwrap(),
    ];

    db.enqueue(
        &def,
        &json!({"seq": 1, "splits": ["90m", "-1m30.25s", "250\u{00b5}s"], "pauses": ["1500ms"]}),
    );
    db.enqueue(&def, &json!({"seq": 2, "splits": []}));
    let micro_insert =
        "INSERT INTO intervals_planned_queue (seq, splits) VALUES (3, '[\"1500ms\",\"250\u{00b5}s\"]')";
    db.exec(micro_insert);
    db.exec(
        r#"INSERT INTO intervals_planned_queue (seq, splits) VALUES (4, '["not a duration"]')"#,
    );

    let stored: (String, Option<String>) = db
        .connection()
        .query_row(
            "SELECT splits, pauses FROM intervals_planned_queue WHERE seq = 1",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(
        stored,
        (
            r#"["1h30m0s","-1m30.25s","250us"]"#.to_string(),
            Some(r#"["1.5s"]"#.to_string())
        )
    );

    let queue = db.queue(def);
    let mut claims = queue.claim(10, Duration::from_secs(60)).await.unwrap();
    claims.sort_by_key(|c| c.message["seq"].as_i64().unwrap());
    let messages: Vec<Value> = claims.into_iter().map(|c| c.message).collect();
    assert_eq!(
        messages,
        vec![
            json!({"seq": 1, "splits": ["1h30m0s", "-1m30.25s", "250us"], "pauses": ["1.5s"]}),
            json!({"seq": 2, "splits": []}),
            json!({"seq": 3, "splits": ["1.5s", "250us"]}),
        ]
    );

    let (state, attempts, error): (String, i64, String) = db
        .connection()
        .query_row(
            "SELECT state, attempts, last_error FROM intervals_planned_queue WHERE seq = 4",
            [],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .unwrap();
    assert_eq!((state.as_str(), attempts), ("ready", 1));
    assert!(error.starts_with(&format!("{UNREADABLE}: ")), "{error}");
}

#[tokio::test]
async fn the_next_due_time_on_sqlite_is_that_of_the_first_ready_message_that_waits() {
    let db = Db::open("next-due");
    let def = order_placed();
    let queue = db.queue(def.clone());

    // Empty queue -> None.
    assert_eq!(queue.next_due().await.unwrap(), None);

    // Ready message due immediately -> None.
    db.enqueue(&def, &an_order(1));
    assert_eq!(queue.next_due().await.unwrap(), None);

    // Two delayed messages: next_due picks the earlier one.
    enqueue_sqlite_in(
        &db.connection(),
        &def,
        &an_order(2),
        Duration::from_secs(90),
    )
    .unwrap();
    enqueue_sqlite_in(
        &db.connection(),
        &def,
        &an_order(3),
        Duration::from_secs(40),
    )
    .unwrap();
    let due = queue
        .next_due()
        .await
        .unwrap()
        .expect("a delayed message waits");
    assert!(
        due > Duration::from_secs(30) && due <= Duration::from_secs(41),
        "next_due = {due:?}, want between 30s and 41s"
    );

    // A descriptor without nextDue reads None.
    let mut legacy = def;
    legacy.sqlite_statements.as_mut().unwrap().next_due.clear();
    assert_eq!(db.queue(legacy).next_due().await.unwrap(), None);
}

#[tokio::test]
async fn a_default_now_field_leaves_unset_values_to_sqlite_and_keeps_explicit_ones() {
    let db = Db::open("default-now");
    db.exec(
        r#"CREATE TABLE stamped_queue (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
            seq INTEGER NOT NULL,
            at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
            on_date TEXT NOT NULL DEFAULT (date('now')),
            clock TEXT NOT NULL DEFAULT (time('now')),
            state TEXT NOT NULL DEFAULT 'ready',
            attempts INTEGER NOT NULL DEFAULT 0,
            due_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
            claim_token TEXT,
            claim_expires_at TEXT,
            last_error TEXT,
            created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
            updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
        )"#,
    );
    let mut raw: Value = serde_json::from_str(&testdata("ping.json")).unwrap();
    let rewrite = |v: &mut Value| {
        if let Some(s) = v.as_str() {
            *v = Value::String(s.replace("ping_queue", "stamped_queue").replace(
                "RETURNING id, claim_token, attempts, sent_at",
                "RETURNING id, claim_token, attempts, seq, at, on_date, clock",
            ));
        }
    };
    raw["name"] = json!("Stamped");
    raw["table"] = json!("stamped_queue");
    raw["retainSeconds"] = json!(3600);
    raw["fields"] = json!([
        {"name": "seq", "column": "seq"},
        {"name": "at", "column": "at", "timestamp": true, "defaultNow": true},
        {"name": "on", "column": "on_date", "defaultNow": true},
        {"name": "clock", "column": "clock", "defaultNow": true},
    ]);
    for key in ["statements", "sqliteStatements", "sqliteAtStatements"] {
        if let Some(obj) = raw[key].as_object_mut() {
            for (_, v) in obj.iter_mut() {
                rewrite(v);
            }
        }
    }
    let def = QueueDefinition::parse(&raw.to_string()).unwrap();
    assert!(def.field_defaults_to_now("at"));
    assert!(def.field_defaults_to_now("on"));
    assert!(def.field_defaults_to_now("clock"));
    assert!(!def.field_defaults_to_now("seq"));

    // Omitted fields, null, and empty strings all take SQLite's DEFAULT.
    db.enqueue(&def, &json!({"seq": 1}));
    db.enqueue(&def, &json!({"seq": 2, "at": null, "on": "", "clock": ""}));
    // Explicit values are written as given.
    db.enqueue(
        &def,
        &json!({
            "seq": 3,
            "at": "2026-01-02T03:04:05.500Z",
            "on": "2026-01-02",
            "clock": "03:04:05",
        }),
    );

    let queue = db.queue(def);
    let mut claims = queue.claim(10, Duration::from_secs(60)).await.unwrap();
    claims.sort_by_key(|c| c.message["seq"].as_i64().unwrap());
    assert_eq!(claims.len(), 3);
    for idx in [0, 1] {
        let msg = &claims[idx].message;
        let at = msg["at"].as_str().expect("at stamped");
        let on = msg["on"].as_str().expect("on stamped");
        let clock = msg["clock"].as_str().expect("clock stamped");
        assert!(at.ends_with('Z') && at.contains('T'), "at = {at:?}");
        assert_eq!(on.len(), 10, "on = {on:?}");
        assert_eq!(clock.len(), 8, "clock = {clock:?}");
    }
    assert_eq!(
        claims[2].message,
        json!({
            "seq": 3,
            "at": "2026-01-02T03:04:05.500Z",
            "on": "2026-01-02",
            "clock": "03:04:05",
        })
    );
}
