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

/// Runs `row` for each id of `batch` on `connection`, a write's, which
/// rolls back when this answers an error, each in a savepoint of its own.
#[cfg(feature = "sqlite")]
pub fn run_on_sqlite(
    connection: &rusqlite::Connection,
    batch: &Batch,
    mut row: impl FnMut(&rusqlite::Connection, &Value) -> Result<Value, ApiError>,
) -> Result<BatchResult, ApiError> {
    let mut results = Vec::with_capacity(batch.ids.len());
    for (index, id) in batch.ids.iter().enumerate() {
        let ran = crate::orm::sqlite::in_savepoint(connection, "batch_row", |inner| row(inner, id));
        batch.keep(&mut results, index, ran)?;
    }
    Ok(BatchResult { results })
}

#[cfg(feature = "postgres")]
pub use on_postgres::{ended, run_on_pool, BatchRows};

#[cfg(feature = "postgres")]
mod on_postgres {
    use std::time::Duration;

    use async_trait::async_trait;
    use deadpool_postgres::{Pool, Transaction};
    use http::StatusCode;
    use serde_json::Value;
    use tokio_postgres::error::SqlState;

    use super::{Batch, BatchResult};
    use crate::ApiError;

    /// How many times a batch runs that Postgres ends to break a deadlock,
    /// as many as the behaviors' core runs a command whose row keeps
    /// moving.
    const ATTEMPTS: u32 = 5;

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
                // Busy: another write holds what the row needs, and this
                // batch what that write does.
                Err(err) if err.status == StatusCode::SERVICE_UNAVAILABLE => {
                    if attempt == ATTEMPTS {
                        let operation = &batch.operation;
                        return Err(ApiError::new(
                            StatusCode::SERVICE_UNAVAILABLE,
                            "busy",
                            format!("{operation}: other writes held the batch's rows each of the {ATTEMPTS} times it ran, and nothing was written; it may be tried again"),
                        ));
                    }
                }
                ran => return ran,
            }
            // Longer after each attempt, so two batches that met do not
            // meet again.
            let most = 25_u64 << attempt;
            let wait = uuid::Uuid::new_v4().as_u64_pair().1 % most;
            tokio::time::sleep(Duration::from_millis(wait)).await;
            attempt += 1;
        }
    }

    async fn run_once(
        client: &mut deadpool_postgres::Client,
        batch: &Batch,
        rows: &impl BatchRows,
    ) -> Result<BatchResult, ApiError> {
        let mut transaction = client.transaction().await.map_err(failed)?;
        let mut results = Vec::with_capacity(batch.ids.len());
        for (index, id) in batch.ids.iter().enumerate() {
            let savepoint = transaction.transaction().await.map_err(failed)?;
            let ran = rows.run(&savepoint, id).await;
            match &ran {
                Ok(_) => savepoint.commit().await.map_err(failed)?,
                Err(_) => savepoint.rollback().await.map_err(failed)?,
            }
            batch.keep(&mut results, index, ran)?;
        }
        transaction.commit().await.map_err(failed)?;
        Ok(BatchResult { results })
    }

    /// The database's failure as the batch answers it.
    fn failed(err: tokio_postgres::Error) -> ApiError {
        if ended(&err) {
            return ApiError::service_unavailable("The database is busy; try again");
        }
        tracing::error!(error = %err, "batch transaction failed");
        ApiError::internal("An unexpected error occurred")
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
        let refused = Batch::new("updateTask", &["a", "b", "a"], &None::<String>).unwrap_err();
        assert_eq!(refused.status, 400);
        assert_eq!(
            refused.errors.as_deref(),
            Some(
                &json!({"ids[2]": [{"validator": "unique", "message": "names the row ids[0] names"}]})
            )
        );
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
