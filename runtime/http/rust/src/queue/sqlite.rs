//! The queue client on SQLite (D53, amended; section 8.8 of
//! `docs/stack-model.md`), with the `sqlite` feature: the twin of the Go
//! ORM's `queues_sqlite.go` and of the TypeScript runtime's
//! `queue-sqlite.ts`, for a database whose DB service lists the sqlite
//! dialect. It runs the statements on SQLite a queue's descriptor carries
//! (`sqliteStatements`), over rusqlite and the SQLite it bundles, so a
//! message one language enqueues another claims alike.
//!
//! [`enqueue_sqlite`] writes a message through the caller's connection,
//! inside its transaction when it holds one (a rusqlite `Transaction` is a
//! `Connection`), so the message commits with the writes that caused it;
//! begin it IMMEDIATE (`TransactionBehavior::Immediate`), so a transaction
//! that reads before it writes waits for another connection's write lock
//! rather than failing on a stale snapshot. A
//! [`SqliteQueue`] claims, completes, fails, extends, releases and prunes
//! messages for a worker, on a connection of its own, each call on tokio's
//! blocking pool, since rusqlite's calls block and a statement may wait for
//! another connection's write lock. SQLite has one writer at a time, so each
//! is one statement, which holds the write lock from its first read: a
//! claim is one `UPDATE ... RETURNING` of the due messages, oldest first,
//! and two workers that claim at once take different messages. The lease,
//! the attempts, the backoff, the dead messages and the retention are
//! Postgres's. Times are the database's clock, in RFC 3339 in UTC to the
//! millisecond. A worker's drain runs the same statements where it stands,
//! on its host's thread, with no runtime under them, at the time its host
//! gave it: the descriptor's statements at a time (`sqliteAtStatements`),
//! which take the time as their last parameter (D116; the `worker` module's
//! `drain`).
//!
//! A message crosses to its row through its serde form, as on Postgres, each
//! field as the descriptor marks it: a JSON value as its JSON text; a list
//! as a JSON array; a UUID, base62 or hyphenated, as its lowercase
//! hyphenated text; a timestamp in RFC 3339 in UTC, its fraction kept; a
//! boolean as 1 or 0 (true or false in a list), read back as a boolean; and
//! a duration as its canonical text. A member a message leaves out or sets
//! to null takes its column's default, and an enum field with a schema
//! default writes that default; a NULL column leaves its member out.

use std::fmt;
use std::marker::PhantomData;
use std::path::Path;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, SystemTime};

use rusqlite::types::{Value as SqlValue, ValueRef};
use rusqlite::{params_from_iter, Connection, OptionalExtension};
use serde::de::DeserializeOwned;
use serde::Serialize;
use serde_json::{Map, Value};

use super::canonical_decimal;
use super::duration::{format_duration, parse_duration};
use super::{
    conflict_of, unset, Claim, QueueDefinition, QueueError, QueueField, QueueStatements,
    CLAIM_LOST, UNREADABLE,
};
use crate::civil::{from_days, to_days};
use crate::error::chain;
use crate::uuid62::parse_uuid;

/// How long a statement waits for another connection's write lock.
pub const BUSY_TIMEOUT: Duration = Duration::from_secs(5);

/// The statements on SQLite of `queue`, which a database that lists the
/// sqlite dialect carries.
fn sqlite_statements(queue: &QueueDefinition) -> Result<&QueueStatements, QueueError> {
    queue.sqlite_statements.as_ref().ok_or_else(|| {
        QueueError::Definition(format!(
            "queue {} carries no statements on SQLite: its DB service lists no sqlite dialect, or its message holds a field the SQLite queue client cannot hold; see its types crate's queues.rs",
            queue.name
        ))
    })
}

/// The time a queue's statement on SQLite goes by: the database's clock,
/// as [`SqliteQueue`] claims, or a time the caller gives, as a worker's
/// drain claims at the time its host gave it (D116).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Clock {
    /// The database's clock.
    Database,
    /// The given time.
    At(SystemTime),
}

/// The statements `clock` goes by, and the time they take after their own
/// parameters: the descriptor's statements at a time, with the time as
/// RFC 3339 text in UTC, for a given time; the statements on SQLite, which
/// read the database's clock and take none, for the database's clock or a
/// descriptor written before the statements at a time.
fn statements_by(
    queue: &QueueDefinition,
    clock: Clock,
) -> Result<(&QueueStatements, Option<SqlValue>), QueueError> {
    match (clock, queue.sqlite_at_statements.as_ref()) {
        (Clock::At(at), Some(statements)) => Ok((
            statements,
            Some(SqlValue::Text(crate::orm::rfc3339_millis(at))),
        )),
        _ => Ok((sqlite_statements(queue)?, None)),
    }
}

/// `params`, a statement's own and then the time a statement at a time
/// takes, cut to the `count` parameters the statement takes: a statement
/// at a time that reads no time, the complete of a queue that keeps no done
/// message, which deletes it, takes none.
fn bound(
    count: usize,
    params: impl IntoIterator<Item = SqlValue>,
) -> rusqlite::ParamsFromIter<Vec<SqlValue>> {
    let mut params: Vec<SqlValue> = params.into_iter().collect();
    params.truncate(count);
    params_from_iter(params)
}

/// A rusqlite error, with its causes, after `context`.
fn failed(context: &str, err: &rusqlite::Error) -> QueueError {
    QueueError::Failed(format!("{context}: {}", chain(err)))
}

/// Writes `message` into `queue` through `connection`, the caller's: in
/// its transaction when it holds one (pass a rusqlite `Transaction`), so
/// the message is due once the transaction commits, and never if it rolls
/// back. Each member the message sets writes its column; one it leaves
/// unset takes the column's default, and an enum with a schema default
/// writes that default.
pub fn enqueue_sqlite<M>(
    connection: &Connection,
    queue: &QueueDefinition,
    message: &M,
) -> Result<(), QueueError>
where
    M: Serialize + ?Sized,
{
    enqueue_sqlite_delayed(connection, queue, message, Duration::ZERO, None)
}

/// Writes `message` into `queue` as [`enqueue_sqlite`] does, due once
/// `delay` has passed by the database's clock (D80), as
/// [`enqueue_in`](super::enqueue_in) does on Postgres.
pub fn enqueue_sqlite_in<M>(
    connection: &Connection,
    queue: &QueueDefinition,
    message: &M,
    delay: Duration,
) -> Result<(), QueueError>
where
    M: Serialize + ?Sized,
{
    enqueue_sqlite_delayed(connection, queue, message, delay, None)
}

/// Writes `message` into a `@tenantScoped` `queue` on SQLite stamped with
/// `tenant` (#923).
pub fn enqueue_sqlite_in_tenant<M>(
    connection: &Connection,
    queue: &QueueDefinition,
    message: &M,
    tenant: &crate::tenancy::TenantContext,
) -> Result<(), QueueError>
where
    M: Serialize + ?Sized,
{
    enqueue_sqlite_delayed(connection, queue, message, Duration::ZERO, Some(tenant))
}

/// Writes `message` into a `@tenantScoped` `queue` on SQLite stamped with
/// `tenant`, due once `delay` has passed (#923).
pub fn enqueue_sqlite_in_tenant_delayed<M>(
    connection: &Connection,
    queue: &QueueDefinition,
    message: &M,
    delay: Duration,
    tenant: &crate::tenancy::TenantContext,
) -> Result<(), QueueError>
where
    M: Serialize + ?Sized,
{
    enqueue_sqlite_delayed(connection, queue, message, delay, Some(tenant))
}

fn enqueue_sqlite_delayed<M>(
    connection: &Connection,
    queue: &QueueDefinition,
    message: &M,
    delay: Duration,
    explicit_tenant: Option<&crate::tenancy::TenantContext>,
) -> Result<(), QueueError>
where
    M: Serialize + ?Sized,
{
    let statements = sqlite_statements(queue)?;
    let context = || format!("enqueue on {}", queue.table);
    let tenant = if queue.tenant_scoped {
        let resolved = explicit_tenant
            .cloned()
            .or_else(crate::tenancy::current_tenant)
            .ok_or_else(|| {
                QueueError::Failed(format!("{}: tenant context is required", context()))
            })?;
        Some(resolved)
    } else {
        explicit_tenant.cloned()
    };
    let due = super::due_in(&queue.table, statements, delay)?;
    let members = match serde_json::to_value(message) {
        Ok(Value::Object(members)) => members,
        Ok(other) => {
            return Err(QueueError::Failed(format!(
                "{}: the message is {other}, not an object",
                context()
            )))
        }
        Err(err) => return Err(QueueError::failed(&context(), &err)),
    };
    let mut columns = Vec::new();
    let mut placeholders = Vec::new();
    let mut values = Vec::new();
    if let Some(due) = due {
        // due_at goes first: the statement numbers the delay's seconds ?1.
        columns.push("due_at");
        placeholders.push(due.to_owned());
        values.push(SqlValue::Real(delay.as_secs_f64()));
    }
    for field in &queue.fields {
        let default_now = queue.field_defaults_to_now(&field.name);
        let value = match members.get(&field.name) {
            Some(value) if !unset(Some(value), field, default_now) => value.clone(),
            _ => match &field.default {
                Some(default) => Value::String(default.clone()),
                None => continue,
            },
        };
        let column = column_value_with(
            &value,
            field,
            queue.field_is_numeric(&field.name),
            queue.field_is_vector(&field.name),
        )
        .map_err(|err| QueueError::Failed(format!("{}: field {}: {err}", context(), field.name)))?;
        columns.push(field.column.as_str());
        values.push(column);
        placeholders.push(format!("?{}", values.len()));
    }
    if let Some(tp) = super::current_traceparent() {
        columns.push("traceparent");
        values.push(SqlValue::Text(tp));
        placeholders.push(format!("?{}", values.len()));
    }
    if let Some(tc) = tenant {
        columns.push("\"tenant_id\"");
        values.push(SqlValue::Text(tc.tenant_id().to_owned()));
        placeholders.push(format!("?{}", values.len()));
    }
    let sql = if columns.is_empty() {
        format!("{} DEFAULT VALUES", statements.insert)
    } else {
        format!(
            "{} ({}) VALUES ({}){}",
            statements.insert,
            columns.join(", "),
            placeholders.join(", "),
            conflict_of(statements)
        )
    };
    connection
        .prepare_cached(&sql)
        .and_then(|mut statement| statement.execute(params_from_iter(values)))
        .map_err(|err| failed(&context(), &err))?;
    Ok(())
}

/// The claims of a queue on a SQLite file, which a worker makes, its
/// messages read as `M`, over a connection of its own.
pub struct SqliteQueue<M> {
    connection: Arc<Mutex<Connection>>,
    definition: Arc<QueueDefinition>,
    message: PhantomData<fn() -> M>,
}

impl<M> Clone for SqliteQueue<M> {
    fn clone(&self) -> Self {
        Self {
            connection: Arc::clone(&self.connection),
            definition: Arc::clone(&self.definition),
            message: PhantomData,
        }
    }
}

impl<M> fmt::Debug for SqliteQueue<M> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("SqliteQueue")
            .field("name", &self.definition.name)
            .field("table", &self.definition.table)
            .finish_non_exhaustive()
    }
}

impl<M: DeserializeOwned + Send + 'static> SqliteQueue<M> {
    /// The claims of the queue `definition` describes, over `connection`.
    /// It refuses a descriptor with no statements on SQLite.
    pub fn new(connection: Connection, definition: QueueDefinition) -> Result<Self, QueueError> {
        sqlite_statements(&definition)?;
        Ok(Self {
            connection: Arc::new(Mutex::new(connection)),
            definition: Arc::new(definition),
            message: PhantomData,
        })
    }

    /// The claims of the queue `definition` describes on the SQLite file
    /// at `path`, which it opens with foreign keys on, in write-ahead
    /// logging, so a reader never waits for a writer, and a statement
    /// waiting up to [`BUSY_TIMEOUT`] for another connection's lock.
    pub fn open(path: impl AsRef<Path>, definition: QueueDefinition) -> Result<Self, QueueError> {
        let context = format!("open the SQLite database of {}", definition.table);
        let connection = open_connection(path.as_ref(), &context)?;
        Self::new(connection, definition)
    }

    /// The queue's descriptor.
    pub fn definition(&self) -> &QueueDefinition {
        &self.definition
    }

    /// The `@queue` class.
    pub fn name(&self) -> &str {
        &self.definition.name
    }

    /// How long a claim holds a message unless extended: the queue's
    /// lease.
    pub fn lease(&self) -> Duration {
        self.definition.lease()
    }

    /// Runs `work` on the connection on tokio's blocking pool; `what` says
    /// what it does, for a task that did not finish.
    async fn with<T: Send + 'static>(
        &self,
        what: &str,
        work: impl FnOnce(&Connection, &QueueDefinition) -> Result<T, QueueError> + Send + 'static,
    ) -> Result<T, QueueError> {
        let connection = Arc::clone(&self.connection);
        let definition = Arc::clone(&self.definition);
        let context = format!("{what} on {}", self.definition.table);
        tokio::task::spawn_blocking(move || {
            let connection = connection.lock().unwrap_or_else(PoisonError::into_inner);
            work(&connection, &definition)
        })
        .await
        .map_err(|err| QueueError::Failed(format!("{context}: {err}")))?
    }

    /// Reads whether a message is due, and when one is, marks dead each
    /// message whose last attempt's claim expired, then claims up to `n`
    /// due messages for `lease`, and reads each: an idle poll takes no
    /// write lock. A message that does not read as `M` is claimed already,
    /// so it is failed alone, its cause [`UNREADABLE`] and why, and the
    /// others are returned.
    pub async fn claim(&self, n: usize, lease: Duration) -> Result<Vec<Claim<M>>, QueueError> {
        self.with("claim", move |connection, definition| {
            claim_on(connection, definition, n, lease, Clock::Database)
        })
        .await
    }

    /// Marks the message `id`, which `token` claims, done.
    pub async fn complete(&self, id: &str, token: &str) -> Result<(), QueueError> {
        let (id, token) = (id.to_string(), token.to_string());
        self.with("complete", move |connection, definition| {
            complete_on(connection, definition, &id, &token, Clock::Database)
        })
        .await
    }

    /// Records `cause` on the message `id`, which `token` claims, and makes
    /// it due again after the backoff, doubled for each attempt before and
    /// capped at the maximum backoff, or dead when its retries are spent.
    /// Returns whether the message is dead.
    pub async fn fail(&self, id: &str, token: &str, cause: &str) -> Result<bool, QueueError> {
        let (id, token, cause) = (id.to_string(), token.to_string(), cause.to_string());
        self.with("fail", move |connection, definition| {
            fail_on(connection, definition, &id, &token, &cause, Clock::Database)
        })
        .await
    }

    /// Holds the message `id`, which `token` claims, for `lease` from now.
    pub async fn extend(&self, id: &str, token: &str, lease: Duration) -> Result<(), QueueError> {
        let (id, token) = (id.to_string(), token.to_string());
        self.with("extend", move |connection, definition| {
            let extra = Some(SqlValue::Real(lease.as_secs_f64()));
            update_on(
                connection,
                definition,
                "extend",
                |s| &s.extend,
                &id,
                &token,
                extra,
                Clock::Database,
            )
        })
        .await
    }

    /// Gives the message `id`, which `token` claims, back, due at once, its
    /// attempt not counted: its handler did not finish, and did not fail.
    pub async fn release(&self, id: &str, token: &str) -> Result<(), QueueError> {
        let (id, token) = (id.to_string(), token.to_string());
        self.with("release", move |connection, definition| {
            update_on(
                connection,
                definition,
                "release",
                |s| &s.release,
                &id,
                &token,
                None,
                Clock::Database,
            )
        })
        .await
    }

    /// Deletes up to `limit` messages done for the queue's retention or
    /// longer, the oldest first, and returns how many it deleted. It never
    /// deletes a dead message.
    pub async fn prune(&self, limit: usize) -> Result<u64, QueueError> {
        self.with("prune", move |connection, definition| {
            prune_on(connection, definition, limit, Clock::Database)
        })
        .await
    }

    /// How long until the first ready message that is not due yet falls
    /// due, by the database's clock, or `None` when none waits (D145): a
    /// worker in drain mode that found the queue idle waits for one due
    /// within its horizon instead of stopping. A descriptor written before
    /// the statement existed reads none.
    pub async fn next_due(&self) -> Result<Option<Duration>, QueueError> {
        self.with("next_due", |connection, definition| {
            next_due_in(connection, definition, Clock::Database)
        })
        .await
    }
}

/// Opens a worker's connection to the SQLite file at `path`: foreign keys
/// on, write-ahead logging, so a reader never waits for a writer, and a
/// statement waiting up to [`BUSY_TIMEOUT`] for another connection's lock.
pub(crate) fn open_connection(path: &Path, context: &str) -> Result<Connection, QueueError> {
    let connection = Connection::open(path).map_err(|err| failed(context, &err))?;
    connection
        .busy_timeout(BUSY_TIMEOUT)
        .and_then(|()| {
            connection.execute_batch("PRAGMA foreign_keys = ON; PRAGMA journal_mode = WAL;")
        })
        .map_err(|err| failed(context, &err))?;
    Ok(connection)
}

/// [`SqliteQueue::claim`] on `connection`, where it stands: what the queue
/// runs on tokio's blocking pool, and a drain on its host's thread (D116).
pub(crate) fn claim_on<M: DeserializeOwned>(
    connection: &Connection,
    definition: &QueueDefinition,
    n: usize,
    lease: Duration,
    clock: Clock,
) -> Result<Vec<Claim<M>>, QueueError> {
    if n == 0 {
        return Ok(Vec::new());
    }
    let context = &format!("claim on {}", definition.table);
    let (statements, at) = statements_by(definition, clock)?;
    let with_time = |params: Vec<SqlValue>| params.into_iter().chain(at.clone());
    if !statements.due.is_empty() {
        let due = connection
            .prepare_cached(&statements.due)
            .and_then(|mut s| s.exists(params_from_iter(with_time(Vec::new()))))
            .map_err(|err| failed(context, &err))?;
        if !due {
            return Ok(Vec::new());
        }
    }
    connection
        .prepare_cached(&statements.expire)
        .and_then(|mut s| {
            s.execute(params_from_iter(with_time(vec![SqlValue::Integer(
                i64::from(definition.retries),
            )])))
        })
        .map_err(|err| failed(context, &err))?;
    let mut statement = connection
        .prepare_cached(&statements.claim)
        .map_err(|err| failed(context, &err))?;
    let n = i64::try_from(n).unwrap_or(i64::MAX);
    let mut rows = statement
        .query(params_from_iter(with_time(vec![
            SqlValue::Integer(n),
            SqlValue::Real(lease.as_secs_f64()),
        ])))
        .map_err(|err| failed(context, &err))?;
    let mut claims = Vec::new();
    let mut unreadable = Vec::new();
    while let Some(row) = rows.next().map_err(|err| failed(context, &err))? {
        match claim_of(definition, row) {
            Ok(claim) => claims.push(claim),
            Err(ClaimRead::Sql(err)) => return Err(failed(context, &err)),
            Err(ClaimRead::Unreadable { id, token, reason }) => {
                unreadable.push((id, token, reason));
            }
        }
    }
    drop(rows);
    drop(statement);
    // Each row is claimed already: one that does not read fails alone, and
    // a failure to record that leaves it to its lease.
    for (id, token, reason) in unreadable {
        let _ = fail_row(
            connection,
            definition,
            &id,
            &token,
            &format!("{UNREADABLE}: {reason}"),
            clock,
        );
    }
    Ok(claims)
}

/// [`SqliteQueue::complete`] on `connection`, where it stands.
pub(crate) fn complete_on(
    connection: &Connection,
    definition: &QueueDefinition,
    id: &str,
    token: &str,
    clock: Clock,
) -> Result<(), QueueError> {
    update_on(
        connection,
        definition,
        "complete",
        |s| &s.complete,
        id,
        token,
        None,
        clock,
    )
}

/// [`SqliteQueue::fail`] on `connection`, where it stands.
pub(crate) fn fail_on(
    connection: &Connection,
    definition: &QueueDefinition,
    id: &str,
    token: &str,
    cause: &str,
    clock: Clock,
) -> Result<bool, QueueError> {
    let context = format!("fail message {id} on {}", definition.table);
    let state = fail_row(connection, definition, id, token, cause, clock)?
        .map_err(|err| failed(&context, &err))?;
    match state {
        None => Err(QueueError::ClaimLost(format!("{context}: {CLAIM_LOST}"))),
        Some(state) => Ok(state == "dead"),
    }
}

/// [`SqliteQueue::prune`] on `connection`, where it stands.
pub(crate) fn prune_on(
    connection: &Connection,
    definition: &QueueDefinition,
    limit: usize,
    clock: Clock,
) -> Result<u64, QueueError> {
    if limit == 0 {
        return Ok(0);
    }
    let context = format!("prune {}", definition.table);
    let (statements, at) = statements_by(definition, clock)?;
    let params = [
        SqlValue::Integer(i64::try_from(definition.retain_seconds).unwrap_or(i64::MAX)),
        SqlValue::Integer(i64::try_from(limit).unwrap_or(i64::MAX)),
    ]
    .into_iter()
    .chain(at);
    let deleted = connection
        .prepare_cached(&statements.prune)
        .and_then(|mut s| s.execute(params_from_iter(params)))
        .map_err(|err| failed(&context, &err))?;
    Ok(u64::try_from(deleted).unwrap_or(0))
}

/// Runs the statement `which` picks, which changes the message `id` while
/// `token` claims it, by `clock`, and refuses a change of no row as a lost
/// claim.
#[allow(clippy::too_many_arguments)]
pub(crate) fn update_on(
    connection: &Connection,
    definition: &QueueDefinition,
    what: &str,
    which: fn(&QueueStatements) -> &String,
    id: &str,
    token: &str,
    extra: Option<SqlValue>,
    clock: Clock,
) -> Result<(), QueueError> {
    let context = format!("{what} message {id} on {}", definition.table);
    let (statements, at) = statements_by(definition, clock)?;
    let params: Vec<SqlValue> = [
        SqlValue::Text(id.to_string()),
        SqlValue::Text(token.to_string()),
    ]
    .into_iter()
    .chain(extra)
    .chain(at)
    .collect();
    let changed = connection
        .prepare_cached(which(statements))
        .and_then(|mut s| {
            let count = s.parameter_count();
            s.execute(bound(count, params))
        })
        .map_err(|err| failed(&context, &err))?;
    if changed == 0 {
        return Err(QueueError::ClaimLost(format!("{context}: {CLAIM_LOST}")));
    }
    Ok(())
}

/// How long until the first ready message that is not due yet falls due,
/// by `clock`, using the descriptor's `nextDue` statement (D145), or `None`
/// when none waits or the descriptor carries no `nextDue` statement.
pub(crate) fn next_due_in(
    connection: &Connection,
    definition: &QueueDefinition,
    clock: Clock,
) -> Result<Option<Duration>, QueueError> {
    let (statements, at) = statements_by(definition, clock)?;
    let sql = &statements.next_due;
    if sql.trim().is_empty() {
        return Ok(None);
    }
    let context = format!("read when the next message of {} is due", definition.table);
    let seconds: Option<f64> = connection
        .prepare_cached(sql)
        .and_then(|mut s| {
            let count = s.parameter_count();
            s.query_row(bound(count, at), |row| row.get(0))
        })
        .map_err(|err| failed(&context, &err))?;
    Ok(seconds
        .map(|seconds| Duration::try_from_secs_f64(seconds.max(0.0)).unwrap_or(Duration::MAX)))
}

/// When the next message of the queue falls due, in epoch milliseconds, by
/// the times its rows hold: the earliest time a ready message is due at or
/// a claimed one's claim expires at, or `None` when no message waits. It
/// only reads, so it takes no write lock. The queue's statements have no
/// such read, so this one is written here, over the columns every queue
/// table has (D53): what a drain answers its host with (D116).
pub(crate) fn next_due_on(
    connection: &Connection,
    definition: &QueueDefinition,
) -> Result<Option<i64>, QueueError> {
    let context = format!("read when {} is next due", definition.table);
    let sql = format!(
        "SELECT MIN(CASE WHEN state = 'ready' THEN due_at ELSE claim_expires_at END) FROM {} WHERE state IN ('ready', 'claimed')",
        definition.table
    );
    let at: Option<String> = connection
        .prepare_cached(&sql)
        .and_then(|mut s| s.query_row([], |row| row.get(0)))
        .map_err(|err| failed(&context, &err))?;
    match at {
        None => Ok(None),
        Some(at) => epoch_millis(&at).map(Some).ok_or_else(|| {
            QueueError::Failed(format!("{context}: {at:?} is no time a queue's row holds"))
        }),
    }
}

/// A queue row's time, RFC 3339 in UTC, in epoch milliseconds, its
/// fraction cut to the millisecond.
fn epoch_millis(text: &str) -> Option<i64> {
    let utc = utc_timestamp(text).ok()?;
    let number = |range: std::ops::Range<usize>| utc.get(range)?.parse::<i64>().ok();
    let days = to_days(number(0..4)?, number(5..7)?, number(8..10)?);
    let seconds = days * 86_400 + number(11..13)? * 3600 + number(14..16)? * 60 + number(17..19)?;
    let fraction: String = utc[19..]
        .trim_start_matches('.')
        .chars()
        .take_while(char::is_ascii_digit)
        .chain("000".chars())
        .take(3)
        .collect();
    Some(seconds * 1000 + fraction.parse::<i64>().ok()?)
}

/// Runs the fail statement on the message `id` while `token` claims it:
/// the state it leaves, or `None` for a lost claim.
fn fail_row(
    connection: &Connection,
    definition: &QueueDefinition,
    id: &str,
    token: &str,
    cause: &str,
    clock: Clock,
) -> Result<Result<Option<String>, rusqlite::Error>, QueueError> {
    let (statements, at) = statements_by(definition, clock)?;
    let params = [
        SqlValue::Text(id.to_string()),
        SqlValue::Text(token.to_string()),
        SqlValue::Integer(i64::from(definition.retries)),
        SqlValue::Integer(i64::try_from(definition.backoff_seconds).unwrap_or(i64::MAX)),
        SqlValue::Text(cause.to_string()),
        SqlValue::Integer(i64::try_from(definition.max_backoff_seconds).unwrap_or(i64::MAX)),
    ]
    .into_iter()
    .chain(at);
    Ok(connection
        .prepare_cached(&statements.fail)
        .and_then(|mut s| {
            s.query_row(params_from_iter(params), |row| row.get(0))
                .optional()
        }))
}

/// Why a claimed row did not read: a column SQLite would not give, or a
/// message, whose ID and token it read, that does not read as its type.
enum ClaimRead {
    Sql(rusqlite::Error),
    Unreadable {
        id: String,
        token: String,
        reason: String,
    },
}

/// A claimed row, `[id, token, attempt, ...the message's columns]`, as its
/// claim.
fn claim_of<M: DeserializeOwned>(
    definition: &QueueDefinition,
    row: &rusqlite::Row<'_>,
) -> Result<Claim<M>, ClaimRead> {
    let id: String = row.get(0).map_err(ClaimRead::Sql)?;
    let token: String = row.get(1).map_err(ClaimRead::Sql)?;
    let attempt: i64 = row.get(2).map_err(ClaimRead::Sql)?;
    let table = &definition.table;
    let mut members = Map::new();
    for (i, field) in definition.fields.iter().enumerate() {
        let column = row.get_ref(3 + i).map_err(ClaimRead::Sql)?;
        let value = if definition.field_is_vector(&field.name) {
            vector_member(column)
        } else {
            member_value_with(column, field, definition.field_is_numeric(&field.name))
        }
        .map_err(|err| ClaimRead::Unreadable {
            id: id.clone(),
            token: token.clone(),
            reason: format!("message {id} of {table}: field {}: {err}", field.name),
        })?;
        if let Some(value) = value {
            members.insert(field.name.clone(), value);
        }
    }
    let message =
        serde_json::from_value(Value::Object(members)).map_err(|err| ClaimRead::Unreadable {
            id: id.clone(),
            token: token.clone(),
            reason: format!("message {id} of {table}: {err}"),
        })?;
    let tp_idx = 3 + definition.fields.len();
    let traceparent = if row.as_ref().column_count() > tp_idx {
        row.get::<_, Option<String>>(tp_idx)
            .map_err(ClaimRead::Sql)?
            .filter(|s| !s.is_empty())
    } else {
        None
    };
    let tenant_idx = 4 + definition.fields.len();
    let tenant_id = if definition.tenant_scoped && row.as_ref().column_count() > tenant_idx {
        row.get::<_, Option<String>>(tenant_idx)
            .map_err(ClaimRead::Sql)?
            .filter(|s| !s.is_empty())
    } else {
        None
    };
    Ok(Claim {
        attempt: u32::try_from(attempt).unwrap_or(0),
        id,
        token,
        traceparent,
        tenant_id,
        message,
    })
}

/// What a member a message sets writes to its column on SQLite.
pub(crate) fn column_value(value: &Value, field: &QueueField) -> Result<SqlValue, String> {
    column_value_with(value, field, false, false)
}

fn column_value_with(
    value: &Value,
    field: &QueueField,
    numeric: bool,
    vector: bool,
) -> Result<SqlValue, String> {
    if field.json {
        return Ok(SqlValue::Text(value.to_string()));
    }
    if field.point {
        return Err("SQLite has no storage for a location".to_string());
    }
    if vector {
        return vector_text(value, field.list).map(SqlValue::Text);
    }
    if field.list {
        let Value::Array(elements) = value else {
            return Err(format!("{value} is no list"));
        };
        let mut out = Vec::with_capacity(elements.len());
        for (i, element) in elements.iter().enumerate() {
            out.push(
                element_value(element, field, numeric)
                    .map_err(|err| format!("element {i}: {err}"))?,
            );
        }
        return Ok(SqlValue::Text(Value::Array(out).to_string()));
    }
    Ok(match element_value(value, field, numeric)? {
        Value::Null => SqlValue::Null,
        Value::Bool(b) => SqlValue::Integer(i64::from(b)),
        Value::Number(number) => match (number.as_i64(), number.as_f64()) {
            (Some(i), _) => SqlValue::Integer(i),
            (None, Some(f)) => SqlValue::Real(f),
            (None, None) => return Err(format!("{number} is no number SQLite holds")),
        },
        Value::String(text) => SqlValue::Text(text),
        other => SqlValue::Text(other.to_string()),
    })
}

/// A vector's JSON text, `[0.5,-1]`, or a list of vectors', `[[0.5,-1]]`,
/// which SQLite holds a vector as (#662): each a list of finite numbers.
fn vector_text(value: &Value, list: bool) -> Result<String, String> {
    fn numbers(value: &Value) -> Result<(), String> {
        let Value::Array(elements) = value else {
            return Err(format!("{value} is no vector, a list of numbers"));
        };
        if elements
            .iter()
            .all(|n| n.as_f64().is_some_and(f64::is_finite))
        {
            Ok(())
        } else {
            Err(format!("{value} is no vector, a list of finite numbers"))
        }
    }
    if list {
        let Value::Array(vectors) = value else {
            return Err(format!("{value} is no list"));
        };
        for (i, vector) in vectors.iter().enumerate() {
            numbers(vector).map_err(|err| format!("element {i}: {err}"))?;
        }
    } else {
        numbers(value)?;
    }
    Ok(value.to_string())
}

/// A vector column's JSON text, or a list of vectors', as the message's
/// member (#662); `None` for NULL.
fn vector_member(column: ValueRef<'_>) -> Result<Option<Value>, String> {
    match column {
        ValueRef::Null => Ok(None),
        ValueRef::Text(bytes) => serde_json::from_slice(bytes)
            .map(Some)
            .map_err(|err| format!("the column holds no vector: {err}")),
        _ => Err("the column holds no vector's JSON text".to_string()),
    }
}

/// A value, or an element of a list, as SQLite holds it: a UUID's lowercase
/// hyphenated text, a timestamp in UTC, a duration's canonical text, a
/// decimal's canonical text, or the value.
fn element_value(value: &Value, field: &QueueField, numeric: bool) -> Result<Value, String> {
    if numeric {
        return match value {
            Value::Null => Ok(Value::Null),
            Value::String(text) => canonical_decimal(text).map(Value::String),
            Value::Number(number) => canonical_decimal(&number.to_string()).map(Value::String),
            other => Err(format!("{other} is no decimal")),
        };
    }
    match value {
        Value::String(text) if field.uuid => parse_uuid(text)
            .map(|uuid| Value::String(uuid.hyphenated().to_string()))
            .ok_or_else(|| format!("{text:?} is no UUID")),
        Value::String(text) if field.timestamp => utc_timestamp(text).map(Value::String),
        Value::String(text) if field.interval => {
            Ok(Value::String(format_duration(parse_duration(text)?)))
        }
        Value::Bool(_) => Ok(value.clone()),
        _ if field.boolean => Err(format!("{value} is no boolean")),
        _ => Ok(value.clone()),
    }
}

/// A column's value as the message's member: the JSON a JSON column or a
/// list holds, a boolean, a duration's canonical text, a decimal's canonical
/// text, or the value; `None` for NULL.
pub(crate) fn member_value(
    column: ValueRef<'_>,
    field: &QueueField,
) -> Result<Option<Value>, String> {
    member_value_with(column, field, false)
}

fn member_value_with(
    column: ValueRef<'_>,
    field: &QueueField,
    numeric: bool,
) -> Result<Option<Value>, String> {
    let text = |bytes: &[u8]| String::from_utf8(bytes.to_vec()).map_err(|err| err.to_string());
    Ok(Some(match column {
        ValueRef::Null => return Ok(None),
        ValueRef::Text(bytes) if field.json || field.list => {
            let value: Value = serde_json::from_slice(bytes)
                .map_err(|err| format!("the column holds no JSON: {err}"))?;
            if !field.json && field.list && field.interval {
                if let Value::Array(elements) = value {
                    let mut out = Vec::with_capacity(elements.len());
                    for (i, element) in elements.into_iter().enumerate() {
                        out.push(match element {
                            Value::String(text) => Value::String(format_duration(
                                parse_duration(&text)
                                    .map_err(|err| format!("element {i}: {err}"))?,
                            )),
                            other => other,
                        });
                    }
                    Value::Array(out)
                } else {
                    value
                }
            } else if !field.json && field.list && numeric {
                if let Value::Array(elements) = value {
                    let mut out = Vec::with_capacity(elements.len());
                    for (i, element) in elements.into_iter().enumerate() {
                        out.push(match element {
                            Value::Null => Value::Null,
                            Value::String(text) => Value::String(
                                canonical_decimal(&text)
                                    .map_err(|err| format!("element {i}: {err}"))?,
                            ),
                            Value::Number(number) => Value::String(
                                canonical_decimal(&number.to_string())
                                    .map_err(|err| format!("element {i}: {err}"))?,
                            ),
                            other => return Err(format!("element {i}: {other} is no decimal")),
                        });
                    }
                    Value::Array(out)
                } else {
                    value
                }
            } else {
                value
            }
        }
        _ if field.json || field.list => return Err("the column holds no JSON text".to_string()),
        ValueRef::Integer(i) if field.boolean => Value::Bool(i != 0),
        _ if field.boolean => return Err("the column holds no boolean".to_string()),
        ValueRef::Text(bytes) if field.interval => {
            Value::String(format_duration(parse_duration(&text(bytes)?)?))
        }
        ValueRef::Integer(i) if numeric => Value::String(i.to_string()),
        ValueRef::Real(f) if numeric => {
            if !f.is_finite() {
                return Err(format!("{f} is no decimal"));
            }
            Value::String(canonical_decimal(&format!("{f}"))?)
        }
        ValueRef::Text(bytes) if numeric => Value::String(canonical_decimal(&text(bytes)?)?),
        _ if numeric => return Err("the column holds no decimal".to_string()),
        ValueRef::Integer(i) => Value::from(i),
        ValueRef::Real(f) => serde_json::Number::from_f64(f)
            .map(Value::Number)
            .ok_or_else(|| format!("{f} is no JSON number"))?,
        ValueRef::Text(bytes) => Value::String(text(bytes)?),
        ValueRef::Blob(bytes) => Value::Array(bytes.iter().map(|b| Value::from(*b)).collect()),
    }))
}

/// A timestamp's RFC 3339 text in UTC, its fraction kept, as the Go and
/// TypeScript clients write it: `2026-10-11T09:15:00.125+02:00` is
/// `2026-10-11T07:15:00.125Z`.
pub(crate) fn utc_timestamp(text: &str) -> Result<String, String> {
    let refused = || format!("{text:?} is no RFC 3339 timestamp");
    let b = text.as_bytes();
    if b.len() < 20
        || b[4] != b'-'
        || b[7] != b'-'
        || !matches!(b[10], b'T' | b't' | b' ')
        || b[13] != b':'
        || b[16] != b':'
    {
        return Err(refused());
    }
    let number = |range: std::ops::Range<usize>| -> Result<i64, String> {
        let digits = text.get(range).ok_or_else(refused)?;
        if !digits.bytes().all(|c| c.is_ascii_digit()) {
            return Err(refused());
        }
        digits.parse().map_err(|_| refused())
    };
    let (year, month, day) = (number(0..4)?, number(5..7)?, number(8..10)?);
    let (hour, minute, second) = (number(11..13)?, number(14..16)?, number(17..19)?);
    if !(1..=12).contains(&month)
        || !(1..=31).contains(&day)
        || hour > 23
        || minute > 59
        || second > 60
    {
        return Err(refused());
    }
    let mut rest = &text[19..];
    let mut fraction = "";
    if let Some(after) = rest.strip_prefix('.') {
        let digits = after.bytes().take_while(u8::is_ascii_digit).count();
        if digits == 0 {
            return Err(refused());
        }
        fraction = &rest[..=digits];
        rest = &after[digits..];
    }
    let offset = match rest.as_bytes() {
        [b'Z' | b'z'] => 0,
        [sign @ (b'+' | b'-'), h1, h2, b':', m1, m2] | [sign @ (b'+' | b'-'), h1, h2, m1, m2] => {
            let digits = [*h1, *h2, *m1, *m2];
            if !digits.iter().all(u8::is_ascii_digit) {
                return Err(refused());
            }
            let value = |pair: &[u8]| i64::from(pair[0] - b'0') * 10 + i64::from(pair[1] - b'0');
            let minutes = value(&digits[..2]) * 60 + value(&digits[2..]);
            if *sign == b'+' {
                minutes * 60
            } else {
                -minutes * 60
            }
        }
        _ => return Err(refused()),
    };
    let seconds = to_days(year, month, day) * 86_400 + hour * 3600 + minute * 60 + second - offset;
    let (year, month, day) = from_days(seconds.div_euclid(86_400));
    let of_day = seconds.rem_euclid(86_400);
    Ok(format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}{fraction}Z",
        of_day / 3600,
        of_day % 3600 / 60,
        of_day % 60
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn field(marks: &str) -> QueueField {
        QueueField {
            name: "f".into(),
            column: "f".into(),
            json: marks.contains("json"),
            shape: None,
            list: marks.contains("list"),
            default: None,
            point: marks.contains("point"),
            interval: marks.contains("interval"),
            uuid: marks.contains("uuid"),
            timestamp: marks.contains("timestamp"),
            boolean: marks.contains("boolean"),
        }
    }

    #[test]
    fn a_timestamp_is_rfc_3339_in_utc_its_fraction_kept() {
        assert_eq!(
            utc_timestamp("2026-10-11T09:15:00.123456+02:00").unwrap(),
            "2026-10-11T07:15:00.123456Z"
        );
        assert_eq!(
            utc_timestamp("2026-10-11T00:15:00-01:30").unwrap(),
            "2026-10-11T01:45:00Z"
        );
        assert_eq!(
            utc_timestamp("2026-12-31T23:30:00-01:00").unwrap(),
            "2027-01-01T00:30:00Z"
        );
        assert_eq!(
            utc_timestamp("2026-10-11T09:15:00.5z").unwrap(),
            "2026-10-11T09:15:00.5Z"
        );
        assert!(utc_timestamp("yesterday").is_err());
        assert!(utc_timestamp("2026-10-11T09:15:00.Z").is_err());
    }

    #[test]
    fn a_rows_time_is_its_epoch_milliseconds() {
        assert_eq!(epoch_millis("1970-01-01T00:00:00.000Z"), Some(0));
        assert_eq!(
            epoch_millis("2099-01-01T00:00:00.250Z"),
            Some(4_070_908_800_250)
        );
        assert_eq!(
            epoch_millis("2026-10-11T09:15:00.123456+02:00"),
            Some(1_791_702_900_123)
        );
        assert_eq!(
            epoch_millis("2026-10-11T07:15:00Z"),
            Some(1_791_702_900_000)
        );
        assert_eq!(
            epoch_millis("2026-10-11T07:15:00.5Z"),
            Some(1_791_702_900_500)
        );
        assert_eq!(epoch_millis("soon"), None);
    }

    #[test]
    fn each_mark_converts_its_column_both_ways() {
        let uuid = Value::from("3Nf1lmBDcdDKfsC9ccR4DG");
        assert_eq!(
            column_value(&uuid, &field("uuid")).unwrap(),
            SqlValue::Text("6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e".into())
        );
        assert_eq!(
            column_value(&Value::from(vec![uuid]), &field("list uuid")).unwrap(),
            SqlValue::Text(r#"["6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e"]"#.into())
        );
        assert_eq!(
            column_value(&Value::from(true), &field("boolean")).unwrap(),
            SqlValue::Integer(1)
        );
        assert!(column_value(&Value::from("yes"), &field("boolean")).is_err());
        assert_eq!(
            member_value(ValueRef::Integer(0), &field("boolean")).unwrap(),
            Some(Value::from(false))
        );
        assert_eq!(
            column_value(&Value::from("1500ms"), &field("interval")).unwrap(),
            SqlValue::Text("1.5s".into())
        );
        assert_eq!(
            member_value(ValueRef::Text("250µs".as_bytes()), &field("interval")).unwrap(),
            Some(Value::from("250us"))
        );
        assert_eq!(
            column_value(&serde_json::json!({"a": [1]}), &field("json")).unwrap(),
            SqlValue::Text(r#"{"a":[1]}"#.into())
        );
        assert_eq!(
            member_value(ValueRef::Text(br#"{"a":[1]}"#), &field("json")).unwrap(),
            Some(serde_json::json!({"a": [1]}))
        );
        assert_eq!(member_value(ValueRef::Null, &field("")).unwrap(), None);
        assert!(column_value(&serde_json::json!({"lat": 1, "lon": 2}), &field("point")).is_err());
        assert!(column_value(
            &serde_json::json!([{"lat": 1, "lon": 2}]),
            &field("list point")
        )
        .is_err());
        assert_eq!(
            column_value(
                &serde_json::json!(["1500ms", "90m", "250\u{00b5}s"]),
                &field("list interval")
            )
            .unwrap(),
            SqlValue::Text(r#"["1.5s","1h30m0s","250us"]"#.into())
        );
        assert_eq!(
            column_value(&serde_json::json!([]), &field("list interval")).unwrap(),
            SqlValue::Text("[]".into())
        );
        assert!(column_value(&serde_json::json!(["1 day"]), &field("list interval")).is_err());
        let micro_list = "[\"250\u{00b5}s\",\"1500ms\"]";
        assert_eq!(
            member_value(
                ValueRef::Text(micro_list.as_bytes()),
                &field("list interval")
            )
            .unwrap(),
            Some(serde_json::json!(["250us", "1.5s"]))
        );
        assert_eq!(
            member_value(ValueRef::Text(b"[]"), &field("list interval")).unwrap(),
            Some(serde_json::json!([]))
        );
        assert!(member_value(
            ValueRef::Text(br#"["not a duration"]"#),
            &field("list interval")
        )
        .is_err());
    }

    #[test]
    fn numeric_canonicalizes_and_vectors_are_json_text_on_sqlite() {
        // Generic.Decimal canonicalizes on SQLite, and a vector is its JSON text (#662).
        assert_eq!(
            column_value_with(&Value::from("007.50"), &field(""), true, false).unwrap(),
            SqlValue::Text("7.5".into())
        );
        assert_eq!(
            column_value_with(
                &serde_json::json!(["01.20", "-0.00"]),
                &field("list"),
                true,
                false
            )
            .unwrap(),
            SqlValue::Text(r#"["1.2","0"]"#.into())
        );
        assert!(column_value_with(&Value::from("NaN"), &field(""), true, false).is_err());
        assert_eq!(
            column_value_with(&serde_json::json!([0.5, -1, 1e-7]), &field(""), false, true)
                .unwrap(),
            SqlValue::Text("[0.5,-1,1e-7]".into())
        );
        assert_eq!(
            column_value_with(
                &serde_json::json!([[0.5, -1, 2], [0.25, 0, -0.125]]),
                &field("list"),
                false,
                true
            )
            .unwrap(),
            SqlValue::Text("[[0.5,-1,2],[0.25,0,-0.125]]".into())
        );
        assert!(column_value_with(&serde_json::json!("[1,2]"), &field(""), false, true).is_err());
        assert!(column_value_with(
            &serde_json::json!([[1, 2], "x"]),
            &field("list"),
            false,
            true
        )
        .is_err());
        assert_eq!(
            vector_member(ValueRef::Text(b"[[0.5,-1,2],[0.25,0,-0.125]]")).unwrap(),
            Some(serde_json::json!([[0.5, -1, 2], [0.25, 0, -0.125]]))
        );
        assert_eq!(vector_member(ValueRef::Null).unwrap(), None);
        assert!(vector_member(ValueRef::Integer(1)).is_err());
        assert_eq!(
            member_value_with(ValueRef::Real(12.5), &field(""), true).unwrap(),
            Some(Value::from("12.5"))
        );
        assert_eq!(
            member_value_with(ValueRef::Integer(42), &field(""), true).unwrap(),
            Some(Value::from("42"))
        );
        assert_eq!(
            member_value_with(ValueRef::Text(b"007.50"), &field(""), true).unwrap(),
            Some(Value::from("7.5"))
        );
        assert_eq!(
            member_value_with(
                ValueRef::Text(br#"["01.20","-0.00"]"#),
                &field("list"),
                true
            )
            .unwrap(),
            Some(serde_json::json!(["1.2", "0"]))
        );
    }
}
