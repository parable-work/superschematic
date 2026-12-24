//! A batch (#819): an operation run once for each id a request names, by
//! the route the loader adds beside an update, a delete or a behavior's
//! operation that declares `batch`.
//!
//! A row runs by the operation's own handler, in a savepoint of the batch's
//! transaction. So a row is held to all a request to the one-row route is
//! held to: its row rule, its table's `@audience`, its tenant, the
//! behaviors' core; and it leaves the events that request would leave. No
//! statement of a batch writes more than one row of the operation's.
//!
//! A row the operation refuses, with a status of 400 to 499, rolls the
//! whole batch back when `onError` is `abort`, the default, and the answer
//! is the refusal, `details.batch` naming the row; with `continue` it rolls
//! its own savepoint back, and the answer says how each row went, in the
//! order asked. Any other failure is the batch's, whatever `onError` says:
//! what a server could not do is no answer about a row.
//!
//! A transaction holds the locks of the rows it wrote until it ends, so two
//! batches over the same rows in opposite orders each wait for the other
//! until Postgres ends one of them. The batch it ends runs again from its
//! start, having written nothing. On a SQLite file a batch holds the
//! writer, and no two write at once.
//!
//! The TypeScript runtime's `batch-routes.ts` and the Go runtime's `batch`
//! package do the same.

use std::collections::HashMap;

use serde::Serialize;
use serde_json::{json, Map, Value};

use crate::response::problem_body;
use crate::ApiError;

/// One request's batch: the operation, by name, the ids asked for, in
/// order, and whether a refused row ends it.
#[derive(Clone, Debug)]
pub struct Batch {
    #[cfg_attr(not(feature = "postgres"), allow(dead_code))]
    operation: String,
    ids: Vec<Value>,
    go_on: bool,
}

/// How one row of a batch went: the operation's result, or the problem it
/// refused the row with.
#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct BatchRow {
    pub id: Value,
    pub ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub value: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub problem: Option<Value>,
}

/// A batch's answer: one row for each id, in the order asked.
#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct BatchResult {
    pub results: Vec<BatchRow>,
}

impl Batch {
    /// The batch of `operation` over `ids`, which goes on after a refused
    /// row when `on_error` is `continue`. An id that names a row an id
    /// before it names is refused at its place in the body, as the route's
    /// own validation refuses a member.
    pub fn new<K: Serialize, E: Serialize>(
        operation: impl Into<String>,
        ids: &[K],
        on_error: &E,
    ) -> Result<Self, ApiError> {
        let unread = |err: serde_json::Error| ApiError::internal(format!("batch: {err}"));
        let mut seen: HashMap<String, usize> = HashMap::new();
        let mut errors = Map::new();
        let mut asked = Vec::with_capacity(ids.len());
        for (index, id) in ids.iter().enumerate() {
            let id = serde_json::to_value(id).map_err(unread)?;
            match seen.get(&id.to_string()) {
                Some(first) => {
                    errors.insert(
                        format!("ids[{index}]"),
                        json!([{"validator": "unique", "message": format!("names the row ids[{first}] names")}]),
                    );
                }
                None => {
                    seen.insert(id.to_string(), index);
                }
            }
            asked.push(id);
        }
        if !errors.is_empty() {
            return Err(
                ApiError::bad_request("Request body does not match the declared input")
                    .with_details(json!({"location": "body", "reason": "validation failed"}))
                    .with_errors(Value::Object(errors)),
            );
        }
        Ok(Self {
            operation: operation.into(),
            ids: asked,
            go_on: serde_json::to_value(on_error).map_err(unread)? == json!("continue"),
        })
    }

    /// Adds how the row at `index` went to `rows`, or answers the error
    /// that ends the batch there.
    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    fn keep(
        &self,
        rows: &mut Vec<BatchRow>,
        index: usize,
        ran: Result<Value, ApiError>,
    ) -> Result<(), ApiError> {
        let id = self.ids[index].clone();
        let (ok, value, problem) = match ran {
            Ok(value) => (true, Some(value), None),
            Err(err) if !err.status.is_client_error() => return Err(err),
            Err(err) if !self.go_on => return Err(at(err, &id, index)),
            Err(err) => {
                let mut problem = problem_body(&err, None);
                if let Some(members) = problem.as_object_mut() {
                    members.remove("type");
                }
                (false, None, Some(problem))
            }
        };
        rows.push(BatchRow {
            id,
            ok,
            value,
            problem,
        });
        Ok(())
    }
}

/// `err` with the row it refused in its `details.batch`.
fn at(err: ApiError, id: &Value, index: usize) -> ApiError {
    let mut details = match err.details.as_deref() {
        Some(Value::Object(details)) => details.clone(),
        Some(details) => Map::from_iter([("details".to_owned(), details.clone())]),
        None => Map::new(),
    };
    details.insert("batch".to_owned(), json!({"id": id, "index": index}));
    err.with_details(Value::Object(details))
}

/// What a batch answers whose other writes held its rows each time it ran.
/// The TypeScript and Go runtimes answer the same words.
#[cfg_attr(not(feature = "postgres"), allow(dead_code))]
fn busy(operation: &str) -> ApiError {
    ApiError::new(
        http::StatusCode::SERVICE_UNAVAILABLE,
        "busy",
        format!("{operation}: other writes held the batch's rows each of the {ATTEMPTS} times it ran, and nothing was written; it may be tried again"),
    )
}

/// What a row answers when another transaction held what it needed: the
/// repositories' `Error::Busy`, as their routes answer it. A batch runs again for this 503 and for no other, such as one
/// of the operation's own.
///
/// It stands for a transaction Postgres ended, by a deadlock or a
/// serialization failure. The behaviors' core refuses as busy, in one
/// refusal that does not say which, those two, a lock or a statement that
/// timed out in the database, and a row that kept moving; so a batch runs
/// again for those too, where the TypeScript and Go runtimes, which see the
/// database's own error, answer them.
pub fn database_busy() -> ApiError {
    ApiError::service_unavailable(DATABASE_BUSY)
}

const DATABASE_BUSY: &str = "The database is busy; try again";

#[cfg_attr(not(feature = "postgres"), allow(dead_code))]
pub(crate) fn is_database_busy(err: &ApiError) -> bool {
    err.status == http::StatusCode::SERVICE_UNAVAILABLE && err.message == DATABASE_BUSY
}

/// How many times a batch runs that Postgres ends to break a deadlock, as
/// many as the behaviors' core runs a command whose row keeps moving.
#[cfg_attr(not(feature = "postgres"), allow(dead_code))]
pub(crate) const ATTEMPTS: u32 = 5;

/// Runs `row` for each id of `batch` in one write of `database`, each in a
/// savepoint of its own.
///
/// The write runs on a thread of its own, which goes on when the request's
/// future is dropped, by its `@timeout` or a client that left. So the write
/// looks before each row, and once more before it commits, whether anyone
/// still waits for it, and rolls back when no one does. What stays is a
/// future dropped after that last look, while the commit runs: its rows are
/// kept, though the caller was told 504.
#[cfg(feature = "sqlite")]
pub async fn run_on_file(
    database: &std::sync::Arc<crate::orm::sqlite::Database>,
    batch: Batch,
    mut row: impl FnMut(&rusqlite::Connection, &Value) -> Result<Value, ApiError> + Send + 'static,
) -> Result<BatchResult, ApiError> {
    // Held by this future alone, so the write knows it dropped by asking
    // for it.
    let waiting = std::sync::Arc::new(());
    let waited = std::sync::Arc::downgrade(&waiting);
    let out = database
        .write_async(move |connection| {
            let still = || match waited.strong_count() {
                0 => Err(ApiError::gateway_timeout("Gateway Timeout")),
                _ => Ok(()),
            };
            let mut results = Vec::with_capacity(batch.ids.len());
            for (index, id) in batch.ids.iter().enumerate() {
                still()?;
                let ran = crate::orm::sqlite::in_savepoint(connection, "batch_row", |inner| {
                    row(inner, id)
                });
                batch.keep(&mut results, index, ran)?;
            }
            still()?;
            Ok(BatchResult { results })
        })
        .await;
    drop(waiting);
    out
}

#[cfg(feature = "postgres")]
pub use on_postgres::{ended, run_on_pool, BatchRows};

#[cfg(feature = "postgres")]
mod on_postgres {
    use std::time::Duration;

    use async_trait::async_trait;
    use deadpool_postgres::{Pool, Transaction};
    use serde_json::Value;
    use tokio_postgres::error::SqlState;

    use super::{busy, is_database_busy, Batch, BatchResult, ATTEMPTS};
    use crate::ApiError;

    /// What runs a batch's rows on Postgres.
    #[async_trait]
    pub trait BatchRows: Sync {
        /// Told before each run of the batch from its start: what a run
        /// before it gathered was rolled back.
        fn begin(&self) {}

        /// Runs the operation on the row `id` in `savepoint`, its own,
        /// which is kept when it answers a value.
        async fn run(&self, savepoint: &Transaction<'_>, id: &Value) -> Result<Value, ApiError>;
    }

    /// Whether Postgres ended the transaction `err` is of so another could
    /// go on: a deadlock or a serialization failure. Nothing of it was
    /// written, so it may run again.
    pub fn ended(err: &(dyn std::error::Error + 'static)) -> bool {
        let mut source = Some(err);
        while let Some(err) = source {
            if let Some(code) = err
                .downcast_ref::<tokio_postgres::Error>()
                .and_then(tokio_postgres::Error::code)
            {
                return *code == SqlState::T_R_DEADLOCK_DETECTED
                    || *code == SqlState::T_R_SERIALIZATION_FAILURE;
            }
            source = err.source();
        }
        false
    }

    /// Runs `rows` for each id of `batch` in one transaction of `pool`,
    /// each in a savepoint of its own: again from the start when Postgres
    /// ends the transaction to break a deadlock.
    pub async fn run_on_pool(
        pool: &Pool,
        batch: &Batch,
        rows: &impl BatchRows,
    ) -> Result<BatchResult, ApiError> {
        let mut client = pool.get().await.map_err(|err| {
            tracing::error!(error = %err, "database unreachable");
            ApiError::service_unavailable("The database is temporarily unavailable")
        })?;
        let mut attempt = 1;
        loop {
            rows.begin();
            match run_once(&mut client, batch, rows).await {
                Ok(result) => return Ok(result),
                Err(Stopped::Failed(err)) => return Err(err),
                Err(Stopped::Ended) if attempt == ATTEMPTS => return Err(busy(&batch.operation)),
                Err(Stopped::Ended) => {}
            }
            // Longer after each attempt, so two batches that met do not
            // meet again.
            let most = 25_u64 << attempt;
            let wait = uuid::Uuid::new_v4().as_u64_pair().1 % most;
            tokio::time::sleep(Duration::from_millis(wait)).await;
            attempt += 1;
        }
    }

    /// Why a run of a batch wrote nothing.
    enum Stopped {
        /// Postgres ended the transaction so another could go on: the batch
        /// may run again.
        Ended,
        /// The batch's answer.
        Failed(ApiError),
    }

    impl From<tokio_postgres::Error> for Stopped {
        fn from(err: tokio_postgres::Error) -> Self {
            if ended(&err) {
                return Self::Ended;
            }
            tracing::error!(error = %err, "batch transaction failed");
            Self::Failed(ApiError::internal("An unexpected error occurred"))
        }
    }

    async fn run_once(
        client: &mut deadpool_postgres::Client,
        batch: &Batch,
        rows: &impl BatchRows,
    ) -> Result<BatchResult, Stopped> {
        let mut transaction = client.transaction().await?;
        let mut results = Vec::with_capacity(batch.ids.len());
        for (index, id) in batch.ids.iter().enumerate() {
            let savepoint = transaction.transaction().await?;
            let ran = rows.run(&savepoint, id).await;
            match &ran {
                Ok(_) => savepoint.commit().await?,
                Err(err) if is_database_busy(err) => return Err(Stopped::Ended),
                Err(_) => savepoint.rollback().await?,
            }
            batch
                .keep(&mut results, index, ran)
                .map_err(Stopped::Failed)?;
        }
        transaction.commit().await?;
        Ok(BatchResult { results })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn refusal() -> ApiError {
        ApiError::conflict("held").with_details(json!({"needs": "edit"}))
    }

    #[test]
    fn an_id_that_names_a_row_twice_is_refused_at_its_place() {
        let refused = Batch::new("updateTask", &["a", "b", "a", "b"], &None::<String>).unwrap_err();
        assert_eq!(refused.status, 400);
        assert_eq!(
            refused.errors.as_deref(),
            Some(&json!({
                "ids[2]": [{"validator": "unique", "message": "names the row ids[0] names"}],
                "ids[3]": [{"validator": "unique", "message": "names the row ids[1] names"}],
            }))
        );
    }

    #[test]
    fn a_batch_that_ran_out_of_runs_says_what_the_other_runtimes_say() {
        let err = busy("updateTask");
        assert_eq!((err.status.as_u16(), err.code.as_str()), (503, "busy"));
        assert_eq!(err.message, "updateTask: other writes held the batch's rows each of the 5 times it ran, and nothing was written; it may be tried again");
    }

    /// What `test_row` holds after a batch of a, b and c whose future is
    /// dropped as it writes the row `at`.
    #[cfg(feature = "sqlite")]
    async fn left_by_a_batch_dropped_at(at: &'static str) -> i64 {
        use std::sync::{mpsc, Arc, Mutex};
        let dir = std::env::temp_dir().join(format!("batch-op-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&dir).unwrap();
        // The database opens a file that exists.
        drop(rusqlite::Connection::open(dir.join("batch.sqlite")).unwrap());
        let database =
            Arc::new(crate::orm::sqlite::Database::open(dir.join("batch.sqlite")).unwrap());
        database
            .write(|connection| {
                connection
                    .execute_batch("CREATE TABLE test_row (id TEXT)")
                    .unwrap();
                Ok::<_, ApiError>(())
            })
            .unwrap();
        let (reached, held) = tokio::sync::oneshot::channel();
        let (release, go) = mpsc::channel::<()>();
        let (reached, go) = (Mutex::new(Some(reached)), Mutex::new(go));
        let batch = Batch::new("updateTask", &["a", "b", "c"], &Some("continue")).unwrap();
        let running = run_on_file(&database, batch, move |connection, id| {
            connection
                .execute("INSERT INTO test_row VALUES (?1)", [id.to_string()])
                .unwrap();
            if id == at {
                let _ = reached.lock().unwrap().take().unwrap().send(());
                let _ = go.lock().unwrap().recv();
            }
            Ok(json!(1))
        });
        tokio::select! {
            _ = running => panic!("the batch ended"),
            _ = held => {}
        }
        // The future is dropped, and the write goes on where it stood.
        drop(release);
        // A read takes a connection of its own; the write that follows
        // waits for the batch's.
        let left = database
            .write_async(|connection| {
                Ok::<_, ApiError>(
                    connection
                        .query_row("SELECT count(*) FROM test_row", [], |row| row.get(0))
                        .unwrap(),
                )
            })
            .await
            .unwrap();
        let _ = std::fs::remove_dir_all(dir);
        left
    }

    #[cfg(feature = "sqlite")]
    #[tokio::test(flavor = "multi_thread")]
    async fn a_batch_no_one_waits_for_leaves_nothing() {
        assert_eq!(left_by_a_batch_dropped_at("a").await, 0);
        // After the last row, before the commit.
        assert_eq!(left_by_a_batch_dropped_at("c").await, 0);
    }

    #[test]
    fn an_abort_names_the_row_it_stopped_at() {
        let batch = Batch::new("updateTask", &["a", "b"], &Some("abort")).unwrap();
        let mut rows = Vec::new();
        batch.keep(&mut rows, 0, Ok(json!(1))).unwrap();
        let refused = batch.keep(&mut rows, 1, Err(refusal())).unwrap_err();
        assert_eq!(refused.status, 409);
        assert_eq!(
            refused.details.as_deref(),
            Some(&json!({"needs": "edit", "batch": {"id": "b", "index": 1}}))
        );
        let listed = batch
            .keep(&mut rows, 1, Err(refusal().with_details(json!([1]))))
            .unwrap_err();
        assert_eq!(
            listed.details.as_deref(),
            Some(&json!({"details": [1], "batch": {"id": "b", "index": 1}}))
        );
    }

    #[test]
    fn a_batch_that_continues_keeps_a_refusal_and_not_a_failure() {
        let batch = Batch::new("updateTask", &["a", "b"], &Some("continue")).unwrap();
        let mut results = Vec::new();
        batch.keep(&mut results, 0, Err(refusal())).unwrap();
        batch.keep(&mut results, 1, Ok(json!({"n": 1}))).unwrap();
        let failed = batch
            .keep(
                &mut Vec::new(),
                1,
                Err(ApiError::internal("the disk is full")),
            )
            .unwrap_err();
        assert_eq!(failed.status, 500);
        assert_eq!(
            serde_json::to_value(BatchResult { results }).unwrap(),
            json!({"results": [
                {"id": "a", "ok": false, "problem": {"title": "Conflict", "status": 409, "detail": "held", "code": "conflict", "details": {"needs": "edit"}}},
                {"id": "b", "ok": true, "value": {"n": 1}},
            ]})
        );
    }
}
