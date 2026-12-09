//! The MCP Events extension's durable event set (SEP-3415, #1106): an
//! [`EventSet`] over the API database's `@mcpEvents("log")` table, and its
//! `@mcpEvents("subscriptions")` table for webhook subscriptions, on
//! Postgres through the `postgres` feature's pool and on a SQLite file
//! through the `sqlite` feature's.
//!
//! It keeps the in-memory store's rules. Each occurrence takes the next
//! `seq`, one writer at a time, so a cursor never passes an occurrence that
//! commits later. A poll or a stream reads the occurrences of one event
//! past its cursor that the caller may see: those whose subject table is
//! empty, and those the store's [`EventSubjectAuthorizer`] admits for their
//! subject row. A cursor older than the log's first retained occurrence
//! reads `truncated`. The log keeps each event's occurrences for its
//! retention, and at most [`SqlEventSet::with_max_retained`] of them, but
//! always its newest, which holds the next `seq`.
//!
//! `events/stream` answers the occurrences past its cursor; when there are
//! none it waits for the next one for up to its wait
//! ([`SqlEventSet::with_stream_wait`]) before it answers. A publish wakes
//! the waiting streams of its own process at once; on Postgres it also
//! sends a notice on `superschematic_changes`, the channel the
//! `@subscribable` change notices take, `{"table": <log>, "key": <seq>,
//! "seq": <seq>}`, so a [`crate::subscribe::SubscriptionHub`] that listens
//! to it ([`SqlEventSet::with_hub`]) wakes the streams of every replica. On
//! SQLite a commit to the file wakes them. A stream checks the log again
//! at the fallback interval besides, for a notice that was lost.

#![cfg_attr(not(any(feature = "postgres", feature = "sqlite")), allow(dead_code))]

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde_json::{json, Map, Value};

use super::events::{
    default_event_filter_match, parse_event_cursor, validate_webhook_callback_url, EventAuthorizer,
    EventClock, EventDefinition, EventError, EventFilterMatcher, EventOccurrence, EventPollRequest,
    EventPollResult, EventSet, EventStreamRequest, EventStreamResult, EventSubscribeRequest,
    EventSubscribeResult, EventUnsubscribeResult, DEFAULT_EVENT_WEBHOOK_MAX_TTL_SECONDS,
    EVENT_DELIVERY_POLL, EVENT_DELIVERY_PUSH, EVENT_DELIVERY_WEBHOOK,
};
use super::json::canonical_object;
use super::tasks::{rfc3339_ms, system_now_ms};
use super::tasks_sql::Dialect;
use crate::orm::{FieldCell, FieldKeys};

const INTERNAL_ERROR: i64 = -32603;

/// The Postgres channel a publish sends its notice on: the one the
/// `@subscribable` change notices take.
pub const MCP_EVENTS_NOTICE_CHANNEL: &str = "superschematic_changes";

/// How long an occurrence stays in the log when its event names no
/// retention: 24 hours.
pub const DEFAULT_EVENT_RETENTION_SECONDS: u64 = 86_400;

/// How long `events/stream` waits for an occurrence when none is past its
/// cursor, unless [`SqlEventSet::with_stream_wait`] says otherwise.
pub const DEFAULT_EVENT_STREAM_WAIT: Duration = Duration::from_secs(25);

/// How often a waiting stream reads the log again with no notice.
pub const DEFAULT_EVENT_STREAM_FALLBACK: Duration = Duration::from_secs(5);

/// How many occurrences one read of the log takes.
const PAGE: i64 = 500;

/// The column names of an `@mcpEvents("log")` table.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpEventLogColumns {
    pub id: &'static str,
    pub seq: &'static str,
    pub event_id: &'static str,
    pub name: &'static str,
    pub subject_table: &'static str,
    pub subject_key: &'static str,
    pub payload_json: &'static str,
    pub created_at: &'static str,
}

/// An `@mcpEvents("log")` table: its SQL name and its columns'.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpEventLogTable {
    pub table: &'static str,
    pub columns: McpEventLogColumns,
}

impl McpEventLogTable {
    /// The table of a class named `McpEventLog`, with the loader's columns.
    pub const DEFAULT: McpEventLogTable = McpEventLogTable {
        table: "mcp_event_log",
        columns: McpEventLogColumns {
            id: "id",
            seq: "seq",
            event_id: "event_id",
            name: "name",
            subject_table: "subject_table",
            subject_key: "subject_key",
            payload_json: "payload_json",
            created_at: "created_at",
        },
    };
}

/// The column names of an `@mcpEvents("subscriptions")` table.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpEventSubscriptionColumns {
    pub id: &'static str,
    pub caller_subject: &'static str,
    pub event_name: &'static str,
    pub filter_json: &'static str,
    pub callback_url: &'static str,
    pub secret: &'static str,
    pub expires_at: &'static str,
    pub last_seq: &'static str,
    pub created_at: &'static str,
    pub updated_at: &'static str,
}

/// An `@mcpEvents("subscriptions")` table: its class, which its sealed
/// secret is bound to, its SQL name and its columns'.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpEventSubscriptionTable {
    pub type_name: &'static str,
    pub table: &'static str,
    pub columns: McpEventSubscriptionColumns,
}

impl McpEventSubscriptionTable {
    /// The table of a class named `McpEventSubscription`.
    pub const DEFAULT: McpEventSubscriptionTable = McpEventSubscriptionTable {
        type_name: "McpEventSubscription",
        table: "mcp_event_subscription",
        columns: McpEventSubscriptionColumns {
            id: "id",
            caller_subject: "caller_subject",
            event_name: "event_name",
            filter_json: "filter_json",
            callback_url: "callback_url",
            secret: "secret",
            expires_at: "expires_at",
            last_seq: "last_seq",
            created_at: "created_at",
            updated_at: "updated_at",
        },
    };
}

/// An occurrence to append to the log.
#[derive(Clone, Debug, PartialEq)]
pub struct EventPublish {
    /// The event's name.
    pub name: String,
    /// Its payload.
    pub data: Value,
    /// Its id, a UUID: a fresh one when `None`.
    pub event_id: Option<String>,
    /// When it occurred, in Unix milliseconds: the store's clock when
    /// `None`.
    pub timestamp_ms: Option<u64>,
    /// The table of the row it is about, empty for an occurrence every
    /// caller that sees the event sees.
    pub subject_table: String,
    /// That row's key, as text.
    pub subject_key: String,
}

impl EventPublish {
    /// An occurrence of `name` with `data` that every caller sees.
    pub fn new(name: impl Into<String>, data: Value) -> Self {
        Self {
            name: name.into(),
            data,
            event_id: None,
            timestamp_ms: None,
            subject_table: String::new(),
            subject_key: String::new(),
        }
    }

    /// The occurrence about the row `key` of `table`.
    #[must_use]
    pub fn about(mut self, table: impl Into<String>, key: impl Into<String>) -> Self {
        self.subject_table = table.into();
        self.subject_key = key.into();
        self
    }
}

/// Whether a caller may see an occurrence about a row: the per-caller
/// check of the log's `subjectTable` and `subjectKey`.
#[async_trait]
pub trait EventSubjectAuthorizer: Send + Sync {
    /// Whether `caller` may see an occurrence about the row `subject_key`
    /// of `subject_table`.
    async fn allows(&self, caller: &str, subject_table: &str, subject_key: &str) -> bool;
}

/// An occurrence as the log holds it.
#[derive(Clone, Debug)]
struct LogRow {
    seq: u64,
    event_id: String,
    name: String,
    subject_table: String,
    subject_key: String,
    payload: Option<String>,
    created_at_ms: u64,
}

impl LogRow {
    fn occurrence(&self) -> EventOccurrence {
        EventOccurrence {
            event_id: self.event_id.clone(),
            name: self.name.clone(),
            timestamp: rfc3339_ms(self.created_at_ms),
            data: self
                .payload
                .as_deref()
                .and_then(|text| serde_json::from_str(text).ok())
                .unwrap_or(Value::Null),
            cursor: self.seq.to_string(),
            truncated: false,
        }
    }
}

/// One read of the log: its newest and oldest `seq`, and a page of an
/// event's occurrences past a cursor.
struct Page {
    watermark: u64,
    min_seq: u64,
    rows: Vec<LogRow>,
}

/// An error and its sources, as one line: a Postgres error's own text is
/// only "db error", and its source says what the database refused.
#[cfg(feature = "postgres")]
fn chain(err: &(dyn std::error::Error + 'static)) -> String {
    let mut text = err.to_string();
    let mut source = err.source();
    while let Some(next) = source {
        text.push_str(": ");
        text.push_str(&next.to_string());
        source = next.source();
    }
    text
}

fn internal(operation: &str, err: impl std::fmt::Display) -> EventError {
    tracing::error!(operation, error = %err, "mcp events store failed");
    EventError {
        code: INTERNAL_ERROR,
        message: format!("mcp events: {operation} failed"),
        data: None,
    }
}

fn quote(identifier: &str) -> String {
    format!("\"{}\"", identifier.replace('"', "\"\""))
}

fn seq_of(value: i64) -> u64 {
    u64::try_from(value).unwrap_or(0)
}

fn seq_param(value: u64) -> i64 {
    i64::try_from(value).unwrap_or(i64::MAX)
}

/// The statements of an event set, with the dialect's placeholders.
struct Statements {
    /// The log's newest and oldest `seq`, 0 for an empty log.
    bounds: String,
    /// A page of an event's occurrences past a `seq`: name, seq, limit.
    page: String,
    /// Appends an occurrence: seq, event id, name, subject table, subject
    /// key, payload, created at.
    insert: String,
    /// Deletes an event's occurrences older than a time, but the newest:
    /// name, time, the newest seq.
    trim_age: String,
    /// Deletes the occurrences past the most the log keeps: the first seq
    /// it keeps.
    trim_count: String,
    /// Inserts a webhook subscription: id, caller, event name, filter,
    /// callback URL, secret, expires at, last seq, created at, updated
    /// at.
    subscribe: Option<String>,
    /// Deletes a caller's subscription: id, caller.
    unsubscribe: Option<String>,
    /// The key one publish holds while it takes the next `seq`.
    #[cfg_attr(not(feature = "postgres"), allow(dead_code))]
    lock: String,
}

impl Statements {
    fn new(
        log: &McpEventLogTable,
        subscriptions: Option<&McpEventSubscriptionTable>,
        postgres: bool,
    ) -> Self {
        let d = Dialect { postgres };
        let q = |name: &str| quote(name);
        let t = q(log.table);
        let c = &log.columns;
        let (uuid, json, time) = (d.write_uuid(), d.write_json(), d.write_time());
        let subscribe = subscriptions.map(|s| {
            let sc = &s.columns;
            d.bind(format!(
                "INSERT INTO {} ({}, {}, {}, {}, {}, {}, {}, {}, {}, {}) \
                 VALUES ({uuid}, ?, ?, {json}, ?, ?, {time}, ?, {time}, {time})",
                q(s.table),
                q(sc.id),
                q(sc.caller_subject),
                q(sc.event_name),
                q(sc.filter_json),
                q(sc.callback_url),
                q(sc.secret),
                q(sc.expires_at),
                q(sc.last_seq),
                q(sc.created_at),
                q(sc.updated_at),
            ))
        });
        let unsubscribe = subscriptions.map(|s| {
            let sc = &s.columns;
            d.bind(format!(
                "DELETE FROM {} WHERE {} = {uuid} AND {} = ?",
                q(s.table),
                q(sc.id),
                q(sc.caller_subject),
            ))
        });
        Self {
            bounds: format!(
                "SELECT COALESCE(MAX({seq}), 0), COALESCE(MIN({seq}), 0) FROM {t}",
                seq = q(c.seq)
            ),
            page: d.bind(format!(
                "SELECT {}, {}, {}, {}, {}, {}, {} FROM {t} WHERE {} = ? AND {} > ? ORDER BY {} LIMIT ?",
                q(c.seq),
                d.read_uuid(&q(c.event_id)),
                q(c.name),
                q(c.subject_table),
                q(c.subject_key),
                d.read_json(&q(c.payload_json)),
                d.read_time(&q(c.created_at)),
                q(c.name),
                q(c.seq),
                q(c.seq),
            )),
            insert: d.bind(format!(
                "INSERT INTO {t} ({}, {}, {}, {}, {}, {}, {}) VALUES (?, {uuid}, ?, ?, ?, {json}, {time})",
                q(c.seq),
                q(c.event_id),
                q(c.name),
                q(c.subject_table),
                q(c.subject_key),
                q(c.payload_json),
                q(c.created_at),
            )),
            trim_age: d.bind(format!(
                "DELETE FROM {t} WHERE {} = ? AND {} < {time} AND {} < ?",
                q(c.name),
                q(c.created_at),
                q(c.seq),
            )),
            trim_count: d.bind(format!("DELETE FROM {t} WHERE {} < ?", q(c.seq))),
            subscribe,
            unsubscribe,
            lock: format!("superschematic.mcp_events.{}", log.table),
        }
    }
}

#[derive(Clone)]
enum Db {
    #[cfg(feature = "postgres")]
    Postgres(crate::postgres::Pool),
    #[cfg(feature = "sqlite")]
    Sqlite(Arc<crate::orm::sqlite::Database>),
}

/// The durable [`EventSet`] over an `@mcpEvents("log")` table, and an
/// `@mcpEvents("subscriptions")` table for `events/subscribe`, on Postgres
/// or on a SQLite file.
#[derive(Clone)]
pub struct SqlEventSet {
    db: Db,
    sql: Arc<Statements>,
    log: McpEventLogTable,
    subscriptions: Option<McpEventSubscriptionTable>,
    order: Vec<String>,
    defs: Arc<HashMap<String, EventDefinition>>,
    retention: Arc<HashMap<String, u64>>,
    max_retained: Option<u64>,
    webhook_max_ttl_seconds: u64,
    allow_insecure_localhost: bool,
    clock: EventClock,
    authorize: EventAuthorizer,
    match_filter: EventFilterMatcher,
    subjects: Option<Arc<dyn EventSubjectAuthorizer>>,
    keys: Option<Arc<dyn FieldKeys>>,
    local: Arc<tokio::sync::Notify>,
    stream_wait: Duration,
    fallback: Duration,
    #[cfg(feature = "server")]
    hub_guard: Option<Arc<crate::subscribe::SubscriptionGuard>>,
}

impl std::fmt::Debug for SqlEventSet {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SqlEventSet")
            .field("log", &self.log.table)
            .field("events", &self.order)
            .finish_non_exhaustive()
    }
}

impl SqlEventSet {
    /// The event set of `definitions` on Postgres, over the pool of the
    /// API's database, in the log table `log` names.
    #[cfg(feature = "postgres")]
    pub fn postgres(
        pool: crate::postgres::Pool,
        log: &McpEventLogTable,
        definitions: Vec<EventDefinition>,
    ) -> Self {
        Self::of(Db::Postgres(pool), log, definitions)
    }

    /// The event set of `definitions` on the API's SQLite file (D116), in
    /// the log table `log` names.
    #[cfg(feature = "sqlite")]
    pub fn sqlite(
        db: Arc<crate::orm::sqlite::Database>,
        log: &McpEventLogTable,
        definitions: Vec<EventDefinition>,
    ) -> Self {
        Self::of(Db::Sqlite(db), log, definitions)
    }

    fn of(db: Db, log: &McpEventLogTable, definitions: Vec<EventDefinition>) -> Self {
        let mut order = Vec::with_capacity(definitions.len());
        let mut defs = HashMap::with_capacity(definitions.len());
        let retention = definitions
            .iter()
            .filter_map(|def| Some((def.name.clone(), def.retention_seconds.filter(|s| *s > 0)?)))
            .collect();
        for def in definitions {
            order.push(def.name.clone());
            defs.insert(def.name.clone(), def);
        }
        let postgres = db.postgres();
        Self {
            db,
            sql: Arc::new(Statements::new(log, None, postgres)),
            log: *log,
            subscriptions: None,
            order,
            defs: Arc::new(defs),
            retention: Arc::new(retention),
            max_retained: None,
            webhook_max_ttl_seconds: DEFAULT_EVENT_WEBHOOK_MAX_TTL_SECONDS,
            allow_insecure_localhost: false,
            clock: Arc::new(system_now_ms),
            authorize: Arc::new(|_, _| true),
            match_filter: Arc::new(default_event_filter_match),
            subjects: None,
            keys: None,
            local: Arc::new(tokio::sync::Notify::new()),
            stream_wait: DEFAULT_EVENT_STREAM_WAIT,
            fallback: DEFAULT_EVENT_STREAM_FALLBACK,
            #[cfg(feature = "server")]
            hub_guard: None,
        }
    }

    /// The set that keeps `events/subscribe`'s webhook subscriptions in
    /// `table`, each secret sealed once with `keys`, the database's field
    /// keys, as the ORM seals the column's `Encrypted<string>` (D85): the
    /// same cell and envelope, so the ORM opens what the set writes.
    #[must_use]
    pub fn with_subscriptions(
        mut self,
        table: &McpEventSubscriptionTable,
        keys: Arc<dyn FieldKeys>,
    ) -> Self {
        let postgres = self.db.postgres();
        self.sql = Arc::new(Statements::new(&self.log, Some(table), postgres));
        self.subscriptions = Some(*table);
        self.keys = Some(keys);
        self
    }

    /// The set with how long each event's occurrences stay in the log, in
    /// seconds, by its name, in place of its definition's: its
    /// definition's `retention_seconds`, or
    /// [`DEFAULT_EVENT_RETENTION_SECONDS`], for one it does not name.
    #[must_use]
    pub fn with_retention<'a>(mut self, seconds: impl IntoIterator<Item = (&'a str, u64)>) -> Self {
        let mut retention = (*self.retention).clone();
        for (name, s) in seconds {
            if s > 0 {
                retention.insert(name.to_owned(), s);
            }
        }
        self.retention = Arc::new(retention);
        self
    }

    /// The set that keeps at most `max_retained` occurrences in the log.
    #[must_use]
    pub fn with_max_retained(mut self, max_retained: usize) -> Self {
        if max_retained > 0 {
            self.max_retained = Some(u64::try_from(max_retained).unwrap_or(u64::MAX));
        }
        self
    }

    /// The set with the longest TTL a webhook subscription takes.
    #[must_use]
    pub fn with_webhook_max_ttl_seconds(mut self, seconds: u64) -> Self {
        if seconds > 0 {
            self.webhook_max_ttl_seconds = seconds;
        }
        self
    }

    /// The set that takes an `http://` callback on localhost.
    #[must_use]
    pub fn with_allow_insecure_localhost(mut self, allow: bool) -> Self {
        self.allow_insecure_localhost = allow;
        self
    }

    /// The set with the clock its times are read from.
    #[must_use]
    pub fn with_clock(mut self, clock: EventClock) -> Self {
        self.clock = clock;
        self
    }

    /// The set with which events a caller is offered.
    #[must_use]
    pub fn with_authorizer(mut self, authorize: EventAuthorizer) -> Self {
        self.authorize = authorize;
        self
    }

    /// The set with how a poll's or a stream's arguments match an
    /// occurrence's payload.
    #[must_use]
    pub fn with_filter_matcher(mut self, matcher: EventFilterMatcher) -> Self {
        self.match_filter = matcher;
        self
    }

    /// The set with which occurrences about a row a caller may see.
    /// Without one, a caller sees only the occurrences that name no
    /// subject table.
    #[must_use]
    pub fn with_subject_authorizer(mut self, subjects: Arc<dyn EventSubjectAuthorizer>) -> Self {
        self.subjects = Some(subjects);
        self
    }

    /// The set whose `events/stream` waits up to `wait` for an occurrence,
    /// reading the log again every `fallback` with no notice. A zero wait
    /// answers at once, as the in-memory store does.
    #[must_use]
    pub fn with_stream_wait(mut self, wait: Duration, fallback: Duration) -> Self {
        self.stream_wait = wait;
        if !fallback.is_zero() {
            self.fallback = fallback;
        }
        self
    }

    /// The set whose waiting streams wake on the notices `hub` hears for
    /// the log: from a Postgres listener on [`MCP_EVENTS_NOTICE_CHANNEL`],
    /// which the publishes of every replica send.
    #[cfg(feature = "server")]
    #[must_use]
    pub fn with_hub(mut self, hub: &crate::subscribe::SubscriptionHub) -> Self {
        let local = Arc::clone(&self.local);
        let table = self.log.table;
        let guard = hub.subscribe(Arc::new(move |notice| {
            if notice.is_none_or(|n| n.table == table) {
                local.notify_waiters();
            }
        }));
        self.hub_guard = Some(Arc::new(guard));
        self
    }

    fn now(&self) -> u64 {
        (self.clock)()
    }

    fn require_event(
        &self,
        caller: &str,
        name: &str,
        mode: &str,
    ) -> Result<&EventDefinition, EventError> {
        let unknown = || EventError::invalid_params(format!("Unknown event: {name:?}"));
        let def = self.defs.get(name).ok_or_else(unknown)?;
        if !(self.authorize)(caller, def) {
            return Err(unknown());
        }
        if !def.delivery_modes.iter().any(|m| m == mode) {
            return Err(EventError::invalid_params(format!(
                "Event {name:?} does not support delivery mode {mode:?}"
            )));
        }
        Ok(def)
    }

    async fn sees(&self, caller: &str, row: &LogRow) -> bool {
        if row.subject_table.is_empty() {
            return true;
        }
        match &self.subjects {
            Some(subjects) => {
                subjects
                    .allows(caller, &row.subject_table, &row.subject_key)
                    .await
            }
            None => false,
        }
    }

    /// Appends an occurrence to the log and wakes the streams waiting for
    /// it: its occurrence, whose cursor is its `seq`.
    pub async fn publish(&self, event: EventPublish) -> Result<EventOccurrence, EventError> {
        let event_id = match event.event_id {
            Some(id) => {
                if self.db.postgres() && uuid::Uuid::parse_str(&id).is_err() {
                    return Err(EventError::invalid_params(format!(
                        "Event id {id:?} is no UUID"
                    )));
                }
                id
            }
            None => uuid::Uuid::new_v4().to_string(),
        };
        let now = self.now();
        let created_at_ms = event.timestamp_ms.unwrap_or(now);
        let retention_ms = self
            .retention
            .get(&event.name)
            .copied()
            .unwrap_or(DEFAULT_EVENT_RETENTION_SECONDS)
            .saturating_mul(1000);
        let row = LogRow {
            seq: 0,
            event_id,
            name: event.name,
            subject_table: event.subject_table,
            subject_key: event.subject_key,
            payload: Some(event.data.to_string()),
            created_at_ms,
        };
        let append = Append {
            cutoff_ms: now.saturating_sub(retention_ms),
            max_retained: self.max_retained,
            notice_table: self.log.table,
        };
        let seq = match &self.db {
            #[cfg(feature = "postgres")]
            Db::Postgres(pool) => pg::append(pool, &self.sql, &row, &append).await?,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(db) => lite::append(db, &self.sql, row.clone(), append).await?,
        };
        self.local.notify_waiters();
        Ok(LogRow { seq, ..row }.occurrence())
    }

    async fn read(&self, name: &str, after: u64) -> Result<Page, EventError> {
        match &self.db {
            #[cfg(feature = "postgres")]
            Db::Postgres(pool) => pg::read(pool, &self.sql, name, after).await,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(db) => lite::read(db, &self.sql, name, after).await,
        }
    }

    /// The occurrences of `name` past `after` the caller sees and the
    /// arguments match, up to `limit`, and the last `seq` it read.
    async fn collect(
        &self,
        caller: &str,
        name: &str,
        arguments: &Map<String, Value>,
        mut after: u64,
        limit: usize,
    ) -> Result<(Page, Vec<EventOccurrence>), EventError> {
        let mut first: Option<Page> = None;
        let mut matched = Vec::new();
        loop {
            let page = self.read(name, after).await?;
            let full = i64::try_from(page.rows.len()).unwrap_or(i64::MAX) >= PAGE;
            for row in &page.rows {
                after = row.seq;
                if !self.sees(caller, row).await {
                    continue;
                }
                let occurrence = row.occurrence();
                if !(self.match_filter)(arguments, &occurrence.data) {
                    continue;
                }
                matched.push(occurrence);
                if matched.len() >= limit {
                    break;
                }
            }
            let head = first.get_or_insert(Page {
                watermark: page.watermark,
                min_seq: page.min_seq,
                rows: Vec::new(),
            });
            head.watermark = head.watermark.max(after);
            if !full || matched.len() >= limit {
                break;
            }
        }
        Ok((
            first.unwrap_or(Page {
                watermark: after,
                min_seq: 0,
                rows: Vec::new(),
            }),
            matched,
        ))
    }

    /// What a stream waits on besides its own process's publishes: the
    /// count of the SQLite file's commits it has seen.
    fn commits_seen(&self) -> Option<u64> {
        match &self.db {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(db) => Some(db.wake().seen()),
            #[cfg(feature = "postgres")]
            Db::Postgres(_) => None,
        }
    }

    /// Waits until `local` is notified, a commit to the SQLite file after
    /// `seen`, the fallback interval or `deadline`, whichever comes first.
    async fn wait(
        &self,
        deadline: tokio::time::Instant,
        mut local: std::pin::Pin<&mut tokio::sync::futures::Notified<'_>>,
        seen: Option<u64>,
    ) {
        use std::future::Future as _;
        let left = deadline.saturating_duration_since(tokio::time::Instant::now());
        let nap = left.min(self.fallback);
        let woken = async {
            #[cfg(feature = "sqlite")]
            if let (Db::Sqlite(db), Some(seen)) = (&self.db, seen) {
                db.wake().woken(seen).await;
                return;
            }
            let _ = seen;
            std::future::pending::<()>().await;
        };
        let mut woken = std::pin::pin!(woken);
        let either = std::future::poll_fn(|cx| {
            if local.as_mut().poll(cx).is_ready() || woken.as_mut().poll(cx).is_ready() {
                std::task::Poll::Ready(())
            } else {
                std::task::Poll::Pending
            }
        });
        let _ = tokio::time::timeout(nap, either).await;
    }
}

/// What an append does besides its insert.
struct Append {
    cutoff_ms: u64,
    max_retained: Option<u64>,
    #[cfg_attr(not(feature = "postgres"), allow(dead_code))]
    notice_table: &'static str,
}

impl Db {
    fn postgres(&self) -> bool {
        match self {
            #[cfg(feature = "postgres")]
            Db::Postgres(_) => true,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(_) => false,
        }
    }
}

#[async_trait]
impl EventSet for SqlEventSet {
    fn delivery_modes(&self) -> Vec<String> {
        let mut present = HashSet::new();
        for def in self.defs.values() {
            for mode in &def.delivery_modes {
                present.insert(mode.as_str());
            }
        }
        [
            EVENT_DELIVERY_POLL,
            EVENT_DELIVERY_PUSH,
            EVENT_DELIVERY_WEBHOOK,
        ]
        .into_iter()
        .filter(|m| present.contains(m))
        .map(str::to_owned)
        .collect()
    }

    async fn list(&self, caller: &str) -> Result<Vec<EventDefinition>, EventError> {
        Ok(self
            .order
            .iter()
            .filter_map(|name| self.defs.get(name))
            .filter(|def| (self.authorize)(caller, def))
            .cloned()
            .collect())
    }

    async fn poll(
        &self,
        caller: &str,
        req: EventPollRequest,
    ) -> Result<EventPollResult, EventError> {
        self.require_event(caller, &req.name, EVENT_DELIVERY_POLL)?;
        let Some(cursor) = req.cursor else {
            let page = self.read(&req.name, u64::MAX).await?;
            return Ok(EventPollResult {
                events: Vec::new(),
                cursor: page.watermark.to_string(),
                truncated: false,
            });
        };
        let after = parse_event_cursor(&cursor)?;
        let limit = req.limit.filter(|l| *l > 0).unwrap_or(100);
        let (page, mut matched) = self
            .collect(caller, &req.name, &req.arguments, after, limit)
            .await?;
        let truncated = page.watermark > 0 && after > 0 && after < page.min_seq.saturating_sub(1);
        if truncated {
            if let Some(first) = matched.first_mut() {
                first.truncated = true;
            }
        }
        let out_cursor = matched.last().map_or_else(
            || after.max(page.watermark).to_string(),
            |e| e.cursor.clone(),
        );
        Ok(EventPollResult {
            events: matched,
            cursor: out_cursor,
            truncated,
        })
    }

    async fn stream(
        &self,
        caller: &str,
        req: EventStreamRequest,
    ) -> Result<EventStreamResult, EventError> {
        self.require_event(caller, &req.name, EVENT_DELIVERY_PUSH)?;
        let mut after = match req.cursor {
            Some(ref cursor) => parse_event_cursor(cursor)?,
            None => self.read(&req.name, u64::MAX).await?.watermark,
        };
        let deadline = tokio::time::Instant::now() + self.stream_wait;
        loop {
            // Registered before the read, so a publish between the read and
            // the wait wakes it.
            let notified = self.local.notified();
            let mut notified = std::pin::pin!(notified);
            notified.as_mut().enable();
            let seen = self.commits_seen();
            let (page, events) = self
                .collect(caller, &req.name, &req.arguments, after, usize::MAX)
                .await?;
            after = after.max(page.watermark);
            if !events.is_empty() || tokio::time::Instant::now() >= deadline {
                return Ok(EventStreamResult {
                    events,
                    cursor: after.to_string(),
                });
            }
            self.wait(deadline, notified.as_mut(), seen).await;
        }
    }

    async fn subscribe(
        &self,
        caller: &str,
        req: EventSubscribeRequest,
    ) -> Result<EventSubscribeResult, EventError> {
        self.require_event(caller, &req.name, EVENT_DELIVERY_WEBHOOK)?;
        validate_webhook_callback_url(&req.callback_url, self.allow_insecure_localhost)?;
        if req.secret.len() < 16 {
            return Err(EventError::invalid_params(
                "Webhook signing secret must be at least 16 characters",
            ));
        }
        let ttl_sec = match req.ttl_seconds {
            None => self.webhook_max_ttl_seconds,
            Some(v) if v < 60 => {
                return Err(EventError::invalid_params(
                    "ttlSeconds must be an integer >= 60",
                ));
            }
            Some(v) => v.min(self.webhook_max_ttl_seconds),
        };
        let (Some(table), Some(keys)) = (self.subscriptions.as_ref(), self.keys.as_ref()) else {
            return Err(internal(
                "subscribe",
                "the event set keeps no webhook subscriptions",
            ));
        };
        let now = self.now();
        let expires_at_ms = now.saturating_add(ttl_sec.saturating_mul(1000));
        let id = uuid::Uuid::new_v4();
        let sub_id = id.to_string();
        let sealed = keys
            .seal(
                FieldCell {
                    table: table.type_name,
                    field: "secret",
                    row: &sub_id,
                },
                &req.secret,
            )
            .map_err(|err| internal("subscribe", err))?;
        let watermark = self.read(&req.name, u64::MAX).await?.watermark;
        let filter = (!req.arguments.is_empty()).then(|| canonical_object(&req.arguments));
        let insert = Subscription {
            id: sub_id.clone(),
            caller: caller.to_owned(),
            name: req.name,
            filter,
            callback_url: req.callback_url,
            secret: sealed,
            expires_at_ms,
            last_seq: watermark,
            now_ms: now,
        };
        match &self.db {
            #[cfg(feature = "postgres")]
            Db::Postgres(pool) => pg::subscribe(pool, &self.sql, &insert).await?,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(db) => lite::subscribe(db, &self.sql, insert).await?,
        }
        Ok(EventSubscribeResult {
            subscription_id: format!("sub_{}", id.simple()),
            expires_at: rfc3339_ms(expires_at_ms),
            cursor: watermark.to_string(),
        })
    }

    async fn unsubscribe(
        &self,
        caller: &str,
        subscription_id: &str,
    ) -> Result<EventUnsubscribeResult, EventError> {
        let Some(id) = subscription_id
            .strip_prefix("sub_")
            .and_then(|hex| uuid::Uuid::parse_str(hex).ok())
        else {
            return Ok(EventUnsubscribeResult {
                unsubscribed: false,
            });
        };
        if self.subscriptions.is_none() {
            return Ok(EventUnsubscribeResult {
                unsubscribed: false,
            });
        }
        let id = id.to_string();
        let deleted = match &self.db {
            #[cfg(feature = "postgres")]
            Db::Postgres(pool) => pg::unsubscribe(pool, &self.sql, &id, caller).await?,
            #[cfg(feature = "sqlite")]
            Db::Sqlite(db) => lite::unsubscribe(db, &self.sql, id, caller.to_owned()).await?,
        };
        Ok(EventUnsubscribeResult {
            unsubscribed: deleted,
        })
    }
}

/// A webhook subscription's row.
struct Subscription {
    id: String,
    caller: String,
    name: String,
    filter: Option<String>,
    callback_url: String,
    secret: String,
    expires_at_ms: u64,
    last_seq: u64,
    now_ms: u64,
}

#[cfg_attr(not(feature = "postgres"), allow(dead_code))]
fn notice(table: &str, seq: u64) -> String {
    json!({"table": table, "key": seq.to_string(), "seq": seq}).to_string()
}

#[cfg(feature = "postgres")]
mod pg {
    use super::chain;
    use super::{
        internal, notice, seq_of, seq_param, Append, LogRow, Page, Statements, Subscription,
        MCP_EVENTS_NOTICE_CHANNEL, PAGE,
    };
    use crate::mcp::events::EventError;
    use crate::postgres::Pool;
    use tokio_postgres::IsolationLevel;

    #[allow(clippy::cast_precision_loss)]
    fn ms(value: u64) -> f64 {
        value as f64
    }

    pub(super) async fn append(
        pool: &Pool,
        sql: &Statements,
        row: &LogRow,
        append: &Append,
    ) -> Result<u64, EventError> {
        let failed = |err: &dyn std::fmt::Display| internal("publish", err);
        let mut client = pool.get().await.map_err(|err| failed(&chain(&err)))?;
        let tx = client
            .transaction()
            .await
            .map_err(|err| failed(&chain(&err)))?;
        // One publish takes the next seq at a time, and holds it until it
        // commits, so no reader's cursor passes a seq that commits later.
        tx.execute("SELECT pg_advisory_xact_lock(hashtext($1))", &[&sql.lock])
            .await
            .map_err(|err| failed(&chain(&err)))?;
        let bounds = tx
            .query_one(sql.bounds.as_str(), &[])
            .await
            .map_err(|err| failed(&chain(&err)))?;
        let seq = seq_of(bounds.get::<_, i64>(0)) + 1;
        tx.execute(
            sql.insert.as_str(),
            &[
                &seq_param(seq),
                &row.event_id,
                &row.name,
                &row.subject_table,
                &row.subject_key,
                &row.payload,
                &ms(row.created_at_ms),
            ],
        )
        .await
        .map_err(|err| failed(&chain(&err)))?;
        tx.execute(
            sql.trim_age.as_str(),
            &[&row.name, &ms(append.cutoff_ms), &seq_param(seq)],
        )
        .await
        .map_err(|err| failed(&chain(&err)))?;
        if let Some(max) = append.max_retained {
            let keep_from = seq.saturating_sub(max) + 1;
            tx.execute(sql.trim_count.as_str(), &[&seq_param(keep_from)])
                .await
                .map_err(|err| failed(&chain(&err)))?;
        }
        tx.execute(
            "SELECT pg_notify($1, $2)",
            &[
                &MCP_EVENTS_NOTICE_CHANNEL,
                &notice(append.notice_table, seq),
            ],
        )
        .await
        .map_err(|err| failed(&chain(&err)))?;
        tx.commit().await.map_err(|err| failed(&chain(&err)))?;
        Ok(seq)
    }

    pub(super) async fn read(
        pool: &Pool,
        sql: &Statements,
        name: &str,
        after: u64,
    ) -> Result<Page, EventError> {
        let failed = |err: &dyn std::fmt::Display| internal("read", err);
        let mut client = pool.get().await.map_err(|err| failed(&chain(&err)))?;
        // The bounds and the page read one state of the log.
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|err| failed(&chain(&err)))?;
        let bounds = tx
            .query_one(sql.bounds.as_str(), &[])
            .await
            .map_err(|err| failed(&chain(&err)))?;
        let (watermark, min_seq) = (seq_of(bounds.get(0)), seq_of(bounds.get(1)));
        let mut rows = Vec::new();
        if after < watermark {
            for row in tx
                .query(sql.page.as_str(), &[&name, &seq_param(after), &PAGE])
                .await
                .map_err(|err| failed(&chain(&err)))?
            {
                rows.push(LogRow {
                    seq: seq_of(row.get(0)),
                    event_id: row.get(1),
                    name: row.get(2),
                    subject_table: row.get(3),
                    subject_key: row.get(4),
                    payload: row.get(5),
                    created_at_ms: seq_of(row.get(6)),
                });
            }
        }
        tx.commit().await.map_err(|err| failed(&chain(&err)))?;
        Ok(Page {
            watermark,
            min_seq,
            rows,
        })
    }

    pub(super) async fn subscribe(
        pool: &Pool,
        sql: &Statements,
        s: &Subscription,
    ) -> Result<(), EventError> {
        let failed = |err: &dyn std::fmt::Display| internal("subscribe", err);
        let statement = sql
            .subscribe
            .as_deref()
            .ok_or_else(|| failed(&"no table"))?;
        let client = pool.get().await.map_err(|err| failed(&chain(&err)))?;
        client
            .execute(
                statement,
                &[
                    &s.id,
                    &s.caller,
                    &s.name,
                    &s.filter,
                    &s.callback_url,
                    &s.secret,
                    &ms(s.expires_at_ms),
                    &seq_param(s.last_seq),
                    &ms(s.now_ms),
                    &ms(s.now_ms),
                ],
            )
            .await
            .map_err(|err| failed(&chain(&err)))?;
        Ok(())
    }

    pub(super) async fn unsubscribe(
        pool: &Pool,
        sql: &Statements,
        id: &str,
        caller: &str,
    ) -> Result<bool, EventError> {
        let failed = |err: &dyn std::fmt::Display| internal("unsubscribe", err);
        let statement = sql
            .unsubscribe
            .as_deref()
            .ok_or_else(|| failed(&"no table"))?;
        let client = pool.get().await.map_err(|err| failed(&chain(&err)))?;
        let deleted = client
            .execute(statement, &[&id, &caller])
            .await
            .map_err(|err| failed(&chain(&err)))?;
        Ok(deleted == 1)
    }
}

#[cfg(feature = "sqlite")]
mod lite {
    use std::sync::Arc;

    use super::{
        internal, rfc3339_ms, seq_of, seq_param, Append, LogRow, Page, Statements, Subscription,
        PAGE,
    };
    use crate::mcp::events::EventError;
    use crate::mcp::tasks_sql::time_of;
    use crate::orm::sqlite::Database;

    struct Failed(String);

    impl From<crate::orm::Error> for Failed {
        fn from(err: crate::orm::Error) -> Self {
            Self(err.to_string())
        }
    }

    impl From<rusqlite::Error> for Failed {
        fn from(err: rusqlite::Error) -> Self {
            Self(err.to_string())
        }
    }

    fn bounds(connection: &rusqlite::Connection, sql: &Statements) -> Result<(u64, u64), Failed> {
        Ok(connection.query_row(&sql.bounds, [], |row| {
            Ok((seq_of(row.get(0)?), seq_of(row.get(1)?)))
        })?)
    }

    pub(super) async fn append(
        db: &Arc<Database>,
        sql: &Arc<Statements>,
        row: LogRow,
        append: Append,
    ) -> Result<u64, EventError> {
        let sql = Arc::clone(sql);
        db.write_async(move |connection| {
            let seq = bounds(connection, &sql)?.0 + 1;
            connection.execute(
                &sql.insert,
                rusqlite::params![
                    seq_param(seq),
                    row.event_id,
                    row.name,
                    row.subject_table,
                    row.subject_key,
                    row.payload,
                    rfc3339_ms(row.created_at_ms),
                ],
            )?;
            connection.execute(
                &sql.trim_age,
                rusqlite::params![row.name, rfc3339_ms(append.cutoff_ms), seq_param(seq)],
            )?;
            if let Some(max) = append.max_retained {
                let keep_from = seq.saturating_sub(max) + 1;
                connection.execute(&sql.trim_count, [seq_param(keep_from)])?;
            }
            Ok(seq)
        })
        .await
        .map_err(|Failed(err)| internal("publish", err))
    }

    pub(super) async fn read(
        db: &Arc<Database>,
        sql: &Arc<Statements>,
        name: &str,
        after: u64,
    ) -> Result<Page, EventError> {
        let (sql, name) = (Arc::clone(sql), name.to_owned());
        db.read_async(move |connection| {
            let (watermark, min_seq) = bounds(connection, &sql)?;
            let mut rows = Vec::new();
            if after < watermark {
                let mut statement = connection.prepare(&sql.page)?;
                let mut found = statement.query(rusqlite::params![name, seq_param(after), PAGE])?;
                while let Some(row) = found.next()? {
                    rows.push(LogRow {
                        seq: seq_of(row.get(0)?),
                        event_id: row.get(1)?,
                        name: row.get(2)?,
                        subject_table: row.get(3)?,
                        subject_key: row.get(4)?,
                        payload: row.get(5)?,
                        created_at_ms: time_of(&row.get::<_, String>(6)?),
                    });
                }
            }
            Ok(Page {
                watermark,
                min_seq,
                rows,
            })
        })
        .await
        .map_err(|Failed(err)| internal("read", err))
    }

    pub(super) async fn subscribe(
        db: &Arc<Database>,
        sql: &Arc<Statements>,
        s: Subscription,
    ) -> Result<(), EventError> {
        let sql = Arc::clone(sql);
        db.write_async(move |connection| {
            let statement = sql
                .subscribe
                .as_deref()
                .ok_or_else(|| Failed("no table".to_owned()))?;
            connection.execute(
                statement,
                rusqlite::params![
                    s.id,
                    s.caller,
                    s.name,
                    s.filter,
                    s.callback_url,
                    s.secret,
                    rfc3339_ms(s.expires_at_ms),
                    seq_param(s.last_seq),
                    rfc3339_ms(s.now_ms),
                    rfc3339_ms(s.now_ms),
                ],
            )?;
            Ok(())
        })
        .await
        .map_err(|Failed(err)| internal("subscribe", err))
    }

    pub(super) async fn unsubscribe(
        db: &Arc<Database>,
        sql: &Arc<Statements>,
        id: String,
        caller: String,
    ) -> Result<bool, EventError> {
        let sql = Arc::clone(sql);
        db.write_async(move |connection| {
            let statement = sql
                .unsubscribe
                .as_deref()
                .ok_or_else(|| Failed("no table".to_owned()))?;
            Ok(connection.execute(statement, rusqlite::params![id, caller])? == 1)
        })
        .await
        .map_err(|Failed(err)| internal("unsubscribe", err))
    }
}
