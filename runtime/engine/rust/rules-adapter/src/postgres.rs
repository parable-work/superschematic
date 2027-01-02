//! The adapter over Postgres (D103), through tokio-postgres: every function
//! takes the client the caller's transaction runs on (a
//! [`tokio_postgres::Transaction`], or any [`GenericClient`] between
//! `BEGIN` and `COMMIT`, since a change set applies in a savepoint) and
//! runs the core's commands in it, beside the caller's other writes.
//!
//! A lock key is the transaction's advisory lock,
//! `pg_advisory_xact_lock(hashtextextended(key, 0))`, which it holds until
//! it ends, taken before the reads it guards. A change set applies in the
//! savepoint `rules_apply`: a row that moved, a check that fails or a
//! statement the database refuses rolls back to it and releases it, so the
//! caller's transaction goes on.
//!
//! Every value binds as text, as node-pg binds it, so Postgres reads each
//! into the type of the column it meets (a timestamp's ISO text into a
//! `TIMESTAMPTZ`, a UUID's hyphenated text into a `UUID` or a `TEXT`, an
//! object's JSON into a `JSONB`); a row's columns read as `to_jsonb`'s
//! JSON, whatever their types, and its version as the integer it is.

use std::collections::HashMap;

use serde_json::{Map, Value};
use superschematic_engine_pg::{bound, classify, inferred, Cached, Cell as PgCell, Class};
use tokio_postgres::types::{FromSql, Type};
use tokio_postgres::GenericClient;

use crate::convert::{internal, Bind, Cell};
use crate::run::{self, Dialect, Statement, Store};
use crate::sql::Text;
use crate::{
    Caller, ChangeRun, Claim, Command, CreateOptions, Deadline, DeadlineRun, Error, EventRun,
    ExecuteOptions, Executed, Host, Owned, QueuedEvent, Row, SubRow, TableChange,
};

/// The savepoint a change set applies in, named apart from a repository's
/// nested transactions.
const APPLY_SAVEPOINT: &str = "rules_apply";

/// Runs one command on a type of the layout to its outcome in `client`'s
/// transaction: answers its reads, takes its locks, applies its change set
/// whole with each row fenced on its version, and runs it again from fresh
/// state when a row moved, up to [`crate::MAX_ATTEMPTS`] times.
///
/// A command with no request id gets one of the host's, kept for every
/// run; a create with no id gets one when its key is a UUID or a string.
/// The core's refusal, a `busy` one after the last attempt, a `conflict`
/// for a create of a key the table holds, and an `internal` one for a type
/// the layout lacks come back as [`Error::Refused`]; a failure of the
/// database as [`Error::Database`].
pub async fn execute<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    command: Command,
    options: &ExecuteOptions,
) -> Result<Executed, Error> {
    run::execute(host, &PgStore { client }, type_name, command, options).await
}

/// Reads a row through the core as the caller (the core's read, #713) and
/// returns each use's fields it computes through its reads, by use id: a
/// reader's own (Comments' unread). It writes nothing.
pub async fn run_read<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    caller: Caller,
) -> Result<Map<String, Value>, Error> {
    let store = PgStore { client };
    run::run_read(host, &store, type_name, key, caller).await
}

/// Runs an operation of a use on a row and returns its result; null
/// params are `{}`.
#[allow(clippy::too_many_arguments)]
pub async fn run_operation<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
) -> Result<Value, Error> {
    run_operation_with(
        host,
        client,
        type_name,
        key,
        use_id,
        operation,
        params,
        caller,
        &ExecuteOptions::default(),
    )
    .await
}

/// Runs an operation of a use on a row with what the options give it
/// beside, the caller's preconditions among them (D16, D104), and returns
/// its result; null params are `{}`.
#[allow(clippy::too_many_arguments)]
pub async fn run_operation_with<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let store = PgStore { client };
    run::run_operation(
        host, &store, type_name, key, use_id, operation, params, caller, options,
    )
    .await
}

/// Runs an operation of a use on the table as a whole (D104), a command
/// without a row, and returns its result; null params are `{}`. The core
/// reads the table's rows through the read across a table, a page at a
/// time, and writes each row it reaches through a call on that row, each
/// held to its version; one that writes no row applies nothing, so a
/// read-only one (Pool's pick) writes nothing in the transaction. The
/// options' preconditions are refused, since a precondition is a row's.
#[allow(clippy::too_many_arguments)]
pub async fn run_table_operation<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let store = PgStore { client };
    run::run_table_operation(
        host, &store, type_name, use_id, operation, params, caller, options,
    )
    .await
}

/// Creates a row through the core, its uses' create parameters,
/// validation, guards and initializers run, and returns its key: the
/// options' id, or one the adapter made.
pub async fn run_create<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    own: Map<String, Value>,
    caller: Caller,
    options: &CreateOptions,
) -> Result<String, Error> {
    run::run_create(host, &PgStore { client }, type_name, own, caller, options).await
}

/// Updates a row's own fields through the core with a merge patch; a patch
/// that names an owned field is refused (`invalid_instance`).
pub async fn run_update<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    patch: Map<String, Value>,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    run::run_update(
        host,
        &PgStore { client },
        type_name,
        key,
        patch,
        caller,
        options,
    )
    .await
}

/// Deletes a row through the core, its uses' guards run; the options'
/// `soft_delete` stamps it deleted in place of deleting it.
pub async fn run_delete<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    run::run_delete(host, &PgStore { client }, type_name, key, caller, options).await
}

/// Restores a soft-deleted row through the core (#1360), its uses' guards
/// run, with a merge patch of its own fields and the rows its uses bring back
/// with it. The options' `restore` names the columns of the delete's stamp to
/// clear beside the live one, and `own_columns` encodes the patch, as an
/// update's does. A key that holds no soft-deleted row is the core's
/// `not_found`.
pub async fn run_restore<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    patch: Map<String, Value>,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    run::run_restore(
        host,
        &PgStore { client },
        type_name,
        key,
        patch,
        caller,
        options,
    )
    .await
}

/// Runs a create of a row through the core to its change set and applies
/// nothing: what an upsert's insert binds, so the row it inserts holds
/// what a create would have given it. It returns the owned fields the
/// change set gives the row, or the core's refusal; a create with no id
/// runs with none. A change set that writes anything but the one row
/// refuses it as `internal`.
pub async fn prepare_create<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    own: Map<String, Value>,
    caller: Caller,
    options: &CreateOptions,
) -> Result<Owned, Error> {
    run::prepare_create(host, &PgStore { client }, type_name, own, caller, options).await
}

/// Reads a row of a type by its key as the core reads it: its own and
/// owned fields, each column with no value absent, and its version;
/// `None` when the table holds no such row, or none that is live.
pub async fn read_row<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
) -> Result<Option<Row>, Error> {
    run::read_row(host, &PgStore { client }, type_name, key).await
}

/// Reads the rows of one sub-table of a use on a row, as the core reads
/// them (D103): each by its key, in key order, its values by the declared
/// field's name, a column with no value absent. A row of a type the layout
/// lacks has none.
pub async fn read_sub_rows<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    key: &str,
    use_id: &str,
    table: &str,
) -> Result<Vec<SubRow>, Error> {
    run::read_sub_rows_of(host, &PgStore { client }, type_name, key, use_id, table).await
}

/// Runs a due deadline of a row of a type in `client`'s transaction (D103),
/// at the later of the host's time and the time it was armed to fall due
/// at, as `caller`: a behavior worker's handler passes the claim of its
/// message, which the unit that applies the change set spends, and
/// commits. A deadline armed or cleared since the claim runs nothing
/// ([`DeadlineRun::ClaimLost`]); a row or a use that is gone spends the
/// arming and runs nothing ([`DeadlineRun::Gone`]); a fire a guard vetoes
/// releases the claimed message, due again in
/// [`crate::VETOED_RETRY_SECONDS`] and counting no attempt, and runs
/// nothing ([`DeadlineRun::Vetoed`]). Without a claim the deadline runs
/// only while it is armed at its `at`, and its message is spent in the
/// unit. Any other refusal comes back as [`Error::Refused`], nothing
/// applied, and the transaction goes on.
pub async fn run_deadline<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    deadline: &Deadline,
    caller: Caller,
    claim: Option<&Claim>,
) -> Result<DeadlineRun, Error> {
    run::run_deadline(
        host,
        &PgStore { client },
        type_name,
        deadline,
        caller,
        claim,
    )
    .await
}

/// Runs a write of a row of a type in `client`'s transaction (D103): a
/// message of the table's change queue as its trigger wrote it, run as the
/// core's change command at the host's time, as `caller`. The uses that
/// hear the row's writes run on the row as it is now, and the listeners
/// its relations reach on the rows they hold the keys of; a row that is
/// gone runs none of its own and has its deadlines cleared. A behavior
/// worker's handler passes the claim of the message, which the unit that
/// applies the change set spends, and commits; a claim that no longer holds
/// the message runs nothing ([`ChangeRun::ClaimLost`]). Without a claim
/// nothing is spent. A refusal comes back as [`Error::Refused`], nothing
/// applied, and the transaction goes on.
pub async fn run_change<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    change: &TableChange,
    caller: Caller,
    claim: Option<&Claim>,
) -> Result<ChangeRun, Error> {
    run::run_change(host, &PgStore { client }, type_name, change, caller, claim).await
}

/// [`run_change`] with `options`' own and now columns stamped on the write
/// of the changed row, as an operation's are: a behavior worker hands the
/// table's `updatedAt` (D103), as the Go and TypeScript workers do.
pub async fn run_change_with<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    change: &TableChange,
    caller: Caller,
    claim: Option<&Claim>,
    options: &ExecuteOptions,
) -> Result<ChangeRun, Error> {
    run::run_change_with(
        host,
        &PgStore { client },
        type_name,
        change,
        caller,
        claim,
        options,
    )
    .await
}

/// [`run_deadline`] with `options`' own and now columns stamped on the
/// row's write, as an operation's are (D103).
pub async fn run_deadline_with<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    deadline: &Deadline,
    caller: Caller,
    claim: Option<&Claim>,
    options: &ExecuteOptions,
) -> Result<DeadlineRun, Error> {
    run::run_deadline_with(
        host,
        &PgStore { client },
        type_name,
        deadline,
        caller,
        claim,
        options,
    )
    .await
}

/// Spends a worker's claim of a message of a type's event queue in
/// `client`'s transaction (D104): the claimed message deleted by its id and
/// its claim's token, in the transaction the project's handler of the event
/// then runs in, so the handler's writes and the message's completion
/// commit together or not at all. A claim that no longer holds its message
/// spends nothing ([`EventRun::ClaimLost`]), and the handler is not to run.
/// Without a claim nothing is spent. A type whose table keeps no event
/// queue is refused as internal.
pub async fn spend_event<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
    claim: Option<&Claim>,
) -> Result<EventRun, Error> {
    run::spend_event(host, &PgStore { client }, type_name, claim).await
}

/// Reads every message of a type's event queue in `client`'s transaction,
/// in the order written, its `created_at` then its `id` (D104): each its
/// row's key in the core's form, the use, the kind, the command's time and
/// the payload. None for a table with no event queue.
pub async fn read_queued_events<C: GenericClient + Sync>(
    host: &Host<'_>,
    client: &C,
    type_name: &str,
) -> Result<Vec<QueuedEvent>, Error> {
    run::read_queued_events(host, &PgStore { client }, type_name).await
}

/// The store over a client in a transaction.
pub(crate) struct PgStore<'c, C> {
    pub(crate) client: &'c C,
}

impl<C: GenericClient + Sync> PgStore<'_, C> {
    async fn applied(
        &self,
        statement: &Statement,
        prepared: Option<&tokio_postgres::Statement>,
    ) -> Result<bool, tokio_postgres::Error> {
        let values = texts(&statement.values);
        if statement.check {
            let text = format!("SELECT ({}) AS held", statement.text);
            let row = self
                .client
                .query_typed_one(&text, &inferred(&values))
                .await?;
            return Ok(row.try_get::<_, Option<bool>>(0)? == Some(true));
        }
        let changed = match prepared {
            Some(prepared) => self.client.execute(prepared, &bound(&values)).await?,
            None => {
                self.client
                    .execute_typed(&statement.text, &inferred(&values))
                    .await?
            }
        };
        Ok(statement.expect.is_none_or(|expect| changed == expect))
    }

    /// Runs a unit's statements in order; false at the first that changed
    /// another number of rows than it expects, or whose check does not hold.
    /// A write whose text the unit has more than once, as a delete that takes
    /// a thousand rows along has, reuses its prepared statement (#1360).
    /// The caller owns the connection, so no statement can outlive this
    /// unit. One-off reads and writes use the unnamed statement, all of
    /// Parse, Bind and Execute in one exchange.
    async fn unit(&self, statements: &[Statement]) -> Result<bool, tokio_postgres::Error> {
        let mut times: HashMap<&str, usize> = HashMap::new();
        for statement in statements.iter().filter(|statement| !statement.check) {
            *times.entry(&statement.text).or_default() += 1;
        }
        let mut batch = Cached::new(self.client);
        for statement in statements {
            let text = statement.text.as_str();
            let prepared = if !statement.check && times.get(text).is_some_and(|n| *n > 1) {
                Some(batch.prepare(text).await?)
            } else {
                None
            };
            if !self.applied(statement, prepared.as_ref()).await? {
                return Ok(false);
            }
        }
        Ok(true)
    }

    /// Rolls a unit back to its savepoint and releases it. A rollback that
    /// fails (a broken connection) is let go: the caller's transaction is
    /// lost either way, and the error that undid the unit says why.
    async fn undo(&self) {
        let undo =
            format!("ROLLBACK TO SAVEPOINT {APPLY_SAVEPOINT}; RELEASE SAVEPOINT {APPLY_SAVEPOINT}");
        let _ = self.client.batch_execute(&undo).await;
    }
}

impl<C: GenericClient + Sync> Store for PgStore<'_, C> {
    fn dialect(&self) -> Dialect {
        Dialect::Postgres
    }

    fn fenced(&self) -> bool {
        false
    }

    async fn query(&self, text: &str, values: &[Bind]) -> Result<Vec<Vec<Cell>>, Error> {
        let values = texts(values);
        let rows = self.client.query_typed(text, &inferred(&values)).await?;
        rows.iter()
            .map(|row| (0..row.len()).map(|i| cell(row, i)).collect())
            .collect()
    }

    async fn apply(&self, statements: &[Statement]) -> Result<bool, Error> {
        if statements.is_empty() {
            return Ok(true);
        }
        // A savepoint, so a moved row or a failed statement undoes the unit
        // and leaves the caller's transaction going on.
        self.client
            .batch_execute(&format!("SAVEPOINT {APPLY_SAVEPOINT}"))
            .await?;
        match self.unit(statements).await {
            Ok(true) => {}
            Ok(false) => {
                self.undo().await;
                return Ok(false);
            }
            Err(error) => {
                self.undo().await;
                return Err(error.into());
            }
        }
        self.client
            .batch_execute(&format!("RELEASE SAVEPOINT {APPLY_SAVEPOINT}"))
            .await?;
        Ok(true)
    }

    async fn lock(&self, key: &str) -> Result<(), Error> {
        let key = Text(Some(key.to_owned()));
        self.client
            .execute_typed(
                "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
                &inferred(&[key]),
            )
            .await?;
        Ok(())
    }

    fn busy(&self, error: &Error) -> bool {
        busy(error)
    }

    fn constraint(&self, error: &Error) -> Option<String> {
        let Error::Database(error) = error else {
            return None;
        };
        let db = error
            .downcast_ref::<tokio_postgres::Error>()?
            .as_db_error()?;
        (classify(db) == Class::Conflict).then(|| db.message().to_owned())
    }
}

/// Whether an error is another transaction's keeping this one from the
/// database ([`Class::Busy`]: a serialization failure, a deadlock, a lock
/// or statement timeout): the command is refused as `busy`, for the caller
/// to roll back and try again.
fn busy(error: &Error) -> bool {
    match error {
        Error::Database(error) => error
            .downcast_ref::<tokio_postgres::Error>()
            .and_then(tokio_postgres::Error::as_db_error)
            .is_some_and(|db| classify(db) == Class::Busy),
        Error::Refused(_) => false,
    }
}

/// A row's column as a cell, by the column's type: the JSON `to_jsonb`
/// gives, an integer, a boolean, a float or text.
fn cell(row: &tokio_postgres::Row, i: usize) -> Result<Cell, Error> {
    let kind = row.columns()[i].type_();
    let unsupported = || {
        internal(format!(
            "the adapter reads no column of type {}",
            kind.name()
        ))
    };
    if !PgCell::accepts(kind)
        || kind.name() == "citext"
        || matches!(
            *kind,
            Type::VOID | Type::UUID | Type::TIMESTAMPTZ | Type::TIMESTAMP
        )
    {
        return Err(unsupported().into());
    }
    Ok(match row.try_get(i)? {
        PgCell::Null => Cell::Null,
        PgCell::Int(n) => Cell::Int(n),
        PgCell::Bool(b) => Cell::Bool(b),
        PgCell::Float(n) => Cell::Real(n.into()),
        PgCell::Double(n) => Cell::Real(n),
        PgCell::Text(text) => Cell::Text(text.to_owned()),
        PgCell::Json(text) => Cell::Json(serde_json::from_str(text).map_err(|error| {
            internal(format!(
                "Postgres gave JSON the adapter cannot read: {error}"
            ))
        })?),
        PgCell::Uuid(_) | PgCell::Timestamp(_) => return Err(unsupported().into()),
    })
}

/// The values of a statement as the text each binds as.
fn texts(values: &[Bind]) -> Vec<Text> {
    values.iter().map(|value| Text(value.text())).collect()
}

#[cfg(test)]
mod tests {
    //! The Postgres store on the database `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`
    //! names, in a schema of each test's own: its unit and its lock, and the
    //! host loop over a store that moves the row under a command through the
    //! same transaction, so a moved row and a soft delete made under a
    //! command are each deterministic. Skipped, saying so, without the
    //! variable.

    use std::future::Future;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::time::{SystemTime, UNIX_EPOCH};

    use serde_json::json;
    use superschematic_engine_pg::tls_for;
    use tokio_postgres::{Client, Transaction};

    use super::*;
    use crate::tests::{
        alice, both, db_layout, emit_on_toy, own, refusal, transition, KEY, KEY_COLUMN,
    };
    use crate::{Code, TypeSpec, MAX_ATTEMPTS};
    use superschematic_rules::UseSpec;

    /// A server awaits the adapter's futures on any task, so each is Send.
    #[test]
    fn its_futures_are_send() {
        fn send<T: Send>(_: &T) {}
        fn check(
            host: &Host<'_>,
            client: &tokio_postgres::Client,
            tx: &tokio_postgres::Transaction<'_>,
        ) {
            let options = ExecuteOptions::default();
            let command = Command::new(Caller::default(), 0, crate::Action::Define);
            send(&execute(host, client, "Order", command.clone(), &options));
            send(&execute(host, tx, "Order", command, &options));
            send(&run_operation(
                host,
                tx,
                "Order",
                "o1",
                "status",
                "transition",
                Value::Null,
                Caller::default(),
            ));
            send(&run_table_operation(
                host,
                tx,
                "Account",
                "Pool",
                "pick",
                Value::Null,
                Caller::default(),
                &options,
            ));
            send(&read_row(host, tx, "Order", "o1"));
            let deadline = Deadline {
                key: "o1".into(),
                use_id: "Timers".into(),
                name: "respond".into(),
                at: 0,
                payload: Value::Null,
            };
            let claim = Claim {
                id: "m1".into(),
                token: "t1".into(),
            };
            send(&run_deadline(
                host,
                tx,
                "Order",
                &deadline,
                Caller::default(),
                Some(&claim),
            ));
        }
        let _ = check;
    }

    async fn connect(url: &str, schema: Option<&str>) -> Client {
        let (url, tls) = tls_for(url).expect("the TLS");
        let (client, connection) = tokio_postgres::connect(&url, tls)
            .await
            .expect("Postgres connects");
        tokio::spawn(async move {
            let _ = connection.await;
        });
        if let Some(schema) = schema {
            client
                .batch_execute(&format!("SET search_path TO \"{schema}\""))
                .await
                .expect("the search path is set");
        }
        client
    }

    static SCHEMAS: AtomicUsize = AtomicUsize::new(0);

    /// Runs body with the database's URL and a schema of its own holding
    /// the tables of crate::tests::ddl, dropped after whether body passes
    /// or panics; skipped, saying so, without the variable.
    async fn on_postgres<F, Fut>(body: F)
    where
        F: FnOnce(String, String) -> Fut,
        Fut: Future<Output = ()> + Send + 'static,
    {
        let url = match std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL") {
            Ok(url) if !url.is_empty() => url,
            _ => {
                println!("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the behaviors' adapter on Postgres");
                return;
            }
        };
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|since| since.as_nanos())
            .unwrap_or(0);
        let schema = format!(
            "rules_rs_{}_{nanos}_{}",
            std::process::id(),
            SCHEMAS.fetch_add(1, Ordering::SeqCst)
        );
        let admin = connect(&url, None).await;
        admin
            .batch_execute(&format!("CREATE SCHEMA \"{schema}\""))
            .await
            .expect("the schema is made");
        let tables = connect(&url, Some(&schema)).await;
        for ddl in crate::tests::ddl(true) {
            tables.batch_execute(&ddl).await.expect("the table is made");
        }
        let outcome = tokio::spawn(body(url, schema.clone())).await;
        admin
            .batch_execute(&format!("DROP SCHEMA \"{schema}\" CASCADE"))
            .await
            .expect("the schema is dropped");
        if let Err(error) = outcome {
            std::panic::resume_unwind(error.into_panic());
        }
    }

    #[tokio::test]
    async fn one_exchange_preserves_parameter_inference_and_indexed_lookups() {
        on_postgres(|url, schema| async move {
            let mut client = connect(&url, Some(&schema)).await;
            let tx = client.transaction().await.unwrap();
            tx.batch_execute(
                "CREATE TEMP TABLE typed (id UUID PRIMARY KEY, n BIGINT, data JSONB, marked TIMESTAMPTZ);
                 SET LOCAL enable_seqscan = off",
            ).await.unwrap();
            let store = PgStore { client: &tx };
            let uuid = Bind::Text("12345678-1234-5678-9abc-000000000001".into());
            let insert = write("INSERT INTO typed VALUES ($1, $2, $3, $4)", vec![
                uuid.clone(), Bind::Int(9007199254740993), Bind::Text(r#"{"x": 7}"#.into()), Bind::Null,
            ]);
            assert!(store.apply(&[insert]).await.unwrap());
            let values = store.query(
                "SELECT n, data, marked IS NULL, $2::float4, $3::float8, $4::text FROM typed WHERE id = $1",
                &[uuid.clone(), Bind::Real(0.25), Bind::Real(-1.5), Bind::Null],
            ).await.unwrap();
            assert_eq!(values, [vec![Cell::Int(9007199254740993), Cell::Json(json!({"x":7})),
                Cell::Bool(true), Cell::Real(0.25), Cell::Real(-1.5), Cell::Null]]);
            let plan = store.query(
                "EXPLAIN (COSTS OFF) SELECT n FROM typed WHERE id = $1", &[uuid],
            ).await.unwrap();
            let indexed = plan.iter().flatten().any(
                |cell| matches!(cell, Cell::Text(line) if line.contains("Index Cond: (id ="))
            );
            assert!(indexed, "{plan:?}");
            // A driver prepare would make this very query visible to itself.
            let plans = store.query(
                "SELECT count(*) FROM pg_prepared_statements WHERE statement LIKE $1 /* read_probe */",
                &[Bind::Text("%read_probe%".into())],
            ).await.unwrap();
            assert_eq!(plans, [vec![Cell::Int(0)]]);
            tx.rollback().await.unwrap();
        }).await;
    }

    fn write(text: &str, values: Vec<Bind>) -> Statement {
        Statement {
            text: text.into(),
            values,
            expect: Some(1),
            check: false,
        }
    }

    async fn title(tx: &Transaction<'_>, table: &str) -> (String, i64) {
        let row = tx
            .query_one(
                &format!("SELECT title, _version FROM \"{table}\" WHERE id = $1"),
                &[&KEY_COLUMN],
            )
            .await
            .expect("the row reads");
        (row.get(0), row.get(1))
    }

    /// Whether the unit's savepoint is gone, asked inside a savepoint of the
    /// test's own so the refused RELEASE leaves the transaction going on.
    async fn released(tx: &Transaction<'_>) -> bool {
        tx.batch_execute("SAVEPOINT probe")
            .await
            .expect("a savepoint");
        let gone = tx
            .batch_execute("RELEASE SAVEPOINT rules_apply")
            .await
            .is_err();
        tx.batch_execute("ROLLBACK TO SAVEPOINT probe; RELEASE SAVEPOINT probe")
            .await
            .expect("the probe ends");
        gone
    }

    #[tokio::test]
    async fn a_unit_applies_in_a_savepoint_it_releases_and_one_that_fails_rolls_back_leaving_the_transaction_going_on(
    ) {
        on_postgres(|url, schema| async move {
            let mut client = connect(&url, Some(&schema)).await;
            let tx = client.transaction().await.expect("a transaction");
            tx.execute(
                "INSERT INTO toy (id, title) VALUES ($1, 'a')",
                &[&KEY_COLUMN],
            )
            .await
            .expect("a row");
            let store = PgStore { client: &tx };
            let retitle = |to: &str, id: &str| {
                write(
                    &format!("UPDATE toy SET title = '{to}' WHERE id = $1"),
                    vec![Bind::Text(id.into())],
                )
            };

            assert!(store
                .apply(&[retitle("b", KEY_COLUMN)])
                .await
                .expect("applied"));
            assert!(released(&tx).await);
            assert_eq!(title(&tx, "toy").await, ("b".into(), 2));

            assert!(!store
                .apply(&[retitle("c", KEY_COLUMN), retitle("c", "none")])
                .await
                .expect("moved"));
            assert!(released(&tx).await);
            assert_eq!(title(&tx, "toy").await.0, "b");

            let failed = store
                .apply(&[
                    retitle("d", KEY_COLUMN),
                    write("INSERT INTO nowhere VALUES (1)", Vec::new()),
                ])
                .await;
            assert!(matches!(failed, Err(Error::Database(_))), "{failed:?}");
            assert!(released(&tx).await);
            assert_eq!(title(&tx, "toy").await.0, "b");

            let found = |id: &str| Statement {
                text: "EXISTS (SELECT 1 FROM toy WHERE id = $1)".into(),
                values: vec![Bind::Text(id.into())],
                expect: None,
                check: true,
            };
            assert!(!store
                .apply(&[retitle("e", KEY_COLUMN), found("none")])
                .await
                .expect("moved"));
            assert_eq!(title(&tx, "toy").await.0, "b");
            assert!(store
                .apply(&[found(KEY_COLUMN), retitle("f", KEY_COLUMN)])
                .await
                .expect("applied"));
            assert_eq!(title(&tx, "toy").await.0, "f");

            // An empty unit runs no statement: in a transaction a failure
            // aborted, any statement would be refused.
            assert!(tx.batch_execute("SELECT 1 / 0").await.is_err());
            assert!(store.apply(&[]).await.expect("applied"));
            tx.rollback().await.expect("the caller rolls back");
        })
        .await;
    }

    async fn taken_elsewhere(other: &Client, key: &str) -> bool {
        let row = other
            .query_one(
                "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))",
                &[&key],
            )
            .await
            .expect("the lock is tried");
        !row.get::<_, bool>(0)
    }

    #[tokio::test]
    async fn a_lock_is_the_transactions_advisory_lock_on_the_key_which_another_connection_cannot_take_until_it_ends(
    ) {
        on_postgres(|url, schema| async move {
            let mut client = connect(&url, Some(&schema)).await;
            let other = connect(&url, Some(&schema)).await;
            // An advisory lock is the whole database's, so each key is the
            // schema's own: another test holding a key of one name would
            // make a free one look taken.
            let sku = format!("Stock/sku-1/{schema}");
            let tx = client.transaction().await.expect("a transaction");
            PgStore { client: &tx }.lock(&sku).await.expect("locked");
            assert!(taken_elsewhere(&other, &sku).await);
            tx.commit().await.expect("committed");
            assert!(!taken_elsewhere(&other, &sku).await);

            // The toy's create takes its lock before it decides.
            let stock = format!("Stock/s1/{schema}");
            let core = both();
            let mut layout = db_layout();
            if let Some(toy) = layout.types.get_mut("Toy") {
                toy.spec =
                    TypeSpec::new("Toy").with(UseSpec::on_type("Toy", json!({"lock": stock})));
            }
            let host = Host::new(&core, &layout);
            let tx = client.transaction().await.expect("a transaction");
            let options = CreateOptions {
                id: Some(KEY.into()),
                ..CreateOptions::default()
            };
            run_create(
                &host,
                &tx,
                "Toy",
                own(json!({"title": "Desk"})),
                alice(),
                &options,
            )
            .await
            .expect("created");
            assert!(taken_elsewhere(&other, &stock).await);
            tx.commit().await.expect("committed");
            assert!(!taken_elsewhere(&other, &stock).await);
        })
        .await;
    }

    /// A store whose first `moves` applies each find the row moved first, by
    /// a write through the same transaction, as when another command's
    /// write lands between the read and the apply.
    struct Moving<'c, C> {
        inner: PgStore<'c, C>,
        write: String,
        values: Vec<Bind>,
        moves: usize,
        applies: AtomicUsize,
    }

    impl<C: GenericClient + Sync> Store for Moving<'_, C> {
        fn dialect(&self) -> Dialect {
            self.inner.dialect()
        }

        fn fenced(&self) -> bool {
            self.inner.fenced()
        }

        async fn query(&self, text: &str, values: &[Bind]) -> Result<Vec<Vec<Cell>>, Error> {
            self.inner.query(text, values).await
        }

        async fn apply(&self, statements: &[Statement]) -> Result<bool, Error> {
            if self.applies.fetch_add(1, Ordering::SeqCst) < self.moves {
                let values = texts(&self.values);
                self.inner
                    .client
                    .execute(&self.write, &bound(&values))
                    .await?;
            }
            self.inner.apply(statements).await
        }

        async fn lock(&self, key: &str) -> Result<(), Error> {
            self.inner.lock(key).await
        }
    }

    #[tokio::test]
    async fn a_row_that_moved_runs_the_command_again_from_fresh_state_and_one_that_keeps_moving_is_busy_with_nothing_written(
    ) {
        on_postgres(|url, schema| async move {
            let (core, layout) = (both(), db_layout());
            let host = Host::new(&core, &layout).with_clock(|| 5000);
            let mut client = connect(&url, Some(&schema)).await;
            let tx = client.transaction().await.expect("a transaction");
            let options = CreateOptions {
                id: Some(KEY.into()),
                ..CreateOptions::default()
            };
            run_create(
                &host,
                &tx,
                "Order",
                own(json!({"title": "Desk"})),
                alice(),
                &options,
            )
            .await
            .expect("created");
            let bump =
                r#"UPDATE "order" SET title = title || '!', _version = _version + 1 WHERE id = $1"#;
            let moving = |moves: usize| Moving {
                inner: PgStore { client: &tx },
                write: bump.into(),
                values: vec![Bind::Text(KEY_COLUMN.into())],
                moves,
                applies: AtomicUsize::new(0),
            };

            let executed = run::execute(
                &host,
                &moving(1),
                "Order",
                transition("paid"),
                &ExecuteOptions::default(),
            )
            .await
            .expect("applied");
            assert_eq!(executed.attempts, 2);
            assert_eq!(executed.result, json!({"from": "draft", "to": "paid"}));
            // The other write and the command's: both kept, each bumping
            // the version once (the trigger sets what the command sets).
            assert_eq!(title(&tx, "order").await, ("Desk!".into(), 3));

            let mut ship = transition("shipped");
            ship.caller = Caller::new("sam", ["orders.ship"]);
            let refused = refusal(
                run::execute(
                    &host,
                    &moving(MAX_ATTEMPTS),
                    "Order",
                    ship,
                    &ExecuteOptions::default(),
                )
                .await,
            );
            assert_eq!((refused.code, refused.status), (Code::Busy, 503));
            assert!(
                refused
                    .message
                    .contains("it ran 8 times and nothing was written"),
                "{}",
                refused.message
            );
            let status: String = tx
                .query_one(
                    r#"SELECT status FROM "order" WHERE id = $1"#,
                    &[&KEY_COLUMN],
                )
                .await
                .expect("the row reads")
                .get(0);
            assert_eq!(status, "paid");
            assert_eq!(
                title(&tx, "order").await,
                (
                    format!("Desk{}", "!".repeat(1 + MAX_ATTEMPTS)),
                    3 + MAX_ATTEMPTS as i64
                )
            );
            tx.commit().await.expect("committed");
        })
        .await;
    }

    /// The errors a command is refused as `busy` for, raised by the server
    /// with each SQLSTATE: the busy class of the engine's Postgres layer,
    /// and no other.
    #[tokio::test]
    async fn an_error_of_the_busy_class_is_busy_and_no_other_is() {
        on_postgres(|url, schema| async move {
            let client = connect(&url, Some(&schema)).await;
            for (code, want) in [
                ("40001", true),
                ("40P01", true),
                ("55P03", true),
                ("57014", true),
                ("23505", false),
                ("42501", false),
                ("XX000", false),
            ] {
                let error = client
                    .batch_execute(&format!(
                        "DO $$ BEGIN RAISE EXCEPTION 'raised' USING ERRCODE = '{code}'; END $$"
                    ))
                    .await
                    .expect_err("the server raises");
                assert_eq!(busy(&Error::from(error)), want, "{code}");
            }
            assert!(!busy(&Error::from(refusal(Err::<(), _>(Error::from(
                internal("refused")
            ))))));
        })
        .await;
    }

    /// A command whose write waits on another transaction's lock past the
    /// transaction's `lock_timeout` (`55P03`) is refused as `busy`, nothing
    /// of it written, and the caller's transaction goes on, its unit's
    /// savepoint rolled back.
    #[tokio::test]
    async fn a_write_that_waits_past_the_lock_timeout_is_busy_with_nothing_written() {
        on_postgres(|url, schema| async move {
            let (core, layout) = (both(), db_layout());
            let host = Host::new(&core, &layout).with_clock(|| 5000);
            let mut client = connect(&url, Some(&schema)).await;
            let options = CreateOptions {
                id: Some(KEY.into()),
                ..CreateOptions::default()
            };
            let made = client.transaction().await.expect("a transaction");
            run_create(
                &host,
                &made,
                "Order",
                own(json!({"title": "Desk"})),
                alice(),
                &options,
            )
            .await
            .expect("created");
            made.commit().await.expect("committed");
            let mut other = connect(&url, Some(&schema)).await;
            let holder = other.transaction().await.expect("a transaction");
            holder
                .execute(
                    r#"SELECT 1 FROM "order" WHERE id = $1 FOR UPDATE"#,
                    &[&KEY_COLUMN],
                )
                .await
                .expect("the row is locked");

            let tx = client.transaction().await.expect("a transaction");
            tx.batch_execute("SET LOCAL lock_timeout = '100ms'")
                .await
                .expect("the lock timeout is set");
            let refused = refusal(
                execute(
                    &host,
                    &tx,
                    "Order",
                    transition("paid"),
                    &ExecuteOptions::default(),
                )
                .await,
            );
            assert_eq!((refused.code, refused.status), (Code::Busy, 503));
            assert!(
                refused
                    .message
                    .contains("it ran 1 times and nothing was written"),
                "{}",
                refused.message
            );
            let status: String = tx
                .query_one(
                    r#"SELECT status FROM "order" WHERE id = $1"#,
                    &[&KEY_COLUMN],
                )
                .await
                .expect("the transaction goes on")
                .get(0);
            assert_eq!(status, "draft");
            tx.rollback().await.expect("rolled back");
            holder.rollback().await.expect("released");
        })
        .await;
    }

    /// An event of a command whose row moved is written by the run that
    /// applies alone, the moved run's rolled back with its savepoint, and
    /// none of a command that kept moving (D104).
    #[tokio::test]
    async fn an_event_of_a_command_whose_row_moved_is_written_once_and_none_of_one_that_kept_moving(
    ) {
        on_postgres(|url, schema| async move {
            // The toy's create locks a key of the schema's own: an advisory
            // lock is the whole database's.
            let (core, mut layout) = (both(), db_layout());
            if let Some(toy) = layout.types.get_mut("Toy") {
                toy.spec = TypeSpec::new("Toy").with(UseSpec::on_type(
                    "Toy",
                    json!({"lock": format!("Stock/s1/{schema}")}),
                ));
            }
            let host = Host::new(&core, &layout).with_clock(|| 5000);
            let mut client = connect(&url, Some(&schema)).await;
            let tx = client.transaction().await.expect("a transaction");
            let options = CreateOptions {
                id: Some(KEY.into()),
                ..CreateOptions::default()
            };
            run_create(
                &host,
                &tx,
                "Toy",
                own(json!({"title": "Desk"})),
                alice(),
                &options,
            )
            .await
            .expect("created");
            let bump =
                r#"UPDATE toy SET title = title || '!', _version = _version + 1 WHERE id = $1"#;
            let moving = |moves: usize| Moving {
                inner: PgStore { client: &tx },
                write: bump.into(),
                values: vec![Bind::Text(KEY_COLUMN.into())],
                moves,
                applies: AtomicUsize::new(0),
            };
            let executed = run::execute(
                &host,
                &moving(1),
                "Toy",
                emit_on_toy(json!({"n": 1})),
                &ExecuteOptions::default(),
            )
            .await
            .expect("applied");
            assert_eq!(executed.attempts, 2);
            let paid = QueuedEvent {
                key: KEY.into(),
                use_id: "Toy".into(),
                kind: "paid".into(),
                at: 2000,
                payload: json!({"n": 1}),
            };
            assert_eq!(
                read_queued_events(&host, &tx, "Toy").await.expect("read"),
                std::slice::from_ref(&paid)
            );
            let refused = refusal(
                run::execute(
                    &host,
                    &moving(MAX_ATTEMPTS),
                    "Toy",
                    emit_on_toy(json!({"n": 2})),
                    &ExecuteOptions::default(),
                )
                .await,
            );
            assert_eq!(refused.code, Code::Busy);
            assert_eq!(
                read_queued_events(&host, &tx, "Toy").await.expect("read"),
                [paid]
            );
            tx.commit().await.expect("committed");
        })
        .await;
    }

    /// A count read (#587) counts a row's sub-table rows that meet its
    /// condition in SQL, COUNT(*)'s BIGINT read as a whole number, and 0 for
    /// a row that has none.
    #[tokio::test]
    async fn a_count_read_counts_the_rows_that_meet_its_condition() {
        on_postgres(|url, schema| async move {
            use superschematic_rules::{
                Behavior, Condition, ConfigError, ConfigTarget, Core, Cx, Declaration, Hook,
                TableDecl,
            };

            struct Counted;
            impl Behavior for Counted {
                type Config = Value;

                fn declaration(&self) -> Declaration {
                    Declaration::new("Counted")
                        .sub_table(TableDecl::new("notes", "name", ["at"]))
                        .operation("count", false)
                }

                fn parse_config(
                    &self,
                    raw: &Value,
                    _target: &ConfigTarget<'_>,
                ) -> Result<Value, ConfigError> {
                    Ok(raw.clone())
                }

                fn operation(
                    &self,
                    cx: &Cx<'_, Value>,
                    _name: &str,
                    params: &Value,
                ) -> Hook<Value> {
                    let all = cx.count_sub_rows("notes")?;
                    let condition = Condition::new().test("at", "gt", params["since"].clone());
                    let since = cx.count_sub_rows_where("notes", &condition)?;
                    Ok(json!({"all": all, "since": since}))
                }
            }

            let core = Core::new().with(Counted);
            let layout = crate::Layout::from_json(
                r#"{
                    "types": {
                        "Item": {
                            "type": "Item",
                            "table": "item",
                            "key": {"field": "id", "column": "id", "type": "string"},
                            "version": "_version",
                            "uses": [{
                                "id": "Counted",
                                "behavior": "Counted",
                                "member": "counted",
                                "fields": [],
                                "operations": [{"name": "count", "writes": false}],
                                "tables": [{
                                    "name": "notes",
                                    "table": "item_counted_notes",
                                    "row": "item_id",
                                    "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                                    "fields": [
                                        {"name": "at", "field": "at", "column": "at", "type": "Temporal.DateTime", "convert": "epochMillis"}
                                    ]
                                }]
                            }],
                            "spec": {"name": "Item", "uses": [{"behavior": "Counted", "config": {}}]}
                        }
                    }
                }"#,
            )
            .expect("layout parses");
            let mut client = connect(&url, Some(&schema)).await;
            client
                .batch_execute(
                    r#"
                    CREATE TABLE item (id TEXT PRIMARY KEY, _version BIGINT NOT NULL DEFAULT 1);
                    CREATE TABLE item_counted_notes (item_id TEXT NOT NULL, name TEXT NOT NULL, at TIMESTAMPTZ, PRIMARY KEY (item_id, name));
                    INSERT INTO item (id) VALUES ('i1'), ('i2');
                    INSERT INTO item_counted_notes (item_id, name, at) VALUES
                        ('i1', 'n1', '1970-01-01T00:00:01Z'),
                        ('i1', 'n2', '1970-01-01T00:00:05Z'),
                        ('i1', 'n3', '1970-01-01T00:00:09Z');
                    "#,
                )
                .await
                .expect("seed");
            let host = Host::new(&core, &layout);
            let tx = client.transaction().await.expect("a transaction");
            for (key, want) in [
                ("i1", json!({"all": 3, "since": 2})),
                ("i2", json!({"all": 0, "since": 0})),
            ] {
                let ran = run_operation(
                    &host,
                    &tx,
                    "Item",
                    key,
                    "Counted",
                    "count",
                    json!({"since": 4000}),
                    alice(),
                )
                .await
                .expect("count runs");
                assert_eq!(ran, want, "{key}");
            }
            tx.commit().await.expect("committed");
        })
        .await;
    }

    #[tokio::test]
    async fn a_soft_delete_made_under_a_command_moves_the_row_to_not_found() {
        on_postgres(|url, schema| async move {
            let (core, layout) = (both(), db_layout());
            let host = Host::new(&core, &layout);
            let mut client = connect(&url, Some(&schema)).await;
            let tx = client.transaction().await.expect("a transaction");
            let options = CreateOptions {
                id: Some(KEY.into()),
                ..CreateOptions::default()
            };
            run_create(
                &host,
                &tx,
                "Ticket",
                own(json!({"title": "Leak"})),
                alice(),
                &options,
            )
            .await
            .expect("created");
            let deleting = Moving {
                inner: PgStore { client: &tx },
                write: "UPDATE ticket SET deleted_at = $1, _version = _version + 1 WHERE id = $2"
                    .into(),
                values: vec![
                    Bind::Text("2026-10-30T00:00:00.000Z".into()),
                    Bind::Text(KEY_COLUMN.into()),
                ],
                moves: 1,
                applies: AtomicUsize::new(0),
            };
            let command =
                crate::tests::command(crate::tests::invoke("transition", json!({"to": "paid"})));
            let refused = refusal(
                run::execute(
                    &host,
                    &deleting,
                    "Ticket",
                    command,
                    &ExecuteOptions::default(),
                )
                .await,
            );
            assert_eq!(refused.code, Code::NotFound);
            assert_eq!(deleting.applies.load(Ordering::SeqCst), 1);
            let row = tx
                .query_one(
                    "SELECT status, _version FROM ticket WHERE id = $1",
                    &[&KEY_COLUMN],
                )
                .await
                .expect("the row reads");
            assert_eq!(
                (row.get::<_, String>(0).as_str(), row.get::<_, i64>(1)),
                ("draft", 2)
            );
            assert!(read_row(&host, &tx, "Ticket", KEY)
                .await
                .expect("read")
                .is_none());
            tx.commit().await.expect("committed");
        })
        .await;
    }
}
