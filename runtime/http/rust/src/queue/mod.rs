//! The queue client of a Rust API (D53, D65; section 8.8 of
//! `docs/stack-model.md`), the twin of the Go ORM's `queues.go` and of the
//! TypeScript runtime's `queue.ts`. There is no Rust ORM, so a DB service's
//! Rust types crate carries each of its queues as a descriptor, a JSON
//! constant in its `queues.rs` that [`QueueDefinition::parse`] reads: the
//! table, the retries, backoff and lease, the column each field of the
//! message writes, and the statements on Postgres, which the generator
//! writes from the one source the Go ORM's and the TypeScript types' come
//! from (`sqlutil.PostgresQueueStatements`). So a message one language
//! enqueues another claims, completes, fails, extends and releases alike.
//!
//! [`enqueue`] writes a message in the caller's transaction, so it commits
//! with the writes that caused it, or not at all. A [`PostgresQueue`]
//! claims, completes, fails, extends, releases and prunes messages for a
//! worker, over the pool: a claim first marks dead each message whose last
//! attempt's claim expired, then takes up to n messages that are ready and
//! due, or claimed past their claim's expiry, with `FOR UPDATE SKIP
//! LOCKED`, and gives each a new claim token and one more attempt. Each
//! change but the claim and the prune refuses a token that no longer claims
//! the message with [`QueueError::ClaimLost`]. A failed message waits the
//! backoff, doubled for each attempt before it and capped at the maximum
//! backoff (D68), and a prune deletes a batch of the messages done for the
//! queue's retention, never a dead one. Delivery is at least once, and
//! times are the database's clock.
//!
//! A message crosses to its row through its serde form, as the TypeScript
//! client's crosses through its object: each field of the descriptor is the
//! member of the message's JSON named for it, and its column is written and
//! read as the `codec` module's documentation says. A member a message
//! leaves out or sets to null takes its column's default, and an enum
//! field with a schema default writes that default, as the Go ORM writes
//! them; a NULL column leaves its member out of the message.

#[cfg(feature = "postgres")]
pub(crate) mod codec;
mod duration;
#[cfg(feature = "sqlite")]
pub(crate) mod sqlite;

#[cfg(feature = "postgres")]
use std::borrow::Cow;
use std::fmt;
#[cfg(feature = "postgres")]
use std::marker::PhantomData;
#[cfg(feature = "postgres")]
use std::sync::Arc;
use std::time::Duration;

#[cfg(feature = "postgres")]
use deadpool_postgres::GenericClient;
#[cfg(feature = "postgres")]
use serde::de::DeserializeOwned;
use serde::Deserialize;
#[cfg(feature = "postgres")]
use serde::Serialize;
#[cfg(feature = "postgres")]
use serde_json::Map;
use serde_json::Value;
#[cfg(feature = "postgres")]
use tokio_postgres::types::ToSql;
#[cfg(feature = "postgres")]
use tokio_postgres::Row;

use crate::error::chain;
#[cfg(feature = "postgres")]
use crate::postgres::Pool;
#[cfg(feature = "postgres")]
use codec::{is_json, param_text_for, Column, DecimalColumn, Text};
#[cfg(feature = "sqlite")]
pub use sqlite::{
    enqueue_sqlite, enqueue_sqlite_in, enqueue_sqlite_in_tenant, enqueue_sqlite_in_tenant_delayed,
    SqliteQueue,
};

/// What a claim records, before the reason, on a message it took but could
/// not read as its type: it fails that message alone, as a handler that
/// failed would, and returns the others, so one undecodable row neither
/// strands its batch nor burns its neighbours' attempts. Go and TypeScript
/// record the same words.
pub const UNREADABLE: &str = "the message could not be read";

/// What a refused change says of a token that no longer claims its
/// message, as Go's `ErrClaimLost` and TypeScript's `ClaimLostError` say it.
pub const CLAIM_LOST: &str =
    "the claim on the message is lost: it expired, and another worker may hold the message";

/// What a queue refused or could not do. Each message names the queue's
/// table, and for a change the message's ID, as Go's and TypeScript's do.
#[derive(Clone, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub enum QueueError {
    /// A descriptor that does not parse, or that a queue cannot run.
    Definition(String),
    /// The token no longer claims the message: its claim expired, and
    /// another worker may hold it. Complete, fail, extend and release
    /// return it, as Go's return `ErrClaimLost`.
    ClaimLost(String),
    /// The database failed or refused a statement, or a message could not
    /// be written to its row or read from it. The message holds the chain
    /// of causes.
    Failed(String),
}

impl QueueError {
    /// Whether the token no longer claims the message.
    pub fn is_claim_lost(&self) -> bool {
        matches!(self, QueueError::ClaimLost(_))
    }

    fn failed(context: &str, err: &(dyn std::error::Error + 'static)) -> Self {
        QueueError::Failed(format!("{context}: {}", chain(err)))
    }
}

impl fmt::Display for QueueError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            QueueError::Definition(message)
            | QueueError::ClaimLost(message)
            | QueueError::Failed(message) => f.write_str(message),
        }
    }
}

impl std::error::Error for QueueError {}

/// A field of a queue's message and the column it writes, in the
/// descriptor's member names, TypeScript's `QueueField`.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueueField {
    /// The message's member: the field's name in the schema, which its
    /// Rust type serializes it as.
    pub name: String,
    /// Its column, quoted for SQL where it must be.
    pub column: String,
    /// The column holds the value as JSON.
    #[serde(default)]
    pub json: bool,
    /// The kind of JSON value a JSON column holds for the member's type,
    /// `object` or `list`, or none for a JSON scalar. The message's Rust
    /// type holds a claimed row to it, so this only says what the
    /// descriptor says.
    #[serde(default)]
    pub shape: Option<String>,
    /// The column holds a list as a Postgres array.
    #[serde(default)]
    pub list: bool,
    /// The schema's default of an enum, which a message that leaves the
    /// member unset writes.
    #[serde(default)]
    pub default: Option<String>,
    /// The column, or each element of its list, is a `POINT`, which a
    /// location, `{lat, lon}`, writes. The client writes and reads it by
    /// the column's type, so this only says what the descriptor says.
    #[serde(default)]
    pub point: bool,
    /// The column, or each element of its list, is an `INTERVAL`, which a
    /// duration's text writes. On SQLite, each value is held in canonical
    /// duration text; on Postgres, the client writes and reads it by the
    /// column's type.
    #[serde(default)]
    pub interval: bool,
    /// The column, or each element of its list, holds a UUID: on SQLite
    /// its lowercase hyphenated text, which the Postgres client reads by
    /// the column's type.
    #[serde(default)]
    pub uuid: bool,
    /// The column, or each element of its list, holds a timestamp: on
    /// SQLite RFC 3339 in UTC.
    #[serde(default)]
    pub timestamp: bool,
    /// The column, or each element of its list, holds a boolean: on SQLite
    /// 1 or 0 in a column, true or false in a list.
    #[serde(default)]
    pub boolean: bool,
}

/// A queue's statements on Postgres, TypeScript's `QueueStatements`:
/// `insert` begins an enqueue; `expire` marks dead each message whose last
/// attempt's claim expired (`$1` the retries); `claim` claims up to `$1` due
/// messages for `$2` seconds; `complete`, `fail`, `extend` and `release`
/// change message `$1` while token `$2` claims it; `prune` deletes up to
/// `$2` messages done `$1` seconds ago or more. Its statements on SQLite
/// take the same parameters, numbered `?1`, `?2` (D53, amended).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
pub struct QueueStatements {
    pub insert: String,
    /// The due time of a message enqueued with a delay (D80): the
    /// database's clock plus the seconds of its one parameter, `$1` (`?1`
    /// on SQLite). An enqueue with a delay writes `due_at` first, with
    /// this value, and numbers the columns its message sets from `$2`.
    /// Empty in a descriptor written before a delay existed.
    #[serde(default, rename = "dueIn")]
    pub due_in: String,
    /// Ends an enqueue on a queue that keeps one ready message per key
    /// (D80): what it does when a ready message holds the message's key,
    /// which replaces that message or keeps it. Empty for other queues.
    #[serde(default)]
    pub conflict: String,
    pub expire: String,
    pub claim: String,
    pub complete: String,
    pub fail: String,
    pub extend: String,
    pub release: String,
    pub prune: String,
    /// On Postgres alone: takes slot `$1` of the locks a worker in drain
    /// mode holds while it runs (D145), a session advisory lock named for
    /// the queue's table, and returns whether it took it, the lock the Go
    /// and TypeScript workers take ([`PostgresQueue::slot`]). Empty on
    /// SQLite, and in a descriptor written before.
    #[serde(default)]
    pub slot: String,
    /// The seconds until the first ready message that is not due yet falls
    /// due, by the database's clock (or `?1` for `sqliteAtStatements`), or
    /// NULL when none waits (D145), which a worker in drain mode that found
    /// its queue idle reads before it stops. Empty in descriptors written
    /// before the statement existed.
    #[serde(default, rename = "nextDue")]
    pub next_due: String,
    /// On SQLite alone: whether a message is due, which a claim reads
    /// before it takes the write lock; empty on Postgres.
    #[serde(default)]
    pub due: String,
}

/// A queue of a database, as its Rust types crate's `queues.rs` describes
/// it, in TypeScript's `QueueDefinition`'s member names.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(from = "WireQueueDefinition")]
pub struct QueueDefinition {
    /// The `@queue` class.
    pub name: String,
    /// The DB service name, for keying `QUEUE_WAKES` by `<database>/<queue>`
    /// (D145). Absent in descriptors written before this field existed.
    pub database: Option<String>,
    /// Its table, quoted for SQL where it must be.
    pub table: String,
    /// How many times a message whose handler fails is handled again
    /// before it is dead.
    pub retries: u32,
    /// How long a message that failed once waits before it is due again;
    /// each failure after doubles it.
    pub backoff_seconds: u64,
    /// The longest a failed message waits, however many times it failed.
    pub max_backoff_seconds: u64,
    /// How long a claim holds a message unless its worker extends it.
    pub lease_seconds: u64,
    /// How long a done message stays before a prune deletes it; zero
    /// deletes it as it completes.
    pub retain_seconds: u64,
    /// The message's fields, in the order a claim returns their columns.
    pub fields: Vec<QueueField>,
    pub statements: QueueStatements,
    /// Its statements on SQLite, for a database whose DB service lists the
    /// sqlite dialect, which [`SqliteQueue`] runs.
    pub sqlite_statements: Option<QueueStatements>,
    /// Its statements on SQLite at a time each takes as its last
    /// parameter, which a worker's drain runs at the time its host gave it
    /// (D116); a descriptor written before them has none, and a drain then
    /// goes by the database's clock.
    pub sqlite_at_statements: Option<QueueStatements>,
    /// Whether this queue is `@tenantScoped` (#923): enqueue stamps `tenant_id`
    /// and claim reads it from column `4 + fields.len()`.
    pub tenant_scoped: bool,
    /// Message field names declaring `Default<T, "now">`, parsed from each
    /// descriptor field's `defaultNow` flag (#667).
    default_now_fields: std::collections::BTreeSet<String>,
    /// Message field names holding a `NUMERIC` decimal (`Generic.Decimal`),
    /// parsed from each descriptor field's `numeric` flag (#662).
    numeric_fields: std::collections::BTreeSet<String>,
    /// Message field names holding a pgvector `vector(n)` (`Embedding.Vector`),
    /// parsed from each descriptor field's `vector` and `dimensions` flags (#662).
    vector_fields: std::collections::BTreeMap<String, Option<usize>>,
}

#[derive(Deserialize)]
struct WireQueueField {
    #[serde(default, rename = "defaultNow")]
    default_now: bool,
    #[serde(default)]
    numeric: bool,
    #[serde(default)]
    vector: bool,
    #[serde(default)]
    dimensions: Option<usize>,
    #[serde(flatten)]
    field: QueueField,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct WireQueueDefinition {
    name: String,
    #[serde(default)]
    database: Option<String>,
    table: String,
    retries: u32,
    backoff_seconds: u64,
    max_backoff_seconds: u64,
    lease_seconds: u64,
    retain_seconds: u64,
    fields: Vec<WireQueueField>,
    statements: QueueStatements,
    #[serde(default)]
    sqlite_statements: Option<QueueStatements>,
    #[serde(default)]
    sqlite_at_statements: Option<QueueStatements>,
    #[serde(default)]
    tenant_scoped: bool,
}

impl From<WireQueueDefinition> for QueueDefinition {
    fn from(wire: WireQueueDefinition) -> Self {
        let mut default_now_fields = std::collections::BTreeSet::new();
        let mut numeric_fields = std::collections::BTreeSet::new();
        let mut vector_fields = std::collections::BTreeMap::new();
        let fields = wire
            .fields
            .into_iter()
            .map(|wf| {
                if wf.default_now {
                    default_now_fields.insert(wf.field.name.clone());
                }
                if wf.numeric {
                    numeric_fields.insert(wf.field.name.clone());
                }
                if wf.vector {
                    vector_fields.insert(wf.field.name.clone(), wf.dimensions);
                }
                wf.field
            })
            .collect();
        QueueDefinition {
            name: wire.name,
            database: wire.database,
            table: wire.table,
            retries: wire.retries,
            backoff_seconds: wire.backoff_seconds,
            max_backoff_seconds: wire.max_backoff_seconds,
            lease_seconds: wire.lease_seconds,
            retain_seconds: wire.retain_seconds,
            fields,
            statements: wire.statements,
            sqlite_statements: wire.sqlite_statements,
            sqlite_at_statements: wire.sqlite_at_statements,
            tenant_scoped: wire.tenant_scoped,
            default_now_fields,
            numeric_fields,
            vector_fields,
        }
    }
}

impl QueueDefinition {
    /// Reports whether the named message field declares `Default<T, "now">`.
    pub fn field_defaults_to_now(&self, field_name: &str) -> bool {
        self.default_now_fields.contains(field_name)
    }

    /// Reports whether the named message field holds a `NUMERIC` decimal
    /// (`Generic.Decimal`).
    pub fn field_is_numeric(&self, field_name: &str) -> bool {
        self.numeric_fields.contains(field_name)
    }

    /// Reports whether the named message field holds a pgvector `vector(n)`
    /// (`Embedding.Vector`).
    pub fn field_is_vector(&self, field_name: &str) -> bool {
        self.vector_fields.contains_key(field_name)
    }

    /// Returns the declared dimensions of a vector message field, when set.
    pub fn field_vector_dimensions(&self, field_name: &str) -> Option<usize> {
        self.vector_fields.get(field_name).copied().flatten()
    }

    /// Reads a descriptor: the JSON a Rust types crate's `queues.rs` holds.
    /// It refuses one that is not a descriptor, or whose queue cannot run:
    /// no name, table or statement, a field without its name or column, a
    /// lease of zero, or a maximum backoff under the backoff.
    pub fn parse(json: &str) -> Result<Self, QueueError> {
        let definition: QueueDefinition = serde_json::from_str(json)
            .map_err(|err| QueueError::Definition(format!("a queue descriptor: {err}")))?;
        definition.check()?;
        Ok(definition)
    }

    fn check(&self) -> Result<(), QueueError> {
        let refuse = |problem: String| {
            Err(QueueError::Definition(format!(
                "the descriptor of queue {}: {problem}",
                if self.name.is_empty() {
                    "<unnamed>"
                } else {
                    &self.name
                }
            )))
        };
        if self.name.is_empty() {
            return refuse("it has no name".to_string());
        }
        if self.table.is_empty() {
            return refuse("it has no table".to_string());
        }
        if self.lease_seconds == 0 {
            return refuse("its lease is 0 s; it is positive".to_string());
        }
        if self.max_backoff_seconds < self.backoff_seconds {
            return refuse(format!(
                "its maximum backoff, {} s, is under its backoff, {} s",
                self.max_backoff_seconds, self.backoff_seconds
            ));
        }
        for (i, field) in self.fields.iter().enumerate() {
            if field.name.is_empty() || field.column.is_empty() {
                return refuse(format!("field {i} lacks its name or its column"));
            }
        }
        for (dialect, s) in [
            ("", Some(&self.statements)),
            ("SQLite ", self.sqlite_statements.as_ref()),
            ("SQLite at-a-time ", self.sqlite_at_statements.as_ref()),
        ] {
            let Some(s) = s else { continue };
            let statements = [
                ("insert", &s.insert),
                ("expire", &s.expire),
                ("claim", &s.claim),
                ("complete", &s.complete),
                ("fail", &s.fail),
                ("extend", &s.extend),
                ("release", &s.release),
                ("prune", &s.prune),
            ];
            for (name, sql) in statements {
                if sql.trim().is_empty() {
                    return refuse(format!("its {dialect}{name} statement is empty"));
                }
            }
        }
        Ok(())
    }

    /// How long a claim holds a message unless extended.
    pub fn lease(&self) -> Duration {
        Duration::from_secs(self.lease_seconds)
    }

    /// How long a message that failed once waits before it is due again.
    pub fn backoff(&self) -> Duration {
        Duration::from_secs(self.backoff_seconds)
    }

    /// The longest a failed message waits.
    pub fn max_backoff(&self) -> Duration {
        Duration::from_secs(self.max_backoff_seconds)
    }

    /// How long a done message stays before a prune deletes it.
    pub fn retain(&self) -> Duration {
        Duration::from_secs(self.retain_seconds)
    }
}

/// One of the locks a worker in drain mode holds while it runs (D145),
/// which [`PostgresQueue::slot`] takes: dropping it gives the lock back.
/// [`Slot::none`] holds nothing, for a queue that has no such lock, on
/// which every worker started drains.
pub struct Slot {
    _held: Option<Box<dyn Send + Sync>>,
}

impl Slot {
    /// A slot that holds nothing.
    pub fn none() -> Self {
        Self { _held: None }
    }

    /// A slot that holds `held` until it is dropped: what gives the lock
    /// back as it drops, a connection that closes or a guard of a test's.
    pub fn holding(held: impl Send + Sync + 'static) -> Self {
        Self {
            _held: Some(Box::new(held)),
        }
    }
}

impl fmt::Debug for Slot {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Slot")
            .field("held", &self._held.is_some())
            .finish()
    }
}

/// A claimed message: its ID, the token of the claim, which attempt this
/// is, from 1, optional W3C traceparent captured at enqueue, optional
/// `tenant_id` for `@tenantScoped` queues (#923), and the message.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Claim<M> {
    pub id: String,
    pub token: String,
    pub attempt: u32,
    pub traceparent: Option<String>,
    pub tenant_id: Option<String>,
    pub message: M,
}

impl<M> Claim<M> {
    /// Restores a validated [`crate::tenancy::TenantContext`] from
    /// [`Self::tenant_id`], when present (#923).
    pub fn tenant_context(
        &self,
    ) -> Result<Option<crate::tenancy::TenantContext>, crate::tenancy::TenantError> {
        self.tenant_id
            .as_deref()
            .map(crate::tenancy::TenantContext::restore_for_worker)
            .transpose()
    }
}

#[cfg(all(feature = "otel", any(feature = "postgres", feature = "sqlite")))]
pub(crate) fn current_traceparent() -> Option<String> {
    crate::telemetry::current_traceparent()
}

#[cfg(all(not(feature = "otel"), any(feature = "postgres", feature = "sqlite")))]
pub(crate) fn current_traceparent() -> Option<String> {
    None
}

/// What an enqueue ends with after its VALUES: a space and the queue's
/// conflict clause, or nothing (D80).
#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn conflict_of(statements: &QueueStatements) -> String {
    if statements.conflict.is_empty() {
        String::new()
    } else {
        format!(" {}", statements.conflict)
    }
}

#[cfg(feature = "postgres")]
/// Whether `err` is the unique violation of a queue's index of claimed or
/// of ready messages by key (D80): a claim on a queue that holds one claim
/// per key meets it when another worker's claim of the key commits first,
/// and a fail or a release on a queue that keeps one ready message per key
/// when a concurrent enqueue of the key does. The claim then takes nothing,
/// and the fail or the release runs once more, when the ready message it
/// sees takes its place, as the Go ORM's and TypeScript's do.
fn key_held(err: &tokio_postgres::Error) -> bool {
    err.code() == Some(&tokio_postgres::error::SqlState::UNIQUE_VIOLATION)
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
/// Validates and canonicalizes a finite plain-notation decimal string
/// (`Generic.Decimal`), matching superscalar's canonical form: optional leading
/// `-` (omitted for zero), no `+`, no leading zeros before the decimal point
/// except a single `0`, no trailing zeros after the decimal point, and no
/// scientific notation, `NaN`, or infinities.
pub(crate) fn canonical_decimal(input: &str) -> Result<String, String> {
    let trimmed = input.trim();
    if trimmed.is_empty() {
        return Err("decimal must not be empty".to_string());
    }
    let (negative, unsigned) = match trimmed.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, trimmed.strip_prefix('+').unwrap_or(trimmed)),
    };
    let (integer, fraction) = match unsigned.split_once('.') {
        Some((whole, frac)) => {
            if whole.is_empty()
                || frac.is_empty()
                || !whole.bytes().all(|b| b.is_ascii_digit())
                || !frac.bytes().all(|b| b.is_ascii_digit())
            {
                return Err(format!("{input:?} is no decimal"));
            }
            (whole, frac)
        }
        None => {
            if unsigned.is_empty() || !unsigned.bytes().all(|b| b.is_ascii_digit()) {
                return Err(format!("{input:?} is no decimal"));
            }
            (unsigned, "")
        }
    };
    let integer = integer.trim_start_matches('0');
    let fraction = fraction.trim_end_matches('0');
    let mut out = String::with_capacity(trimmed.len() + 1);
    if negative && !(integer.is_empty() && fraction.is_empty()) {
        out.push('-');
    }
    out.push_str(if integer.is_empty() { "0" } else { integer });
    if !fraction.is_empty() {
        out.push('.');
        out.push_str(fraction);
    }
    Ok(out)
}

/// Whether a message leaves a member unset: absent or null, or an enum
/// with a default or a `Default<T, "now">` field set to the empty string,
/// as Go reads its zero value.
fn unset(value: Option<&Value>, field: &QueueField, default_now: bool) -> bool {
    match value {
        None | Some(Value::Null) => true,
        Some(Value::String(text)) => (field.default.is_some() || default_now) && text.is_empty(),
        Some(_) => false,
    }
}

#[cfg(feature = "postgres")]
/// Writes `message` into `queue` in the transaction `client` runs, the
/// caller's: the message is due once the transaction commits, and never if
/// it rolls back. `client` is a deadpool `Transaction` (or a pool's
/// `Object` outside one, which commits the message alone). Each member the
/// message sets writes its column; one it leaves unset takes the column's
/// default, and an enum with a schema default writes that default. The
/// statement is prepared once per connection, in the pool's statement
/// cache.
pub async fn enqueue<C, M>(
    client: &C,
    queue: &QueueDefinition,
    message: &M,
) -> Result<(), QueueError>
where
    C: GenericClient,
    M: Serialize + ?Sized,
{
    enqueue_delayed(client, queue, message, Duration::ZERO, None).await
}

#[cfg(feature = "postgres")]
/// Writes `message` into `queue` as [`enqueue`] does, due once `delay` has
/// passed by the database's clock (D80): no worker claims it before. A
/// delay of zero is due at once. On a queue that replaces the ready message
/// of a key, the ready message takes this due time with the new message's
/// fields.
pub async fn enqueue_in<C, M>(
    client: &C,
    queue: &QueueDefinition,
    message: &M,
    delay: Duration,
) -> Result<(), QueueError>
where
    C: GenericClient,
    M: Serialize + ?Sized,
{
    enqueue_delayed(client, queue, message, delay, None).await
}

#[cfg(feature = "postgres")]
/// Writes `message` into a `@tenantScoped` `queue` stamped with `tenant` (#923).
pub async fn enqueue_in_tenant<C, M>(
    client: &C,
    queue: &QueueDefinition,
    message: &M,
    tenant: &crate::tenancy::TenantContext,
) -> Result<(), QueueError>
where
    C: GenericClient,
    M: Serialize + ?Sized,
{
    enqueue_delayed(client, queue, message, Duration::ZERO, Some(tenant)).await
}

#[cfg(feature = "postgres")]
/// Writes `message` into a `@tenantScoped` `queue` stamped with `tenant`, due
/// once `delay` has passed (#923).
pub async fn enqueue_in_tenant_delayed<C, M>(
    client: &C,
    queue: &QueueDefinition,
    message: &M,
    delay: Duration,
    tenant: &crate::tenancy::TenantContext,
) -> Result<(), QueueError>
where
    C: GenericClient,
    M: Serialize + ?Sized,
{
    enqueue_delayed(client, queue, message, delay, Some(tenant)).await
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
/// The statements' `dueIn` for an enqueue with `delay`, or `None` for one
/// with none; an error for a delay on a queue whose descriptor was written
/// before a delay existed.
pub(crate) fn due_in<'a>(
    table: &str,
    statements: &'a QueueStatements,
    delay: Duration,
) -> Result<Option<&'a str>, QueueError> {
    if delay.is_zero() {
        return Ok(None);
    }
    if statements.due_in.is_empty() {
        return Err(QueueError::Failed(format!(
            "enqueue on {table}: the queue's descriptor holds no dueIn statement, so it cannot delay a message; build its DB service again to write one"
        )));
    }
    Ok(Some(&statements.due_in))
}

#[cfg(feature = "postgres")]
/// [`enqueue`], with the delay [`enqueue_in`] gives it and optional explicit
/// tenant context (#923).
async fn enqueue_delayed<C, M>(
    client: &C,
    queue: &QueueDefinition,
    message: &M,
    delay: Duration,
    explicit_tenant: Option<&crate::tenancy::TenantContext>,
) -> Result<(), QueueError>
where
    C: GenericClient,
    M: Serialize + ?Sized,
{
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
    let due = due_in(&queue.table, &queue.statements, delay)?;
    // due_at goes first: the statement numbers the delay's seconds $1.
    let offset = usize::from(due.is_some());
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
    let mut fields: Vec<(&QueueField, Cow<'_, Value>)> = Vec::new();
    for field in &queue.fields {
        let default_now = queue.field_defaults_to_now(&field.name);
        match members.get(&field.name) {
            Some(value) if !unset(Some(value), field, default_now) => {
                fields.push((field, Cow::Borrowed(value)))
            }
            _ => {
                if let Some(default) = &field.default {
                    fields.push((field, Cow::Owned(Value::String(default.clone()))));
                }
            }
        }
    }
    let traceparent = current_traceparent();
    let tp_count = usize::from(traceparent.is_some());
    let tenant_count = usize::from(tenant.is_some());
    let sql = if fields.is_empty() && due.is_none() && traceparent.is_none() && tenant.is_none() {
        format!("{} DEFAULT VALUES", queue.statements.insert)
    } else {
        let total = fields.len() + offset + tp_count + tenant_count;
        let mut columns: Vec<&str> = Vec::with_capacity(total);
        let mut placeholders: Vec<String> = Vec::with_capacity(total);
        if let Some(due) = due {
            columns.push("due_at");
            placeholders.push(due.to_owned());
        }
        for (i, (field, _)) in fields.iter().enumerate() {
            columns.push(field.column.as_str());
            placeholders.push(format!("${}", i + 1 + offset));
        }
        let mut next_param = fields.len() + 1 + offset;
        if traceparent.is_some() {
            columns.push("traceparent");
            placeholders.push(format!("${next_param}"));
            next_param += 1;
        }
        if tenant.is_some() {
            columns.push("\"tenant_id\"");
            if queue.tenant_scoped {
                placeholders.push("(SELECT _tid::uuid FROM _tenant_scope)".to_owned());
            } else {
                placeholders.push(format!("${next_param}"));
            }
        }
        let insert_sql = format!(
            "{} ({}) VALUES ({}){}",
            queue.statements.insert,
            columns.join(", "),
            placeholders.join(", "),
            conflict_of(&queue.statements)
        );
        if queue.tenant_scoped && tenant.is_some() {
            format!(
                "WITH _tenant_scope AS MATERIALIZED (SELECT set_config('app.tenant_id', ${next_param}::text, true) AS _tid) {insert_sql}"
            )
        } else {
            insert_sql
        }
    };
    let statement = client
        .prepare_cached(&sql)
        .await
        .map_err(|err| QueueError::failed(&context(), &err))?;
    let expected = fields.len() + offset + tp_count + tenant_count;
    if statement.params().len() != expected {
        return Err(QueueError::Failed(format!(
            "{}: the insert takes {} values, and the message sets {}",
            context(),
            statement.params().len(),
            expected
        )));
    }
    let mut params = Vec::with_capacity(expected);
    if due.is_some() {
        params.push(Text::of(delay.as_secs_f64()));
    }
    for ((field, value), ty) in fields.iter().zip(statement.params().iter().skip(offset)) {
        let text = param_text_for(
            value,
            ty,
            field.json,
            queue.field_is_numeric(&field.name),
            queue.field_is_vector(&field.name),
        )
        .map_err(|err| QueueError::Failed(format!("{}: field {}: {err}", context(), field.name)))?;
        params.push(Text(text));
    }
    if let Some(tp) = traceparent {
        params.push(Text(Some(tp)));
    }
    if let Some(tc) = tenant {
        let tenant_ty = &statement.params()[params.len()];
        let text = param_text_for(
            &Value::String(tc.tenant_id().to_owned()),
            tenant_ty,
            false,
            false,
            false,
        )
        .map_err(|err| QueueError::Failed(format!("{}: tenant_id: {err}", context())))?;
        params.push(Text(text));
    }
    let refs: Vec<&(dyn ToSql + Sync)> = params.iter().map(|p| p as &(dyn ToSql + Sync)).collect();
    client
        .execute(&statement, &refs)
        .await
        .map_err(|err| QueueError::failed(&context(), &err))?;
    // The wake of the queue's drain worker, after the statement and before
    // the caller's transaction commits (D145): a hint that fails nothing.
    let key = crate::wake::key(queue.database.as_deref(), &queue.name);
    crate::wake::enqueued(&key, delay);
    Ok(())
}

#[cfg(feature = "postgres")]
/// The claims of a queue over a pool, which a worker makes, its messages
/// read as `M`. Each runs the descriptor's statement on a connection of the
/// pool, prepared once per connection.
pub struct PostgresQueue<M> {
    pool: Pool,
    definition: Arc<QueueDefinition>,
    message: PhantomData<fn() -> M>,
}

#[cfg(feature = "postgres")]
impl<M> Clone for PostgresQueue<M> {
    fn clone(&self) -> Self {
        Self {
            pool: self.pool.clone(),
            definition: Arc::clone(&self.definition),
            message: PhantomData,
        }
    }
}

#[cfg(feature = "postgres")]
impl<M> fmt::Debug for PostgresQueue<M> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("PostgresQueue")
            .field("name", &self.definition.name)
            .field("table", &self.definition.table)
            .finish_non_exhaustive()
    }
}

#[cfg(feature = "postgres")]
impl<M: DeserializeOwned> PostgresQueue<M> {
    /// The claims of the queue `definition` describes, over `pool`.
    pub fn new(pool: Pool, definition: QueueDefinition) -> Self {
        Self {
            pool,
            definition: Arc::new(definition),
            message: PhantomData,
        }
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

    /// Marks dead each message whose last attempt's claim expired, then
    /// claims up to `n` due messages for `lease`, and reads each. A message
    /// that does not read as `M` is claimed already, so it is failed alone,
    /// its cause [`UNREADABLE`] and why, and the others are returned.
    pub async fn claim(&self, n: usize, lease: Duration) -> Result<Vec<Claim<M>>, QueueError> {
        if n == 0 {
            return Ok(Vec::new());
        }
        let context = format!("claim on {}", self.definition.table);
        let mut client = self.client(&context).await?;
        let statements = &self.definition.statements;
        let rows = if self.definition.tenant_scoped {
            let tx = self.begin_rls_tx(&mut client, &context).await?;
            let expire = tx
                .prepare_cached(&statements.expire)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            tx.execute(&expire, &[&Text::of(self.definition.retries)])
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let claim = tx
                .prepare_cached(&statements.claim)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let rows = match tx
                .query(&claim, &[&Text::of(n), &Text::of(lease.as_secs_f64())])
                .await
            {
                Ok(rows) => rows,
                Err(err) if key_held(&err) => return Ok(Vec::new()),
                Err(err) => return Err(QueueError::failed(&context, &err)),
            };
            tx.commit()
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            rows
        } else {
            let expire = client
                .prepare_cached(&statements.expire)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            client
                .execute(&expire, &[&Text::of(self.definition.retries)])
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let claim = client
                .prepare_cached(&statements.claim)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            match client
                .query(&claim, &[&Text::of(n), &Text::of(lease.as_secs_f64())])
                .await
            {
                Ok(rows) => rows,
                Err(err) if key_held(&err) => return Ok(Vec::new()),
                Err(err) => return Err(QueueError::failed(&context, &err)),
            }
        };
        drop(client);
        let mut claims = Vec::with_capacity(rows.len());
        for row in &rows {
            match self.claim_of(row) {
                Ok(claim) => claims.push(claim),
                Err(err) => {
                    let (Ok(id), Ok(token)) =
                        (row.try_get::<_, String>(0), row.try_get::<_, String>(1))
                    else {
                        return Err(err);
                    };
                    // A failure to record it leaves the message to its lease.
                    let _ = self
                        .fail(&id, &token, &format!("{UNREADABLE}: {err}"))
                        .await;
                }
            }
        }
        Ok(claims)
    }

    /// A claimed row, `[id, token, attempt, ...the message's columns]`, as
    /// its claim.
    fn claim_of(&self, row: &Row) -> Result<Claim<M>, QueueError> {
        let table = &self.definition.table;
        let read =
            |err: tokio_postgres::Error| QueueError::failed(&format!("claim on {table}"), &err);
        let id: String = row.try_get(0).map_err(read)?;
        let token: String = row.try_get(1).map_err(read)?;
        let attempt: i32 = row.try_get(2).map_err(read)?;
        let message_error =
            |what: String| QueueError::Failed(format!("message {id} of {table}: {what}"));
        let mut members = Map::new();
        for (i, field) in self.definition.fields.iter().enumerate() {
            if !field.json && self.definition.field_is_numeric(&field.name) {
                let column: Option<DecimalColumn> = row.try_get(3 + i).map_err(|err| {
                    message_error(format!("field {}: {}", field.name, chain(&err)))
                })?;
                if let Some(DecimalColumn(value)) = column {
                    if !value.is_null() {
                        members.insert(field.name.clone(), value);
                    }
                }
                continue;
            }
            let column: Option<Column> = row
                .try_get(3 + i)
                .map_err(|err| message_error(format!("field {}: {}", field.name, chain(&err))))?;
            let Some(Column(mut value)) = column else {
                continue;
            };
            // A JSON field in a column that is not JSON holds its JSON text.
            if field.json && !is_json(row.columns()[3 + i].type_()) {
                if let Value::String(text) = &value {
                    value = serde_json::from_str(text).map_err(|err| {
                        message_error(format!("field {} holds no JSON: {err}", field.name))
                    })?;
                }
            }
            if !value.is_null() {
                members.insert(field.name.clone(), value);
            }
        }
        let message = serde_json::from_value(Value::Object(members))
            .map_err(|err| message_error(err.to_string()))?;
        let tp_idx = 3 + self.definition.fields.len();
        let traceparent = if row.len() > tp_idx {
            row.try_get::<_, Option<String>>(tp_idx)
                .map_err(read)?
                .filter(|s| !s.is_empty())
        } else {
            None
        };
        let tenant_idx = 4 + self.definition.fields.len();
        let tenant_id = if self.definition.tenant_scoped && row.len() > tenant_idx {
            row.try_get::<_, Option<String>>(tenant_idx)
                .map_err(read)?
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

    /// Marks the message `id`, which `token` claims, done.
    pub async fn complete(&self, id: &str, token: &str) -> Result<(), QueueError> {
        let sql = &self.definition.statements.complete;
        self.update("complete", sql, id, token, None).await
    }

    /// Records `cause` on the message `id`, which `token` claims, and makes
    /// it due again after the backoff, doubled for each attempt before and
    /// capped at the maximum backoff, or dead when its retries are spent.
    /// Returns whether the message is dead.
    pub async fn fail(&self, id: &str, token: &str, cause: &str) -> Result<bool, QueueError> {
        let context = format!("fail message {id} on {}", self.definition.table);
        let mut client = self.client(&context).await?;
        let params = [
            Text::of(id),
            Text::of(token),
            Text::of(self.definition.retries),
            Text::of(self.definition.backoff_seconds),
            Text::of(cause),
            Text::of(self.definition.max_backoff_seconds),
        ];
        let refs: Vec<&(dyn ToSql + Sync)> =
            params.iter().map(|p| p as &(dyn ToSql + Sync)).collect();
        let row = if self.definition.tenant_scoped {
            let tx = self.begin_rls_tx(&mut client, &context).await?;
            let statement = tx
                .prepare_cached(&self.definition.statements.fail)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let row = match tx.query_opt(&statement, &refs).await {
                Err(err) if key_held(&err) => {
                    drop(tx);
                    let tx2 = self.begin_rls_tx(&mut client, &context).await?;
                    let stmt2 = tx2
                        .prepare_cached(&self.definition.statements.fail)
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    let row = tx2
                        .query_opt(&stmt2, &refs)
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    tx2.commit()
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    row
                }
                Ok(row) => {
                    tx.commit()
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    row
                }
                Err(err) => return Err(QueueError::failed(&context, &err)),
            };
            row
        } else {
            let statement = client
                .prepare_cached(&self.definition.statements.fail)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            match client.query_opt(&statement, &refs).await {
                Err(err) if key_held(&err) => client.query_opt(&statement, &refs).await,
                result => result,
            }
            .map_err(|err| QueueError::failed(&context, &err))?
        };
        let Some(row) = row else {
            return Err(QueueError::ClaimLost(format!("{context}: {CLAIM_LOST}")));
        };
        let state: String = row
            .try_get(0)
            .map_err(|err| QueueError::failed(&context, &err))?;
        Ok(state == "dead")
    }

    /// Holds the message `id`, which `token` claims, for `lease` from now.
    pub async fn extend(&self, id: &str, token: &str, lease: Duration) -> Result<(), QueueError> {
        let sql = &self.definition.statements.extend;
        self.update(
            "extend",
            sql,
            id,
            token,
            Some(Text::of(lease.as_secs_f64())),
        )
        .await
    }

    /// Gives the message `id`, which `token` claims, back, due at once, its
    /// attempt not counted: its handler did not finish, and did not fail.
    pub async fn release(&self, id: &str, token: &str) -> Result<(), QueueError> {
        let sql = &self.definition.statements.release;
        self.update("release", sql, id, token, None).await
    }

    /// Deletes up to `limit` messages done for the queue's retention or
    /// longer, the oldest first, and returns how many it deleted. It never
    /// deletes a dead message.
    pub async fn prune(&self, limit: usize) -> Result<u64, QueueError> {
        if limit == 0 {
            return Ok(0);
        }
        let context = format!("prune {}", self.definition.table);
        let mut client = self.client(&context).await?;
        if self.definition.tenant_scoped {
            let tx = self.begin_rls_tx(&mut client, &context).await?;
            let statement = tx
                .prepare_cached(&self.definition.statements.prune)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let deleted = tx
                .execute(
                    &statement,
                    &[&Text::of(self.definition.retain_seconds), &Text::of(limit)],
                )
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            tx.commit()
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            return Ok(deleted);
        }
        let statement = client
            .prepare_cached(&self.definition.statements.prune)
            .await
            .map_err(|err| QueueError::failed(&context, &err))?;
        client
            .execute(
                &statement,
                &[&Text::of(self.definition.retain_seconds), &Text::of(limit)],
            )
            .await
            .map_err(|err| QueueError::failed(&context, &err))
    }

    /// Takes one of `slots` locks named for the queue, the first that is
    /// free, which a worker in drain mode holds while it runs (D145), so no
    /// more than `slots` of them drain the queue at once: `None` when every
    /// one is taken. The lock is the session's, on a connection the slot
    /// takes out of the pool and keeps, so dropping the slot closes the
    /// connection and gives the lock back, and a worker that dies gives it
    /// back as its connection ends. A descriptor written before the
    /// statement existed takes none: every worker started then drains.
    pub async fn slot(&self, slots: usize) -> Result<Option<Slot>, QueueError> {
        let sql = &self.definition.statements.slot;
        if sql.trim().is_empty() {
            return Ok(Some(Slot::none()));
        }
        let context = format!("take a slot of {}", self.definition.table);
        let client = self.client(&context).await?;
        let statement = client
            .prepare(sql)
            .await
            .map_err(|err| QueueError::failed(&context, &err))?;
        for slot in 1..=slots.max(1) {
            let row = client
                .query_one(&statement, &[&Text::of(slot)])
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let held: bool = row
                .try_get(0)
                .map_err(|err| QueueError::failed(&context, &err))?;
            if held {
                return Ok(Some(Slot::holding(deadpool_postgres::Object::take(client))));
            }
        }
        // The connection goes back to the pool holding no lock.
        Ok(None)
    }

    /// How long until the first ready message that is not due yet falls
    /// due, by the database's clock, or `None` when none waits (D145): a
    /// worker in drain mode that found the queue idle waits for one due
    /// within its horizon instead of stopping. A descriptor written before
    /// the statement existed reads none.
    pub async fn next_due(&self) -> Result<Option<Duration>, QueueError> {
        let sql = &self.definition.statements.next_due;
        if sql.trim().is_empty() {
            return Ok(None);
        }
        let context = format!(
            "read when the next message of {} is due",
            self.definition.table
        );
        let mut client = self.client(&context).await?;
        let row = if self.definition.tenant_scoped {
            let tx = self.begin_rls_tx(&mut client, &context).await?;
            let statement = tx
                .prepare_cached(sql)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            let row = tx
                .query_one(&statement, &[])
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            tx.commit()
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            row
        } else {
            let statement = client
                .prepare_cached(sql)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            client
                .query_one(&statement, &[])
                .await
                .map_err(|err| QueueError::failed(&context, &err))?
        };
        let seconds: Option<f64> = row
            .try_get(0)
            .map_err(|err| QueueError::failed(&context, &err))?;
        Ok(seconds
            .map(|seconds| Duration::try_from_secs_f64(seconds.max(0.0)).unwrap_or(Duration::MAX)))
    }

    /// A connection of the pool.
    async fn client(&self, context: &str) -> Result<deadpool_postgres::Object, QueueError> {
        self.pool
            .get()
            .await
            .map_err(|err| QueueError::failed(context, &err))
    }

    /// Opens a transaction on `client` and applies the transaction-local
    /// Postgres RLS GUC (`app.tenant_id` when a task-local `TenantContext` is
    /// active, else `app.tenant_bypass = 'on'` for platform workers claiming
    /// across tenants).
    async fn begin_rls_tx<'a>(
        &self,
        client: &'a mut deadpool_postgres::Object,
        context: &str,
    ) -> Result<deadpool_postgres::Transaction<'a>, QueueError> {
        let tx = client
            .transaction()
            .await
            .map_err(|err| QueueError::failed(context, &err))?;
        if let Some(tc) = crate::tenancy::current_tenant() {
            let tid = tc.tenant_id().to_owned();
            tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&tid])
                .await
                .map_err(|err| QueueError::failed(context, &err))?;
        } else {
            tx.execute("SELECT set_config('app.tenant_bypass', 'on', true)", &[])
                .await
                .map_err(|err| QueueError::failed(context, &err))?;
        }
        Ok(tx)
    }

    /// Runs `sql`, which changes the message `id` while `token` claims it,
    /// and refuses a change of no row as a lost claim.
    async fn update(
        &self,
        what: &str,
        sql: &str,
        id: &str,
        token: &str,
        extra: Option<Text>,
    ) -> Result<(), QueueError> {
        let context = format!("{what} message {id} on {}", self.definition.table);
        let mut client = self.client(&context).await?;
        let params: Vec<Text> = [Text::of(id), Text::of(token)]
            .into_iter()
            .chain(extra)
            .collect();
        let refs: Vec<&(dyn ToSql + Sync)> =
            params.iter().map(|p| p as &(dyn ToSql + Sync)).collect();
        let changed = if self.definition.tenant_scoped {
            let tx = self.begin_rls_tx(&mut client, &context).await?;
            let statement = tx
                .prepare_cached(sql)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            match tx.execute(&statement, &refs).await {
                Err(err) if key_held(&err) => {
                    drop(tx);
                    let tx2 = self.begin_rls_tx(&mut client, &context).await?;
                    let stmt2 = tx2
                        .prepare_cached(sql)
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    let changed = tx2
                        .execute(&stmt2, &refs)
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    tx2.commit()
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    changed
                }
                Ok(changed) => {
                    tx.commit()
                        .await
                        .map_err(|err| QueueError::failed(&context, &err))?;
                    changed
                }
                Err(err) => return Err(QueueError::failed(&context, &err)),
            }
        } else {
            let statement = client
                .prepare_cached(sql)
                .await
                .map_err(|err| QueueError::failed(&context, &err))?;
            match client.execute(&statement, &refs).await {
                Err(err) if key_held(&err) => client.execute(&statement, &refs).await,
                result => result,
            }
            .map_err(|err| QueueError::failed(&context, &err))?
        };
        if changed == 0 {
            return Err(QueueError::ClaimLost(format!("{context}: {CLAIM_LOST}")));
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const DESCRIPTOR: &str = r#"{
        "name": "Ping",
        "table": "ping_queue",
        "retries": 5,
        "backoffSeconds": 30,
        "maxBackoffSeconds": 3600,
        "leaseSeconds": 60,
        "retainSeconds": 604800,
        "fields": [
            { "name": "sentAt", "column": "sent_at" },
            { "name": "priority", "column": "priority", "default": "low" },
            { "name": "shipTo", "column": "ship_to", "json": true, "shape": "object" },
            { "name": "tags", "column": "tags", "list": true },
            { "name": "dropAt", "column": "drop_at", "point": true },
            { "name": "wait", "column": "wait", "interval": true }
        ],
        "statements": {
            "insert": "INSERT INTO ping_queue",
            "expire": "UPDATE ping_queue ...",
            "claim": "WITH due AS (...) UPDATE ...",
            "complete": "UPDATE ... complete",
            "fail": "UPDATE ... fail",
            "extend": "UPDATE ... extend",
            "release": "UPDATE ... release",
            "prune": "DELETE ... prune"
        }
    }"#;

    #[test]
    fn a_descriptor_reads_in_typescripts_member_names() {
        let def = QueueDefinition::parse(DESCRIPTOR).unwrap();
        assert_eq!(def.name, "Ping");
        assert_eq!(def.table, "ping_queue");
        assert_eq!(
            (def.retries, def.backoff(), def.lease()),
            (5, Duration::from_secs(30), Duration::from_secs(60))
        );
        assert_eq!(
            (def.max_backoff(), def.retain()),
            (Duration::from_secs(3600), Duration::from_secs(604800))
        );
        assert_eq!(
            def.fields,
            [
                QueueField {
                    name: "sentAt".into(),
                    column: "sent_at".into(),
                    json: false,
                    shape: None,
                    list: false,
                    default: None,
                    point: false,
                    interval: false,
                    uuid: false,
                    timestamp: false,
                    boolean: false,
                },
                QueueField {
                    name: "priority".into(),
                    column: "priority".into(),
                    json: false,
                    shape: None,
                    list: false,
                    default: Some("low".into()),
                    point: false,
                    interval: false,
                    uuid: false,
                    timestamp: false,
                    boolean: false,
                },
                QueueField {
                    name: "shipTo".into(),
                    column: "ship_to".into(),
                    json: true,
                    shape: Some("object".into()),
                    list: false,
                    default: None,
                    point: false,
                    interval: false,
                    uuid: false,
                    timestamp: false,
                    boolean: false,
                },
                QueueField {
                    name: "tags".into(),
                    column: "tags".into(),
                    json: false,
                    shape: None,
                    list: true,
                    default: None,
                    point: false,
                    interval: false,
                    uuid: false,
                    timestamp: false,
                    boolean: false,
                },
                QueueField {
                    name: "dropAt".into(),
                    column: "drop_at".into(),
                    json: false,
                    shape: None,
                    list: false,
                    default: None,
                    point: true,
                    interval: false,
                    uuid: false,
                    timestamp: false,
                    boolean: false,
                },
                QueueField {
                    name: "wait".into(),
                    column: "wait".into(),
                    json: false,
                    shape: None,
                    list: false,
                    default: None,
                    point: false,
                    interval: true,
                    uuid: false,
                    timestamp: false,
                    boolean: false,
                },
            ]
        );
        assert_eq!(def.statements.insert, "INSERT INTO ping_queue");
    }

    #[test]
    fn a_descriptor_a_queue_cannot_run_is_refused() {
        let edit = |from: &str, to: &str| {
            QueueDefinition::parse(&DESCRIPTOR.replace(from, to)).unwrap_err()
        };
        assert_eq!(
            edit(r#""leaseSeconds": 60"#, r#""leaseSeconds": 0"#).to_string(),
            "the descriptor of queue Ping: its lease is 0 s; it is positive"
        );
        assert_eq!(
            edit(r#""release": "UPDATE ... release""#, r#""release": " ""#).to_string(),
            "the descriptor of queue Ping: its release statement is empty"
        );
        assert_eq!(
            edit(r#""prune": "DELETE ... prune""#, r#""prune": """#).to_string(),
            "the descriptor of queue Ping: its prune statement is empty"
        );
        assert_eq!(
            edit(r#""maxBackoffSeconds": 3600"#, r#""maxBackoffSeconds": 29"#).to_string(),
            "the descriptor of queue Ping: its maximum backoff, 29 s, is under its backoff, 30 s"
        );
        assert_eq!(
            edit(r#""column": "sent_at""#, r#""column": """#).to_string(),
            "the descriptor of queue Ping: field 0 lacks its name or its column"
        );
        assert!(matches!(
            edit(r#""retries": 5"#, r#""retries": -1"#),
            QueueError::Definition(_)
        ));
        let missing = edit(r#""table": "ping_queue","#, "");
        assert!(
            missing
                .to_string()
                .starts_with("a queue descriptor: missing field `table`"),
            "{missing}"
        );
        assert!(!missing.is_claim_lost());
        assert!(QueueError::ClaimLost(CLAIM_LOST.into()).is_claim_lost());
    }

    #[test]
    fn a_member_is_unset_when_absent_null_or_an_empty_enum_with_a_default() {
        let def = QueueDefinition::parse(DESCRIPTOR).unwrap();
        let (plain, with_default) = (&def.fields[0], &def.fields[1]);
        assert!(unset(None, plain, false));
        assert!(unset(Some(&Value::Null), plain, false));
        assert!(!unset(Some(&Value::from("")), plain, false));
        assert!(unset(Some(&Value::from("")), with_default, false));
        assert!(!unset(Some(&Value::from("high")), with_default, false));
        assert!(!unset(Some(&Value::from(false)), plain, false));
        // Default<T, "now"> treats absent, null, and empty string as unset (#667).
        assert!(unset(None, plain, true));
        assert!(unset(Some(&Value::Null), plain, true));
        assert!(unset(Some(&Value::from("")), plain, true));
        assert!(!unset(
            Some(&Value::from("2026-01-02T03:04:05Z")),
            plain,
            true
        ));
        let stamped = DESCRIPTOR.replace(
            r#"{ "name": "sentAt", "column": "sent_at" }"#,
            r#"{ "name": "sentAt", "column": "sent_at", "timestamp": true, "defaultNow": true }"#,
        );
        let parsed = QueueDefinition::parse(&stamped).unwrap();
        assert!(parsed.field_defaults_to_now("sentAt"));
        assert!(!parsed.field_defaults_to_now("priority"));

        let numeric_and_vec = DESCRIPTOR.replace(
            r#"{ "name": "sentAt", "column": "sent_at" }"#,
            r#"{ "name": "rate", "column": "rate", "numeric": true }, { "name": "embedding", "column": "embedding", "vector": true, "dimensions": 3 }"#,
        );
        let parsed = QueueDefinition::parse(&numeric_and_vec).unwrap();
        assert!(parsed.field_is_numeric("rate"));
        assert!(!parsed.field_is_numeric("embedding"));
        assert!(parsed.field_is_vector("embedding"));
        assert_eq!(parsed.field_vector_dimensions("embedding"), Some(3));
        assert!(!parsed.field_is_vector("rate"));
    }

    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    #[test]
    fn an_enqueue_ends_with_the_conflict_a_keyed_queue_carries() {
        let mut def = QueueDefinition::parse(DESCRIPTOR).unwrap();
        assert_eq!(def.statements.conflict, "");
        assert_eq!(conflict_of(&def.statements), "");
        def.statements.conflict =
            "ON CONFLICT (sent_at) WHERE state = 'ready' DO NOTHING".to_string();
        assert_eq!(
            conflict_of(&def.statements),
            " ON CONFLICT (sent_at) WHERE state = 'ready' DO NOTHING"
        );
        let keyed = DESCRIPTOR.replace(
            r#""insert": "INSERT INTO ping_queue","#,
            r#""insert": "INSERT INTO ping_queue", "conflict": "ON CONFLICT (sent_at) WHERE state = 'ready' DO NOTHING","#,
        );
        assert_eq!(
            QueueDefinition::parse(&keyed).unwrap().statements.conflict,
            "ON CONFLICT (sent_at) WHERE state = 'ready' DO NOTHING"
        );
    }
}
