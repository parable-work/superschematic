//! The adapter over SQLite (D103), through rusqlite: every function takes
//! the connection the caller's transaction runs on (a
//! [`rusqlite::Transaction`] derefs to one) and runs the core's commands
//! on it, beside the caller's other writes. Each returns at once: a
//! connection's work is synchronous, so the host loop runs to its end
//! without an executor.
//!
//! SQLite takes no lock a rule across rows asks for (the store's locks are
//! fenced), and a caller's reads may come before the unit that writes, so
//! the unit begins with a check of each read the command made under a
//! lock: a row still at the version read or still absent, a table that
//! still has rows or still none. A change set applies in the savepoint
//! `rules_apply`, each write's changed rows checked and each check run as
//! `SELECT CASE WHEN (...) THEN 1 ELSE 0 END`; a check that fails or a row
//! that moved rolls back to it and releases it, and the command runs again
//! from fresh state.
//!
//! The caller's transaction is to begin IMMEDIATE
//! (`conn.transaction_with_behavior(TransactionBehavior::Immediate)`;
//! rusqlite's `transaction()` begins DEFERRED). It then holds SQLite's one
//! writer from its start, so two commands on one database run one after
//! the other and each reads what the one before it committed. A DEFERRED
//! transaction reads a snapshot another connection may write past before
//! the unit: its checks pass on that snapshot, and its write is refused
//! with `SQLITE_BUSY`, which refuses the command as `busy`, nothing
//! written, for the caller to roll back and try again.
//!
//! A value binds as its storage class: text, an integer, a real, a boolean
//! as 1 or 0, a timestamp as the text `Date.prototype.toISOString` writes,
//! a UUID as its hyphenated text, an object or an array as its JSON text.

use std::future::Future;
use std::pin::pin;
use std::task::{Context, Poll, Waker};

use rusqlite::types::{Value as SqlValue, ValueRef};
use rusqlite::{params_from_iter, Connection};
use serde_json::{Map, Value};

use crate::convert::{internal, Bind, Cell};
use crate::run::{self, Dialect, Statement, Store};
use crate::{
    Caller, ChangeRun, Claim, Command, CreateOptions, Deadline, DeadlineRun, Error, EventRun,
    ExecuteOptions, Executed, Host, Owned, QueuedEvent, Row, SubRow, TableChange,
};

/// The savepoint a change set applies in.
const APPLY_SAVEPOINT: &str = "rules_apply";

/// Runs one command on a type of the layout to its outcome on `conn`:
/// answers its reads, takes its locks as checks in the unit that writes,
/// applies its change set whole with each row fenced on its version, and
/// runs it again from fresh state when a row moved or a read it made under
/// a lock changed, up to [`crate::MAX_ATTEMPTS`] times.
///
/// A command with no request id gets one of the host's, kept for every
/// run; a create with no id gets one when its key is a UUID or a string.
/// The core's refusal, a `busy` one after the last attempt or when another
/// connection's lock kept the unit from the database (`SQLITE_BUSY`), a
/// `conflict` for a create of a key the table holds, and an `internal` one
/// for a type the layout lacks come back as [`Error::Refused`]; any other
/// failure of the database as [`Error::Database`].
pub fn execute(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    command: Command,
    options: &ExecuteOptions,
) -> Result<Executed, Error> {
    finish(run::execute(
        host,
        &SqliteStore { conn },
        type_name,
        command,
        options,
    ))
}

/// Reads a row through the core as the caller (the core's read, #713) and
/// returns each use's fields it computes through its reads, by use id: a
/// reader's own (Comments' unread). It writes nothing.
pub fn run_read(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    caller: Caller,
) -> Result<Map<String, Value>, Error> {
    let store = SqliteStore { conn };
    finish(run::run_read(host, &store, type_name, key, caller))
}

/// Runs an operation of a use on a row and returns its result; null
/// params are `{}`.
#[allow(clippy::too_many_arguments)]
pub fn run_operation(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
) -> Result<Value, Error> {
    run_operation_with(
        host,
        conn,
        type_name,
        key,
        use_id,
        operation,
        params,
        caller,
        &ExecuteOptions::default(),
    )
}

/// Runs an operation of a use on a row with what the options give it
/// beside, the caller's preconditions among them (D16, D104), and returns
/// its result; null params are `{}`.
#[allow(clippy::too_many_arguments)]
pub fn run_operation_with(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let store = SqliteStore { conn };
    finish(run::run_operation(
        host, &store, type_name, key, use_id, operation, params, caller, options,
    ))
}

/// Runs an operation of a use on the table as a whole (D104), a command
/// without a row, and returns its result; null params are `{}`. The core
/// reads the table's rows through the read across a table, a page at a
/// time, and writes each row it reaches through a call on that row, each
/// held to its version; one that writes no row applies nothing unless it
/// took a lock, in which case its unit checks the fenced reads. The
/// options' preconditions are refused, since a precondition is a row's.
#[allow(clippy::too_many_arguments)]
pub fn run_table_operation(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let store = SqliteStore { conn };
    finish(run::run_table_operation(
        host, &store, type_name, use_id, operation, params, caller, options,
    ))
}

/// Creates a row through the core, its uses' create parameters,
/// validation, guards and initializers run, and returns its key: the
/// options' id, or one the adapter made.
pub fn run_create(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    own: Map<String, Value>,
    caller: Caller,
    options: &CreateOptions,
) -> Result<String, Error> {
    finish(run::run_create(
        host,
        &SqliteStore { conn },
        type_name,
        own,
        caller,
        options,
    ))
}

/// Updates a row's own fields through the core with a merge patch; a patch
/// that names an owned field is refused (`invalid_instance`).
pub fn run_update(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    patch: Map<String, Value>,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    finish(run::run_update(
        host,
        &SqliteStore { conn },
        type_name,
        key,
        patch,
        caller,
        options,
    ))
}

/// Deletes a row through the core, its uses' guards run; the options'
/// `soft_delete` stamps it deleted in place of deleting it.
pub fn run_delete(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    finish(run::run_delete(
        host,
        &SqliteStore { conn },
        type_name,
        key,
        caller,
        options,
    ))
}

/// Restores a soft-deleted row through the core (#1360), its uses' guards
/// run, with a merge patch of its own fields and the rows its uses bring back
/// with it. The options' `restore` names the columns of the delete's stamp to
/// clear beside the live one, and `own_columns` encodes the patch, as an
/// update's does. A key that holds no soft-deleted row is the core's
/// `not_found`.
pub fn run_restore(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    patch: Map<String, Value>,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    finish(run::run_restore(
        host,
        &SqliteStore { conn },
        type_name,
        key,
        patch,
        caller,
        options,
    ))
}

/// Runs a create of a row through the core to its change set and applies
/// nothing: what an upsert's insert binds. It returns the owned fields the
/// change set gives the row, or the core's refusal. A change set that
/// writes anything but the one row, or that read under a lock (which only
/// the unit that writes could check), refuses it as `internal`.
pub fn prepare_create(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    own: Map<String, Value>,
    caller: Caller,
    options: &CreateOptions,
) -> Result<Owned, Error> {
    finish(run::prepare_create(
        host,
        &SqliteStore { conn },
        type_name,
        own,
        caller,
        options,
    ))
}

/// Reads a row of a type by its key as the core reads it: its own and
/// owned fields, each column with no value absent, and its version;
/// `None` when the table holds no such row, or none that is live.
pub fn read_row(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
) -> Result<Option<Row>, Error> {
    finish(run::read_row(host, &SqliteStore { conn }, type_name, key))
}

/// Reads the rows of one sub-table of a use on a row, as the core reads
/// them (D103): each by its key, in key order, its values by the declared
/// field's name, a column with no value absent. A row of a type the layout
/// lacks has none.
pub fn read_sub_rows(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    key: &str,
    use_id: &str,
    table: &str,
) -> Result<Vec<SubRow>, Error> {
    finish(run::read_sub_rows_of(
        host,
        &SqliteStore { conn },
        type_name,
        key,
        use_id,
        table,
    ))
}

/// Runs a due deadline of a row of a type on `conn` (D103), at the later
/// of the host's time and the time it was armed to fall due at, as
/// `caller`, its arming spent in the unit that applies its change set: a
/// claim of its message by its id and token, or, without one, the message
/// armed at its `at`, which is read before each run. A claim lost, a row or
/// a use gone and a fire a guard vetoes run nothing, as Postgres's
/// `run_deadline` says.
pub fn run_deadline(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    deadline: &Deadline,
    caller: Caller,
    claim: Option<&Claim>,
) -> Result<DeadlineRun, Error> {
    finish(run::run_deadline(
        host,
        &SqliteStore { conn },
        type_name,
        deadline,
        caller,
        claim,
    ))
}

/// Runs a write of a row of a type on `conn` (D103): a message of the
/// table's change queue as its trigger wrote it (its images JSON text or
/// objects), run as the core's change command at the host's time, as
/// `caller`, the claim of its message spent in the unit that applies its
/// change set. A claim lost runs nothing, as Postgres's `run_change` says.
pub fn run_change(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    change: &TableChange,
    caller: Caller,
    claim: Option<&Claim>,
) -> Result<ChangeRun, Error> {
    finish(run::run_change(
        host,
        &SqliteStore { conn },
        type_name,
        change,
        caller,
        claim,
    ))
}

/// [`run_change`] with `options`' own and now columns stamped on the write
/// of the changed row, as an operation's are: a behavior worker hands the
/// table's `updatedAt` (D103), as the Go and TypeScript workers do.
pub fn run_change_with(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    change: &TableChange,
    caller: Caller,
    claim: Option<&Claim>,
    options: &ExecuteOptions,
) -> Result<ChangeRun, Error> {
    finish(run::run_change_with(
        host,
        &SqliteStore { conn },
        type_name,
        change,
        caller,
        claim,
        options,
    ))
}

/// [`run_deadline`] with `options`' own and now columns stamped on the
/// row's write, as an operation's are (D103).
pub fn run_deadline_with(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    deadline: &Deadline,
    caller: Caller,
    claim: Option<&Claim>,
    options: &ExecuteOptions,
) -> Result<DeadlineRun, Error> {
    finish(run::run_deadline_with(
        host,
        &SqliteStore { conn },
        type_name,
        deadline,
        caller,
        claim,
        options,
    ))
}

/// Spends a worker's claim of a message of a type's event queue on `conn`
/// (D104), in the transaction the project's handler of the event then runs
/// in, as Postgres's `spend_event` says: a claim lost spends nothing, and
/// without a claim nothing is spent.
pub fn spend_event(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
    claim: Option<&Claim>,
) -> Result<EventRun, Error> {
    finish(run::spend_event(
        host,
        &SqliteStore { conn },
        type_name,
        claim,
    ))
}

/// Reads every message of a type's event queue on `conn` in the order
/// written (D104), as Postgres's `read_queued_events` says: one command's
/// events share a millisecond's `created_at`, which their rowid, the order
/// they were inserted in, breaks.
pub fn read_queued_events(
    host: &Host<'_>,
    conn: &Connection,
    type_name: &str,
) -> Result<Vec<QueuedEvent>, Error> {
    finish(run::read_queued_events(
        host,
        &SqliteStore { conn },
        type_name,
    ))
}

/// Runs the host loop to its end. A SQLite store's every step returns at
/// once, so one poll finishes it; a future that waits all the same is
/// refused as internal rather than spun on.
pub(crate) fn finish<T>(work: impl Future<Output = Result<T, Error>>) -> Result<T, Error> {
    let mut work = pin!(work);
    match work.as_mut().poll(&mut Context::from_waker(Waker::noop())) {
        Poll::Ready(out) => out,
        Poll::Pending => Err(internal("the SQLite store waited, which it never does").into()),
    }
}

/// The store over a connection.
pub(crate) struct SqliteStore<'c> {
    pub(crate) conn: &'c Connection,
}

impl SqliteStore<'_> {
    fn applied(&self, statement: &Statement) -> Result<bool, rusqlite::Error> {
        let values = statement.values.iter().map(sql_value);
        if statement.check {
            let text = format!("SELECT CASE WHEN ({}) THEN 1 ELSE 0 END", statement.text);
            let held: i64 = self
                .conn
                .prepare_cached(&text)?
                .query_row(params_from_iter(values), |row| row.get(0))?;
            return Ok(held == 1);
        }
        let changed = self
            .conn
            .prepare_cached(&statement.text)?
            .execute(params_from_iter(values))?;
        Ok(statement
            .expect
            .is_none_or(|expect| changed as u64 == expect))
    }

    /// Rolls a unit back to its savepoint and releases it; a rollback that
    /// fails is let go, the error that undid the unit being the one
    /// returned.
    fn undo(&self) {
        let undo =
            format!("ROLLBACK TO SAVEPOINT {APPLY_SAVEPOINT}; RELEASE SAVEPOINT {APPLY_SAVEPOINT}");
        let _ = self.conn.execute_batch(&undo);
    }
}

impl Store for SqliteStore<'_> {
    fn dialect(&self) -> Dialect {
        Dialect::Sqlite
    }

    fn fenced(&self) -> bool {
        true
    }

    async fn query(&self, text: &str, values: &[Bind]) -> Result<Vec<Vec<Cell>>, Error> {
        let mut statement = self.conn.prepare_cached(text)?;
        let width = statement.column_count();
        let mut rows = statement.query(params_from_iter(values.iter().map(sql_value)))?;
        let mut out = Vec::new();
        while let Some(row) = rows.next()? {
            let cells = (0..width)
                .map(|i| row.get_ref(i).map(cell))
                .collect::<Result<Vec<_>, _>>()?;
            out.push(cells);
        }
        Ok(out)
    }

    async fn apply(&self, statements: &[Statement]) -> Result<bool, Error> {
        if statements.is_empty() {
            return Ok(true);
        }
        self.conn
            .execute_batch(&format!("SAVEPOINT {APPLY_SAVEPOINT}"))?;
        for statement in statements {
            match self.applied(statement) {
                Ok(true) => {}
                Ok(false) => {
                    self.undo();
                    return Ok(false);
                }
                Err(error) => {
                    self.undo();
                    return Err(error.into());
                }
            }
        }
        self.conn
            .execute_batch(&format!("RELEASE SAVEPOINT {APPLY_SAVEPOINT}"))?;
        Ok(true)
    }

    async fn lock(&self, _key: &str) -> Result<(), Error> {
        // The unit that writes holds the lock instead: the loop checks in
        // it each read made under one.
        Ok(())
    }

    fn busy(&self, error: &Error) -> bool {
        busy(error)
    }

    fn constraint(&self, error: &Error) -> Option<String> {
        let Error::Database(error) = error else {
            return None;
        };
        let error = error.downcast_ref::<rusqlite::Error>()?;
        (error.sqlite_error_code() == Some(rusqlite::ErrorCode::ConstraintViolation))
            .then(|| error.to_string())
    }
}

/// Whether an error is SQLite's `SQLITE_BUSY`, in any of its extended forms
/// (`SQLITE_BUSY_SNAPSHOT`, ...).
fn busy(error: &Error) -> bool {
    match error {
        Error::Database(error) => {
            error
                .downcast_ref::<rusqlite::Error>()
                .and_then(rusqlite::Error::sqlite_error_code)
                == Some(rusqlite::ErrorCode::DatabaseBusy)
        }
        Error::Refused(_) => false,
    }
}

/// A value as SQLite binds it.
fn sql_value(value: &Bind) -> SqlValue {
    match value {
        Bind::Null => SqlValue::Null,
        Bind::Text(text) => SqlValue::Text(text.clone()),
        Bind::Int(n) => SqlValue::Integer(*n),
        Bind::Real(x) => SqlValue::Real(*x),
        Bind::Number(number) => match number.as_i64() {
            Some(n) => SqlValue::Integer(n),
            None => number.as_f64().map_or(SqlValue::Null, SqlValue::Real),
        },
        Bind::Bool(flag) => SqlValue::Integer(i64::from(*flag)),
        Bind::Blob(bytes) => SqlValue::Blob(bytes.clone()),
        // A list SQLite holds as the JSON text of an array (D182).
        Bind::Uuids(ids) => SqlValue::Text(Value::from(ids.clone()).to_string()),
    }
}

/// A column's value as a cell.
fn cell(value: ValueRef<'_>) -> Cell {
    match value {
        ValueRef::Null => Cell::Null,
        ValueRef::Integer(n) => Cell::Int(n),
        ValueRef::Real(x) => Cell::Real(x),
        ValueRef::Text(text) => Cell::Text(String::from_utf8_lossy(text).into_owned()),
        ValueRef::Blob(bytes) => Cell::Blob(bytes.to_vec()),
    }
}

#[cfg(test)]
mod tests {
    //! The SQLite store on a database in memory: its unit, and the host loop
    //! over a store that moves the row under a command through the same
    //! connection, so a moved row, a moved fenced read and a soft delete
    //! made under a command are each deterministic.

    use std::cell::Cell as Count;

    use serde_json::json;

    use super::*;
    use crate::tests::{
        alice, both, db_layout, emit_on_toy, own, refusal, transition, KEY, KEY_COLUMN,
    };
    use crate::{Action, Code, MAX_ATTEMPTS};

    fn open() -> Connection {
        let conn = Connection::open_in_memory().expect("SQLite opens");
        for ddl in crate::tests::ddl(false) {
            conn.execute_batch(&ddl).expect("the table is made");
        }
        conn
    }

    fn write(text: &str, values: Vec<Bind>) -> Statement {
        Statement {
            text: text.into(),
            values,
            expect: Some(1),
            check: false,
        }
    }

    fn title(conn: &Connection, table: &str) -> (String, i64) {
        conn.query_row(
            &format!("SELECT title, _version FROM \"{table}\" WHERE id = ?1"),
            [KEY_COLUMN],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .expect("the row reads")
    }

    fn released(conn: &Connection) -> bool {
        conn.execute_batch("RELEASE SAVEPOINT rules_apply").is_err()
    }

    #[test]
    fn a_unit_applies_in_a_savepoint_it_releases_and_one_that_fails_rolls_back_leaving_the_transaction_going_on(
    ) {
        let conn = open();
        conn.execute_batch("BEGIN").expect("a transaction");
        conn.execute("INSERT INTO toy (id, title) VALUES (?1, 'a')", [KEY_COLUMN])
            .expect("a row");
        let store = SqliteStore { conn: &conn };
        let retitle = |to: &str, id: &str| {
            write(
                &format!("UPDATE toy SET title = '{to}' WHERE id = ?1"),
                vec![Bind::Text(id.into())],
            )
        };

        assert!(finish(store.apply(&[retitle("b", KEY_COLUMN)])).expect("applied"));
        assert!(released(&conn));
        assert_eq!(title(&conn, "toy"), ("b".into(), 2));

        // A write that changes another number of rows than it expects.
        assert!(
            !finish(store.apply(&[retitle("c", KEY_COLUMN), retitle("c", "none")])).expect("moved")
        );
        assert!(released(&conn));
        assert_eq!(title(&conn, "toy").0, "b");

        // A statement the database refuses.
        let failed = finish(store.apply(&[
            retitle("d", KEY_COLUMN),
            write("INSERT INTO nowhere VALUES (1)", Vec::new()),
        ]));
        assert!(matches!(failed, Err(Error::Database(_))), "{failed:?}");
        assert!(released(&conn));
        assert_eq!(title(&conn, "toy").0, "b");

        // A check that is false, then one that holds.
        let found = |id: &str| Statement {
            text: "EXISTS (SELECT 1 FROM toy WHERE id = ?1)".into(),
            values: vec![Bind::Text(id.into())],
            expect: None,
            check: true,
        };
        assert!(!finish(store.apply(&[retitle("e", KEY_COLUMN), found("none")])).expect("moved"));
        assert_eq!(title(&conn, "toy").0, "b");
        assert!(
            finish(store.apply(&[found(KEY_COLUMN), retitle("f", KEY_COLUMN)])).expect("applied")
        );
        assert_eq!(title(&conn, "toy").0, "f");

        // An empty unit applies with nothing to do, and the transaction is
        // the caller's still.
        assert!(finish(store.apply(&[])).expect("applied"));
        assert!(!conn.is_autocommit());
        conn.execute_batch("COMMIT").expect("the caller commits");
    }

    /// A store whose first `moves` applies each find the row moved first,
    /// by a write through the same connection, as when another command's
    /// write lands between the read and the apply.
    struct Moving<'c> {
        inner: SqliteStore<'c>,
        write: String,
        values: Vec<Bind>,
        moves: usize,
        applies: Count<usize>,
    }

    impl<'c> Moving<'c> {
        fn new(conn: &'c Connection, write: &str, values: Vec<Bind>, moves: usize) -> Self {
            Moving {
                inner: SqliteStore { conn },
                write: write.into(),
                values,
                moves,
                applies: Count::new(0),
            }
        }
    }

    impl Store for Moving<'_> {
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
            if self.applies.get() < self.moves {
                let values = self.values.iter().map(sql_value);
                self.inner
                    .conn
                    .execute(&self.write, params_from_iter(values))?;
            }
            self.applies.set(self.applies.get() + 1);
            self.inner.apply(statements).await
        }

        async fn lock(&self, key: &str) -> Result<(), Error> {
            self.inner.lock(key).await
        }
    }

    #[test]
    fn an_unclaimed_deadline_cannot_spend_a_same_time_replacement() {
        let (core, layout) = (both(), db_layout());
        let host = Host::new(&core, &layout).with_clock(|| 5000);
        let conn = open();
        create(&host, &conn, "Toy");
        conn.execute(
            r#"INSERT INTO order_deadline_queue (row_key, use_id, name, at, payload)
               VALUES (?1, 'Toy', 'expire', 3000, '{"n":1}')"#,
            [KEY_COLUMN],
        )
        .expect("armed");
        let moving = Moving::new(
            &conn,
            r#"UPDATE order_deadline_queue SET id = 'new', payload = '{"n":2}'"#,
            Vec::new(),
            1,
        );
        let due = Deadline {
            key: KEY.into(),
            use_id: "Toy".into(),
            name: "expire".into(),
            at: 3000,
            payload: json!({"n":1}),
        };
        let refused = refusal(finish(run::run_deadline(
            &host,
            &moving,
            "Toy",
            &due,
            alice(),
            None,
        )));
        assert_eq!(refused.code, Code::NotFound);
        assert_eq!(moving.applies.get(), 1);
        assert_eq!(title(&conn, "toy").1, 1);
        let id: String = conn
            .query_row("SELECT id FROM order_deadline_queue", [], |row| row.get(0))
            .expect("still armed");
        assert_eq!(id, "new");
    }

    /// An event of a command whose row moved is written by the run that
    /// applies alone, the moved run's undone with its unit, and none of a
    /// command that kept moving (D104).
    #[test]
    fn an_event_of_a_command_whose_row_moved_is_written_once_and_none_of_one_that_kept_moving() {
        let (core, layout) = (both(), db_layout());
        let host = Host::new(&core, &layout).with_clock(|| 5000);
        let conn = open();
        create(&host, &conn, "Toy");
        let bump = r#"UPDATE toy SET title = title || '!', _version = _version + 1 WHERE id = ?1"#;
        let key = vec![Bind::Text(KEY_COLUMN.into())];

        let once = Moving::new(&conn, bump, key.clone(), 1);
        let executed = finish(run::execute(
            &host,
            &once,
            "Toy",
            emit_on_toy(json!({"n": 1})),
            &ExecuteOptions::default(),
        ))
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
            read_queued_events(&host, &conn, "Toy").expect("read"),
            std::slice::from_ref(&paid)
        );

        let always = Moving::new(&conn, bump, key, MAX_ATTEMPTS);
        let refused = refusal(finish(run::execute(
            &host,
            &always,
            "Toy",
            emit_on_toy(json!({"n": 2})),
            &ExecuteOptions::default(),
        )));
        assert_eq!(refused.code, Code::Busy);
        assert_eq!(
            read_queued_events(&host, &conn, "Toy").expect("read"),
            [paid]
        );
    }

    fn create(host: &Host<'_>, conn: &Connection, type_name: &str) {
        let options = CreateOptions {
            id: Some(KEY.into()),
            ..CreateOptions::default()
        };
        run_create(
            host,
            conn,
            type_name,
            own(json!({"title": "Desk"})),
            alice(),
            &options,
        )
        .expect("created");
    }

    #[test]
    fn a_row_that_moved_runs_the_command_again_from_fresh_state_and_one_that_keeps_moving_is_busy_with_nothing_written(
    ) {
        let (core, layout) = (both(), db_layout());
        let host = Host::new(&core, &layout).with_clock(|| 5000);
        let conn = open();
        create(&host, &conn, "Order");
        let bump =
            r#"UPDATE "order" SET title = title || '!', _version = _version + 1 WHERE id = ?1"#;
        let key = vec![Bind::Text(KEY_COLUMN.into())];

        let once = Moving::new(&conn, bump, key.clone(), 1);
        let executed = finish(run::execute(
            &host,
            &once,
            "Order",
            transition("paid"),
            &ExecuteOptions::default(),
        ))
        .expect("applied");
        assert_eq!(executed.attempts, 2);
        assert_eq!(executed.result, json!({"from": "draft", "to": "paid"}));
        // The other write and the command's: both kept.
        assert_eq!(title(&conn, "order"), ("Desk!".into(), 3));

        let always = Moving::new(&conn, bump, key, MAX_ATTEMPTS);
        let mut ship = transition("shipped");
        ship.caller = Caller::new("sam", ["orders.ship"]);
        let refused = refusal(finish(run::execute(
            &host,
            &always,
            "Order",
            ship,
            &ExecuteOptions::default(),
        )));
        assert_eq!((refused.code, refused.status), (Code::Busy, 503));
        assert!(
            refused
                .message
                .contains("it ran 8 times and nothing was written"),
            "{}",
            refused.message
        );
        let status: String = conn
            .query_row(
                r#"SELECT status FROM "order" WHERE id = ?1"#,
                [KEY_COLUMN],
                |row| row.get(0),
            )
            .expect("the row reads");
        assert_eq!(status, "paid");
        assert_eq!(
            title(&conn, "order"),
            (
                format!("Desk{}", "!".repeat(1 + MAX_ATTEMPTS)),
                3 + MAX_ATTEMPTS as i64
            )
        );
    }

    #[test]
    fn a_read_made_under_a_lock_that_moved_before_the_unit_runs_the_command_again_over_the_other_write(
    ) {
        let (core, layout) = (both(), db_layout());
        let host = Host::new(&core, &layout);
        let conn = open();
        // The toy's create decides under the lock Stock/s1 whether its table
        // has rows; another's row lands between that read and the unit.
        let other = Moving::new(
            &conn,
            "INSERT INTO toy (id, title) VALUES ('other', 'Other')",
            Vec::new(),
            1,
        );
        let create = Command::new(
            alice(),
            1000,
            Action::Create {
                id: Some(KEY.into()),
                own: own(json!({"title": "Desk"})),
                params: Map::new(),
            },
        );
        let executed = finish(run::execute(
            &host,
            &other,
            "Toy",
            create,
            &ExecuteOptions::default(),
        ))
        .expect("applied");
        assert_eq!(executed.attempts, 2);
        let seen: String = conn
            .query_row(
                "SELECT toy_seen FROM toy WHERE id = ?1",
                [KEY_COLUMN],
                |row| row.get(0),
            )
            .expect("the row reads");
        assert_eq!(seen, "after");
    }

    /// A SQLite file of a test's own under the temporary directory, removed
    /// with its WAL files when dropped.
    struct File(std::path::PathBuf);

    impl File {
        fn new() -> Self {
            static FILES: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);
            let nanos = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|since| since.as_nanos())
                .unwrap_or(0);
            let n = FILES.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            File(
                std::env::temp_dir()
                    .join(format!("rules_rs_{}_{nanos}_{n}.db", std::process::id())),
            )
        }

        /// A connection to the file that waits up to ten seconds for a lock.
        fn open(&self) -> Connection {
            let conn = Connection::open(&self.0).expect("SQLite opens");
            conn.busy_timeout(std::time::Duration::from_secs(10))
                .expect("a busy timeout");
            conn
        }
    }

    impl Drop for File {
        fn drop(&mut self) {
            for suffix in ["", "-wal", "-shm"] {
                let _ = std::fs::remove_file(format!("{}{suffix}", self.0.display()));
            }
        }
    }

    /// A store that runs `before` once, ahead of its first unit.
    struct Before<'c, F> {
        inner: SqliteStore<'c>,
        before: std::cell::RefCell<Option<F>>,
    }

    impl<F: FnOnce()> Store for Before<'_, F> {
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
            let before = self.before.borrow_mut().take();
            if let Some(before) = before {
                before();
            }
            self.inner.apply(statements).await
        }

        async fn lock(&self, key: &str) -> Result<(), Error> {
            self.inner.lock(key).await
        }

        fn busy(&self, error: &Error) -> bool {
            self.inner.busy(error)
        }

        fn constraint(&self, error: &Error) -> Option<String> {
            self.inner.constraint(error)
        }
    }

    /// A transaction begun DEFERRED, rusqlite's default, reads a snapshot
    /// another connection can commit past before its unit (in WAL mode):
    /// the unit's checks pass on that snapshot, and its write is refused
    /// with `SQLITE_BUSY_SNAPSHOT`. The command is refused as `busy`,
    /// nothing of it written, and not with the database's error.
    #[test]
    fn a_command_in_a_deferred_transaction_another_connection_committed_past_is_busy_with_nothing_written(
    ) {
        let (core, layout) = (both(), db_layout());
        let host = Host::new(&core, &layout);
        let file = File::new();
        let conn = file.open();
        conn.pragma_update(None, "journal_mode", "WAL")
            .expect("WAL mode");
        for ddl in crate::tests::ddl(false) {
            conn.execute_batch(&ddl).expect("the table is made");
        }
        let other = file.open();
        // The toy's create reads under its lock whether its table has rows.
        let create = |id: Option<&str>| {
            Command::new(
                alice(),
                1000,
                Action::Create {
                    id: id.map(str::to_owned),
                    own: own(json!({"title": "Desk"})),
                    params: Map::new(),
                },
            )
        };
        conn.execute_batch("BEGIN DEFERRED").expect("a transaction");
        // After the command's reads and before its unit, another's create
        // runs whole on the other connection and commits.
        let store = Before {
            inner: SqliteStore { conn: &conn },
            before: std::cell::RefCell::new(Some(|| {
                let tx = other.unchecked_transaction().expect("a transaction");
                finish(run::execute(
                    &host,
                    &SqliteStore { conn: &tx },
                    "Toy",
                    create(None),
                    &ExecuteOptions::default(),
                ))
                .expect("the other's create applies");
                tx.commit().expect("the other commits");
            })),
        };
        let refused = refusal(finish(run::execute(
            &host,
            &store,
            "Toy",
            create(Some(KEY)),
            &ExecuteOptions::default(),
        )));
        assert_eq!((refused.code, refused.status), (Code::Busy, 503));
        assert!(
            refused
                .message
                .contains("it ran 1 times and nothing was written"),
            "{}",
            refused.message
        );
        conn.execute_batch("ROLLBACK")
            .expect("the caller rolls back");
        let ids: Vec<String> = conn
            .prepare("SELECT id FROM toy")
            .expect("the read prepares")
            .query_map([], |row| row.get(0))
            .expect("the read runs")
            .collect::<Result<_, _>>()
            .expect("the ids read");
        assert_eq!(ids.len(), 1);
        assert_ne!(ids[0], KEY_COLUMN);
    }

    #[test]
    fn a_soft_deletable_tables_deleted_row_is_not_found_and_a_soft_delete_made_under_a_command_moves_it_to_not_found(
    ) {
        let (core, layout) = (both(), db_layout());
        let host = Host::new(&core, &layout);
        let conn = open();
        create(&host, &conn, "Ticket");
        let soft = "UPDATE ticket SET deleted_at = ?1, _version = _version + 1 WHERE id = ?2";
        let values = vec![
            Bind::Text("2026-10-30T00:00:00.000Z".into()),
            Bind::Text(KEY_COLUMN.into()),
        ];
        let deleting = Moving::new(&conn, soft, values, 1);
        let command =
            crate::tests::command(crate::tests::invoke("transition", json!({"to": "paid"})));
        let refused = refusal(finish(run::execute(
            &host,
            &deleting,
            "Ticket",
            command,
            &ExecuteOptions::default(),
        )));
        assert_eq!(refused.code, Code::NotFound);
        assert_eq!(deleting.applies.get(), 1);
        let (status, version): (String, i64) = conn
            .query_row(
                "SELECT status, _version FROM ticket WHERE id = ?1",
                [KEY_COLUMN],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .expect("the row reads");
        assert_eq!((status.as_str(), version), ("draft", 2));
        assert!(read_row(&host, &conn, "Ticket", KEY)
            .expect("read")
            .is_none());
        let refused = refusal(run_operation(
            &host,
            &conn,
            "Ticket",
            KEY,
            "status",
            "transition",
            json!({"to": "paid"}),
            alice(),
        ));
        assert_eq!(refused.code, Code::NotFound);
    }

    #[test]
    fn sqlite_fenced_multi_row_and_beside_sub_row_reads_retry_on_concurrent_mutation() {
        use superschematic_rules::{
            Behavior, ConfigError, ConfigTarget, Core, Cx, Declaration, Hook, TableRef,
        };

        struct LockedReadsBehavior;
        impl Behavior for LockedReadsBehavior {
            type Config = Value;

            fn declaration(&self) -> Declaration {
                Declaration::new("LockedReads")
                    .field("tag")
                    .table("notes")
                    .operation("linked", false)
                    .operation("holding", false)
                    .operation("refs", false)
                    .table_operation("rows", false)
                    .beside_operation("sub")
            }

            fn parse_config(
                &self,
                raw: &Value,
                _target: &ConfigTarget<'_>,
            ) -> Result<Value, ConfigError> {
                Ok(raw.clone())
            }

            fn operation(&self, cx: &Cx<'_, Value>, name: &str, params: &Value) -> Hook<Value> {
                cx.lock("LockedReads/fence")?;
                match name {
                    "linked" => {
                        let page = if params["caller"] == true {
                            let request = superschematic_rules::ReadRequest::Linked {
                                type_name: "Item".into(),
                                field: "ownerId".into(),
                                key: "filtered".into(),
                                after: Some("f0".into()),
                                limit: 1,
                                as_caller: true,
                            };
                            let superschematic_rules::Answer::Linked(page) = cx.read(&request)?
                            else {
                                panic!("a linked page");
                            };
                            page
                        } else {
                            cx.read_linked("Item", "ownerId", "u1", None)?
                        };
                        Ok(json!({
                            "keys": page.rows.iter().map(|r| r.key.as_str()).collect::<Vec<_>>(),
                            "more": page.more
                        }))
                    }
                    "holding" => {
                        let page =
                            cx.read_holding("Item", "LockedReads", "tag", &json!("hot"), None)?;
                        Ok(json!({
                            "keys": page.rows.iter().map(|r| r.key.as_str()).collect::<Vec<_>>(),
                            "more": page.more
                        }))
                    }
                    "rows" => {
                        let mut equal = Map::new();
                        equal.insert("ownerId".into(), json!("u1"));
                        let tables = if params["withSub"].as_bool() == Some(true) {
                            vec![TableRef::new("LockedReads", "notes")]
                        } else {
                            Vec::new()
                        };
                        let page = cx.read_rows("Item", &equal, &tables, None)?;
                        Ok(json!({
                            "keys": page.rows.iter().map(|r| r.key.as_str()).collect::<Vec<_>>(),
                            "notes": page.rows.iter().map(|r| {
                                r.tables.get("LockedReads").and_then(|t| t.get("notes")).cloned().unwrap_or_default()
                            }).collect::<Vec<_>>()
                        }))
                    }
                    "sub" => {
                        let rows = cx.sub_rows("notes")?;
                        Ok(json!({ "notes": rows }))
                    }
                    "refs" => {
                        let owner = params["owner"].as_str().unwrap_or_default();
                        let page = cx.read_linked("Ref", "ownerId", owner, None)?;
                        Ok(json!({
                            "keys": page.rows.iter().map(|r| r.key.as_str()).collect::<Vec<_>>()
                        }))
                    }
                    _ => Err(superschematic_rules::Refusal::internal("unknown op").into()),
                }
            }
        }

        let core = Core::new().with(LockedReadsBehavior);
        let layout = crate::Layout::from_json(
            r#"{
                "types": {
                    "Item": {
                        "type": "Item",
                        "table": "item",
                        "key": {"field": "id", "column": "id", "type": "string"},
                        "version": "_version",
                        "own": [{"field": "ownerId", "column": "owner_id", "type": "string"}],
                        "uses": [{
                            "id": "LockedReads",
                            "behavior": "LockedReads",
                            "member": "lr",
                            "fields": [{"name": "tag", "field": "lrTag", "column": "lr_tag", "type": "string"}],
                            "operations": [
                                {"name": "linked", "writes": false},
                                {"name": "holding", "writes": false},
                                {"name": "refs", "writes": false},
                                {"name": "rows", "writes": false, "scope": "table"},
                                {"name": "sub", "writes": true}
                            ],
                            "tables": [{
                                "name": "notes",
                                "table": "item_lr_notes",
                                "row": "item_id",
                                "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                                "fields": [{"name": "body", "field": "body", "column": "body", "type": "string"}]
                            }]
                        }],
                        "spec": {
                            "name": "Item",
                            "uses": [{"behavior": "LockedReads", "config": {}}]
                        }
                    },
                    "Ref": {
                        "type": "Ref",
                        "table": "ref",
                        "key": {"field": "id", "column": "id", "type": "string"},
                        "version": "",
                        "own": [
                            {"field": "ownerId", "column": "owner_id", "type": "string"},
                            {"field": "label", "column": "label", "type": "string"}
                        ],
                        "uses": [],
                        "spec": {"name": "Ref"}
                    }
                }
            }"#,
        )
        .expect("layout parses");

        let conn = Connection::open_in_memory().expect("SQLite opens");
        conn.execute_batch(
            r#"
            CREATE TABLE "item" (id TEXT PRIMARY KEY, owner_id TEXT, lr_tag TEXT, _version INTEGER NOT NULL DEFAULT 1);
            CREATE TABLE "item_lr_notes" (item_id TEXT NOT NULL, name TEXT NOT NULL, body TEXT, PRIMARY KEY (item_id, name));
            INSERT INTO "item" (id, owner_id, lr_tag, _version) VALUES ('i1', 'u1', 'hot', 1);
            INSERT INTO "item_lr_notes" (item_id, name, body) VALUES ('i1', 'n1', 'hello');
            "#,
        )
        .expect("seed");
        let host = Host::new(&core, &layout);

        // 1. linked under lock retries when a concurrent insert adds a matching row.
        let inserting_linked = Moving::new(
            &conn,
            r#"INSERT INTO "item" (id, owner_id, lr_tag, _version) VALUES ('i2', 'u1', 'cold', 1)"#,
            Vec::new(),
            1,
        );
        let res = finish(run::execute(
            &host,
            &inserting_linked,
            "Item",
            Command::new(
                alice(),
                1000,
                Action::Operation {
                    key: "i1".into(),
                    use_id: "LockedReads".into(),
                    operation: "linked".into(),
                    params: json!({}),
                },
            ),
            &ExecuteOptions::default(),
        ))
        .expect("linked succeeds after retry");
        assert_eq!(res.attempts, 2);
        assert_eq!(res.result, json!({"keys": ["i1", "i2"], "more": false}));

        // Filtered pages hold the same caller predicate and parameters
        // across row, count and more checks. A hidden change is immaterial.
        conn.execute_batch(
            "INSERT INTO item (id, owner_id, lr_tag) VALUES
                ('f0', 'filtered', 'shown'), ('f1', 'filtered', 'hidden')",
        )
        .expect("filtered rows");
        for (sql, keys, more, attempts) in [
            (
                "INSERT INTO item (id, owner_id, lr_tag) VALUES ('f3', 'filtered', 'hidden')",
                json!([]),
                false,
                1,
            ),
            (
                "INSERT INTO item (id, owner_id, lr_tag) VALUES ('f2', 'filtered', 'shown')",
                json!(["f2"]),
                false,
                2,
            ),
            (
                "INSERT INTO item (id, owner_id, lr_tag) VALUES ('f4', 'filtered', 'shown')",
                json!(["f2"]),
                true,
                2,
            ),
            (
                "UPDATE item SET lr_tag = 'hidden' WHERE id = 'f2'",
                json!(["f4"]),
                false,
                2,
            ),
        ] {
            use std::sync::atomic::{AtomicUsize, Ordering};
            let calls = AtomicUsize::new(0);
            let filtered = Host::new(&core, &layout).with_read_filter(|name, offset| {
                assert_eq!((name, offset), ("Item", 2));
                calls.fetch_add(1, Ordering::Relaxed);
                Ok((vec!["lr_tag = ?3".into()], vec![json!("shown")]))
            });
            let result = finish(run::execute(
                &filtered,
                &Moving::new(&conn, sql, Vec::new(), 1),
                "Item",
                Command::new(
                    alice(),
                    1000,
                    Action::Operation {
                        key: "i1".into(),
                        use_id: "LockedReads".into(),
                        operation: "linked".into(),
                        params: json!({"caller": true}),
                    },
                ),
                &ExecuteOptions::default(),
            ))
            .expect("the caller sees the filtered page");
            assert_eq!(result.attempts, attempts, "{sql}");
            assert_eq!(
                calls.load(Ordering::Relaxed),
                attempts,
                "one filter per read"
            );
            assert_eq!(result.result, json!({"keys":keys,"more":more}), "{sql}");
        }
        conn.execute_batch("DELETE FROM item WHERE owner_id = 'filtered'")
            .expect("clean up");

        // 2. holding under lock retries when a concurrent insert adds a matching row.
        let inserting_holding = Moving::new(
            &conn,
            r#"INSERT INTO "item" (id, owner_id, lr_tag, _version) VALUES ('i3', 'u2', 'hot', 1)"#,
            Vec::new(),
            1,
        );
        let res = finish(run::execute(
            &host,
            &inserting_holding,
            "Item",
            Command::new(
                alice(),
                1000,
                Action::Operation {
                    key: "i1".into(),
                    use_id: "LockedReads".into(),
                    operation: "holding".into(),
                    params: json!({}),
                },
            ),
            &ExecuteOptions::default(),
        ))
        .expect("holding succeeds after retry");
        assert_eq!(res.attempts, 2);
        assert_eq!(res.result, json!({"keys": ["i1", "i3"], "more": false}));

        // 3. rows (with beside-writing sub-table) under lock retries when a sub-row mutates without bumping parent version.
        let mutating_sub_for_rows = Moving::new(
            &conn,
            r#"UPDATE "item_lr_notes" SET body = 'updated' WHERE item_id = 'i1' AND name = 'n1'"#,
            Vec::new(),
            1,
        );
        let res = finish(run::execute(
            &host,
            &mutating_sub_for_rows,
            "Item",
            Command::new(
                alice(),
                1000,
                Action::TableOperation {
                    use_id: "LockedReads".into(),
                    operation: "rows".into(),
                    params: json!({"withSub": true}),
                },
            ),
            &ExecuteOptions::default(),
        ))
        .expect("rows with beside sub-table succeeds after retry");
        assert_eq!(res.attempts, 2);
        assert_eq!(
            res.result["notes"][0][0]["values"]["body"],
            json!("updated")
        );

        // 4. beside-writing subRows under lock retries when a sub-row is inserted without bumping parent version.
        let inserting_sub = Moving::new(
            &conn,
            r#"INSERT INTO "item_lr_notes" (item_id, name, body) VALUES ('i1', 'n2', NULL)"#,
            Vec::new(),
            1,
        );
        let res = finish(run::execute(
            &host,
            &inserting_sub,
            "Item",
            Command::new(
                alice(),
                1000,
                Action::Operation {
                    key: "i1".into(),
                    use_id: "LockedReads".into(),
                    operation: "sub".into(),
                    params: json!({}),
                },
            ),
            &ExecuteOptions::default(),
        ))
        .expect("beside subRows succeeds after retry");
        assert_eq!(res.attempts, 2);
        let notes = res.result["notes"].as_array().expect("notes array");
        assert_eq!(notes.len(), 2);
        assert_eq!(notes[1]["key"], json!("n2"));

        // 5. Each write another makes between the read and the unit runs
        // the command again: a row inserted into a rows page; a row of a
        // page written, on a column the read does not filter by, which
        // moves its version alone; and a row of a page deleted.
        let rows = |write: &str| {
            let moving = Moving::new(&conn, write, Vec::new(), 1);
            finish(run::execute(
                &host,
                &moving,
                "Item",
                Command::new(
                    alice(),
                    1000,
                    Action::TableOperation {
                        use_id: "LockedReads".into(),
                        operation: "rows".into(),
                        params: json!({}),
                    },
                ),
                &ExecuteOptions::default(),
            ))
        };
        let res = rows(
            r#"INSERT INTO "item" (id, owner_id, lr_tag, _version) VALUES ('i4', 'u1', 'cold', 1)"#,
        )
        .expect("rows succeeds after an insert");
        assert_eq!(res.attempts, 2);
        assert_eq!(res.result["keys"], json!(["i1", "i2", "i4"]));
        let res =
            rows(r#"UPDATE "item" SET lr_tag = 'warm', _version = _version + 1 WHERE id = 'i2'"#)
                .expect("rows succeeds after a write of a row of the page");
        assert_eq!(res.attempts, 2);
        assert_eq!(res.result["keys"], json!(["i1", "i2", "i4"]));
        let res = rows(r#"DELETE FROM "item" WHERE id = 'i4'"#)
            .expect("rows succeeds after a delete of a row of the page");
        assert_eq!(res.attempts, 2);
        assert_eq!(res.result["keys"], json!(["i1", "i2"]));

        // 6. A table the layout holds read-only (D152) has no version
        // column: nothing in a row says it moved, so a page of its rows
        // read under a lock is refused, not checked by key alone. A page
        // of none is held whole by what matches.
        conn.execute_batch(
            r#"
            CREATE TABLE "ref" (id TEXT PRIMARY KEY, owner_id TEXT, label TEXT);
            INSERT INTO "ref" (id, owner_id, label) VALUES ('r1', 'u1', 'first');
            "#,
        )
        .expect("seed the read-only table");
        let refs = |owner: &str| {
            let quiet = Moving::new(&conn, "SELECT 1", Vec::new(), 0);
            finish(run::execute(
                &host,
                &quiet,
                "Item",
                Command::new(
                    alice(),
                    1000,
                    Action::Operation {
                        key: "i1".into(),
                        use_id: "LockedReads".into(),
                        operation: "refs".into(),
                        params: json!({ "owner": owner }),
                    },
                ),
                &ExecuteOptions::default(),
            ))
        };
        let refused = refs("u1").expect_err("a page of rows of a table with no version is refused");
        assert!(
            format!("{refused:?}").contains("a read under a lock of rows of ref, which has no version column, cannot be checked when the command writes"),
            "{refused:?}"
        );
        let none = refs("nobody").expect("a page of no rows is checked");
        assert_eq!(none.attempts, 1);
        assert_eq!(none.result, json!({"keys": []}));
    }

    /// A sub-table read by a condition (#588) selects the rows that meet it
    /// alone, a timestamp compared by its instant whatever form its text
    /// takes; under a lock a beside-writing use's read is held to the rows
    /// that meet it, so a concurrent insert of one that does not leaves the
    /// command as it ran, and one of a row that does runs it again.
    #[test]
    fn sqlite_sub_rows_read_by_a_condition_answers_and_holds_the_rows_that_meet_it() {
        use superschematic_rules::{
            Behavior, Condition, ConfigError, ConfigTarget, Core, Cx, Declaration, Hook, TableDecl,
        };

        struct Windowed;
        impl Behavior for Windowed {
            type Config = Value;

            fn declaration(&self) -> Declaration {
                Declaration::new("Windowed")
                    .sub_table(TableDecl::new("notes", "name", ["body", "at"]))
                    .beside_operation("recent")
            }

            fn parse_config(
                &self,
                raw: &Value,
                _target: &ConfigTarget<'_>,
            ) -> Result<Value, ConfigError> {
                Ok(raw.clone())
            }

            fn operation(&self, cx: &Cx<'_, Value>, _name: &str, params: &Value) -> Hook<Value> {
                cx.lock("Windowed/fence")?;
                let condition = Condition::new()
                    .test("at", "gt", params["since"].clone())
                    .test("body", "ne", json!("skip"));
                let rows = cx.sub_rows_where("notes", &condition)?;
                Ok(json!(rows
                    .iter()
                    .map(|row| row.key.as_str())
                    .collect::<Vec<_>>()))
            }
        }

        let core = Core::new().with(Windowed);
        let layout = crate::Layout::from_json(
            r#"{
                "types": {
                    "Item": {
                        "type": "Item",
                        "table": "item",
                        "key": {"field": "id", "column": "id", "type": "string"},
                        "version": "_version",
                        "uses": [{
                            "id": "Windowed",
                            "behavior": "Windowed",
                            "member": "windowed",
                            "fields": [],
                            "operations": [{"name": "recent", "writes": true}],
                            "tables": [{
                                "name": "notes",
                                "table": "item_windowed_notes",
                                "row": "item_id",
                                "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                                "fields": [
                                    {"name": "body", "field": "body", "column": "body", "type": "string"},
                                    {"name": "at", "field": "at", "column": "at", "type": "Temporal.DateTime", "convert": "epochMillis"}
                                ]
                            }]
                        }],
                        "spec": {"name": "Item", "uses": [{"behavior": "Windowed", "config": {}}]}
                    }
                }
            }"#,
        )
        .expect("layout parses");
        let conn = Connection::open_in_memory().expect("SQLite opens");
        conn.execute_batch(
            r#"
            CREATE TABLE "item" (id TEXT PRIMARY KEY, _version INTEGER NOT NULL DEFAULT 1);
            CREATE TABLE "item_windowed_notes" (item_id TEXT NOT NULL, name TEXT NOT NULL, body TEXT, at TEXT, PRIMARY KEY (item_id, name));
            INSERT INTO "item" (id, _version) VALUES ('i1', 1);
            INSERT INTO "item_windowed_notes" (item_id, name, body, at) VALUES
                ('i1', 'n1', 'old', '1970-01-01T00:00:01.000Z'),
                ('i1', 'n2', NULL, '1970-01-01T00:00:05.000Z'),
                ('i1', 'n3', 'skip', '1970-01-01T00:00:06.000Z'),
                ('i1', 'n4', 'late', '1970-01-01T00:00:09Z');
            "#,
        )
        .expect("seed");
        let host = Host::new(&core, &layout);
        let recent = |store: &Moving<'_>| {
            finish(run::execute(
                &host,
                store,
                "Item",
                Command::new(
                    alice(),
                    10_000,
                    Action::Operation {
                        key: "i1".into(),
                        use_id: "Windowed".into(),
                        operation: "recent".into(),
                        params: json!({"since": 4000}),
                    },
                ),
                &ExecuteOptions::default(),
            ))
            .expect("recent runs")
        };

        // A row inserted under the lock that does not meet the condition
        // leaves the check as it was.
        let early = Moving::new(
            &conn,
            r#"INSERT INTO "item_windowed_notes" (item_id, name, body, at) VALUES ('i1', 'n5', 'early', '1970-01-01T00:00:02.000Z')"#,
            Vec::new(),
            1,
        );
        let ran = recent(&early);
        assert_eq!((ran.attempts, ran.result), (1, json!(["n2", "n4"])));

        // One that meets it runs the command again, which reads it.
        let late = Moving::new(
            &conn,
            r#"INSERT INTO "item_windowed_notes" (item_id, name, body, at) VALUES ('i1', 'n6', 'new', '1970-01-01T00:00:07.000Z')"#,
            Vec::new(),
            1,
        );
        let ran = recent(&late);
        assert_eq!((ran.attempts, ran.result), (2, json!(["n2", "n4", "n6"])));
    }

    /// A count read (#587) counts the rows of a row's sub-table that meet
    /// its condition in SQL, a timestamp compared by its instant; a test
    /// the adapter cannot map refuses the command as internal, since a
    /// count holds no rows for the core to apply it to. Under a lock the
    /// unit checks the count, so a concurrent insert of a row the condition
    /// leaves out leaves the command as it ran, and one of a row it counts
    /// runs it again, though neither moves the row's version.
    #[test]
    fn sqlite_count_read_counts_the_rows_that_meet_its_condition_and_is_checked_under_a_lock() {
        use superschematic_rules::{
            Behavior, Condition, ConfigError, ConfigTarget, Core, Cx, Declaration, Hook, TableDecl,
        };

        struct Counted;
        impl Behavior for Counted {
            type Config = Value;

            fn declaration(&self) -> Declaration {
                Declaration::new("Counted")
                    .sub_table(TableDecl::new("notes", "name", ["body", "at"]))
                    .operation("count", false)
            }

            fn parse_config(
                &self,
                raw: &Value,
                _target: &ConfigTarget<'_>,
            ) -> Result<Value, ConfigError> {
                Ok(raw.clone())
            }

            fn operation(&self, cx: &Cx<'_, Value>, _name: &str, params: &Value) -> Hook<Value> {
                cx.lock("Counted/fence")?;
                let all = cx.count_sub_rows("notes")?;
                let mut condition = Condition::new().test("at", "gt", params["since"].clone());
                if let Some(body) = params.get("body") {
                    condition = condition.test("body", "lt", body.clone());
                }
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
                                    {"name": "body", "field": "body", "column": "body", "type": "Generic.JSON"},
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
        let conn = Connection::open_in_memory().expect("SQLite opens");
        conn.execute_batch(
            r#"
            CREATE TABLE "item" (id TEXT PRIMARY KEY, _version INTEGER NOT NULL DEFAULT 1);
            CREATE TABLE "item_counted_notes" (item_id TEXT NOT NULL, name TEXT NOT NULL, body TEXT, at TEXT, PRIMARY KEY (item_id, name));
            INSERT INTO "item" (id, _version) VALUES ('i1', 1);
            INSERT INTO "item_counted_notes" (item_id, name, at) VALUES
                ('i1', 'n1', '1970-01-01T00:00:01.000Z'),
                ('i1', 'n2', '1970-01-01T00:00:05.000Z'),
                ('i1', 'n3', '1970-01-01T00:00:09Z');
            "#,
        )
        .expect("seed");
        let host = Host::new(&core, &layout);
        let count = |store: &Moving<'_>, params: Value| {
            finish(run::execute(
                &host,
                store,
                "Item",
                Command::new(
                    alice(),
                    10_000,
                    Action::Operation {
                        key: "i1".into(),
                        use_id: "Counted".into(),
                        operation: "count".into(),
                        params,
                    },
                ),
                &ExecuteOptions::default(),
            ))
        };

        // A row inserted under the lock that the condition leaves out moves
        // the whole count, which the check holds.
        let early = Moving::new(
            &conn,
            r#"INSERT INTO "item_counted_notes" (item_id, name, at) VALUES ('i1', 'n4', '1970-01-01T00:00:02.000Z')"#,
            Vec::new(),
            1,
        );
        let ran = count(&early, json!({"since": 4000})).expect("count runs");
        assert_eq!(
            (ran.attempts, ran.result),
            (2, json!({"all": 4, "since": 2}))
        );
        let still = Moving::new(&conn, "", Vec::new(), 0);
        let ran = count(&still, json!({"since": 4000})).expect("count runs");
        assert_eq!(
            (ran.attempts, ran.result),
            (1, json!({"all": 4, "since": 2}))
        );

        // A JSON column's order maps nothing, so a count by it is refused.
        let Err(crate::Error::Refused(refused)) =
            count(&still, json!({"since": 4000, "body": "x"}))
        else {
            panic!("a test the adapter cannot map is refused");
        };
        assert_eq!(refused.code, superschematic_rules::Code::Internal);
        assert_eq!(
            refused.message,
            r#"rules: a count of Item's sub-table notes tests body lt "x", which the adapter cannot apply in SQL, and a count holds no rows for the core to apply it to (#587)"#
        );
    }

    /// A page of a sub-table read under a lock (#1360) is held to the rows
    /// it read, with the values it read: a row past the page that is made,
    /// changed or taken leaves the command as it ran, as does a value the
    /// page left out; a row of the page that changes or goes, one made
    /// within it, and one made at the end of a page that was not full run
    /// it again.
    #[test]
    fn sqlite_holds_a_page_of_sub_rows_read_under_a_lock_to_its_own_rows() {
        use superschematic_rules::{
            Behavior, Condition, ConfigError, ConfigTarget, Core, Cx, Declaration, Hook,
            SubRowsPage, TableDecl,
        };

        struct Paged;
        impl Behavior for Paged {
            type Config = Value;

            fn declaration(&self) -> Declaration {
                Declaration::new("Paged")
                    .sub_table(TableDecl::new("notes", "name", ["body", "mark"]))
                    .beside_operation("page")
            }

            fn parse_config(
                &self,
                raw: &Value,
                _target: &ConfigTarget<'_>,
            ) -> Result<Value, ConfigError> {
                Ok(raw.clone())
            }

            fn operation(&self, cx: &Cx<'_, Value>, _name: &str, params: &Value) -> Hook<Value> {
                cx.lock("Paged/fence")?;
                let mut page = SubRowsPage {
                    after: params["after"].as_str().map(str::to_owned),
                    descending: params["descending"] == json!(true),
                    limit: Some(params["limit"].as_u64().unwrap_or(2) as usize),
                    ..SubRowsPage::new()
                }
                .without(["mark"]);
                if params["written"] == json!(true) {
                    page = page.meeting(Condition::new().test("body", "isNull", json!(false)));
                }
                let rows = cx.sub_rows_page("notes", &page)?;
                Ok(json!(rows
                    .iter()
                    .map(|row| row.key.as_str())
                    .collect::<Vec<_>>()
                    .join("")))
            }
        }

        let core = Core::new().with(Paged);
        let layout = crate::Layout::from_json(
            r#"{"types": {"Item": {
                "type": "Item", "table": "item", "version": "_version",
                "key": {"field": "id", "column": "id", "type": "string"},
                "uses": [{
                    "id": "Paged", "behavior": "Paged", "member": "paged", "fields": [],
                    "operations": [{"name": "page", "writes": true}],
                    "tables": [{
                        "name": "notes", "table": "notes", "row": "item_id",
                        "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                        "fields": [
                            {"name": "body", "field": "body", "column": "body", "type": "string"},
                            {"name": "mark", "field": "mark", "column": "mark", "type": "string"}
                        ]
                    }]
                }],
                "spec": {"name": "Item", "uses": [{"behavior": "Paged", "config": {}}]}
            }}}"#,
        )
        .expect("layout parses");
        let host = Host::new(&core, &layout);
        let last = json!({"descending": true});
        let first = json!({"written": true});
        let end = json!({"after": "d", "limit": 5});
        for (page, write, ran) in [
            // The last two of a, c, d, e, f: f and e.
            (
                &last,
                "INSERT INTO notes (item_id, name) VALUES ('i1', 'b')",
                (1, "fe"),
            ),
            (
                &last,
                "UPDATE notes SET body = 'new' WHERE name = 'd'",
                (1, "fe"),
            ),
            (&last, "DELETE FROM notes WHERE name = 'a'", (1, "fe")),
            (
                &last,
                "UPDATE notes SET mark = 'new' WHERE name = 'e'",
                (1, "fe"),
            ),
            (
                &last,
                "UPDATE notes SET body = 'new' WHERE name = 'e'",
                (2, "fe"),
            ),
            (&last, "DELETE FROM notes WHERE name = 'e'", (2, "fd")),
            (
                &last,
                "INSERT INTO notes (item_id, name) VALUES ('i1', 'g')",
                (2, "gf"),
            ),
            // The first two with a body: a and d.
            (
                &first,
                "UPDATE notes SET body = 'new' WHERE name = 'f'",
                (1, "ad"),
            ),
            (
                &first,
                "INSERT INTO notes (item_id, name) VALUES ('i1', 'b')",
                (1, "ad"),
            ),
            (
                &first,
                "UPDATE notes SET body = 'new' WHERE name = 'c'",
                (2, "ac"),
            ),
            // Every one after d, fewer than the limit: e and f.
            (
                &end,
                "INSERT INTO notes (item_id, name) VALUES ('i1', 'g')",
                (2, "efg"),
            ),
            (
                &end,
                "UPDATE notes SET body = 'new' WHERE name = 'd'",
                (1, "ef"),
            ),
            // None: one made there is seen.
            (
                &json!({"after": "f"}),
                "INSERT INTO notes (item_id, name) VALUES ('i1', 'g')",
                (2, "g"),
            ),
            (
                &json!({"after": "f"}),
                "DELETE FROM notes WHERE name = 'f'",
                (1, ""),
            ),
        ] {
            let conn = Connection::open_in_memory().expect("SQLite opens");
            conn.execute_batch(
                r#"
                CREATE TABLE item (id TEXT PRIMARY KEY, _version INTEGER NOT NULL DEFAULT 1);
                CREATE TABLE notes (item_id TEXT NOT NULL, name TEXT NOT NULL, body TEXT, mark TEXT, PRIMARY KEY (item_id, name));
                INSERT INTO item (id) VALUES ('i1');
                INSERT INTO notes (item_id, name, body) VALUES
                    ('i1', 'a', 'one'), ('i1', 'c', NULL), ('i1', 'd', 'three'),
                    ('i1', 'e', 'four'), ('i1', 'f', 'five');
                "#,
            )
            .expect("seed");
            let moving = Moving::new(&conn, write, Vec::new(), 1);
            let done = finish(run::execute(
                &host,
                &moving,
                "Item",
                Command::new(
                    alice(),
                    10_000,
                    Action::Operation {
                        key: "i1".into(),
                        use_id: "Paged".into(),
                        operation: "page".into(),
                        params: page.clone(),
                    },
                ),
                &ExecuteOptions::default(),
            ))
            .expect("page runs");
            assert_eq!(
                (done.attempts, done.result),
                (ran.0, json!(ran.1)),
                "{page} and {write}"
            );
        }
    }
}
