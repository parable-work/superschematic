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
//!
//! An occurrence's `eventId` is kept as a UUID ([`event_row_id`]), and the
//! log holds one occurrence of an event id under each name: a publish, or
//! a bridged event ([`super::McpEventBridge`]), that runs again appends
//! nothing twice. A webhook subscription's `callerSubject` records its
//! subscriber as JSON ([`EventSubscriber`]); `events/unsubscribe` matches
//! its caller, and a row that holds the caller alone still matches.

#![cfg_attr(not(any(feature = "postgres", feature = "sqlite")), allow(dead_code))]

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde_json::{json, Map, Value};

use super::events::{
    default_event_filter_match, event_row_id, parse_event_cursor,
    validate_webhook_callback_url_with_policy, EventAuthorizer, EventClock, EventDefinition,
    EventError, EventFilterMatcher, EventOccurrence, EventPollRequest, EventPollResult, EventSet,
    EventStreamRequest, EventStreamResult, EventSubscribeRequest, EventSubscribeResult,
    EventSubscriber, EventUnsubscribeResult, DEFAULT_EVENT_WEBHOOK_MAX_TTL_SECONDS,
    EVENT_DELIVERY_POLL, EVENT_DELIVERY_PUSH, EVENT_DELIVERY_WEBHOOK,
};
use super::json::canonical_object;
use super::sql::{int, one, optional, scoped, text, transaction, Database, Dialect};
use super::tasks::{rfc3339_ms, system_now_ms};
use super::webhook_policy::WebhookPolicy;
use crate::orm::store::{Db, PoolTransaction, SqlRow, SqlValue, StoreClient};
use crate::orm::Error;
use crate::orm::{FieldCell, FieldKeys};
use crate::sql_text::quote_identifier as quote;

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

/// An `@mcpEvents("log")` table: its SQL name and its columns', and the
/// column of its tenant when the table is a tenant's (#1166).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpEventLogTable {
    pub table: &'static str,
    pub columns: McpEventLogColumns,
    /// The tenant's column of a `@tenantScoped` log: each tenant's
    /// occurrences are a log of their own, whose `seq` counts from 1.
    /// `None` for a log of the deployment.
    pub tenant: Option<&'static str>,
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
        tenant: None,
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

/// The columns an `@mcpEvents("subscriptions", { endpoints: true })` table
/// has besides, of the rows that are webhook endpoints registered over REST
/// (#821).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpWebhookEndpointColumns {
    pub endpoint: &'static str,
    pub owner: &'static str,
    pub description: &'static str,
    pub disabled_at: &'static str,
    pub disabled_reason: &'static str,
    pub previous_secret: &'static str,
    pub previous_secret_until: &'static str,
}

impl McpWebhookEndpointColumns {
    /// The columns as the loader names them.
    pub const DEFAULT: McpWebhookEndpointColumns = McpWebhookEndpointColumns {
        endpoint: "endpoint",
        owner: "owner",
        description: "description",
        disabled_at: "disabled_at",
        disabled_reason: "disabled_reason",
        previous_secret: "previous_secret",
        previous_secret_until: "previous_secret_until",
    };
}

/// An `@mcpEvents("subscriptions")` table: its class, which its sealed
/// secret is bound to, its SQL name and its columns'.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpEventSubscriptionTable {
    pub type_name: &'static str,
    pub table: &'static str,
    pub columns: McpEventSubscriptionColumns,
    /// The tenant's column of `@tenantScoped` subscriptions: a
    /// subscription belongs to the tenant it was made at, and takes that
    /// tenant's occurrences alone (#1166). `None` for the deployment's.
    pub tenant: Option<&'static str>,
    /// The columns of the webhook endpoints the table holds beside MCP
    /// clients' subscriptions (#821); `None` for one that holds none.
    pub endpoints: Option<McpWebhookEndpointColumns>,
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
        tenant: None,
        endpoints: None,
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

    /// Whether `reader`, the caller with its principal, may see it:
    /// [`EventSubjectAuthorizer::allows`] of its caller unless the
    /// authorizer reads the row as the principal.
    async fn allows_reader(
        &self,
        reader: &EventSubscriber,
        subject_table: &str,
        subject_key: &str,
    ) -> bool {
        self.allows(&reader.caller, subject_table, subject_key)
            .await
    }
}

/// An occurrence as the log holds it.
#[derive(Clone, Debug)]
pub(super) struct LogRow {
    pub(super) seq: u64,
    pub(super) event_id: String,
    pub(super) name: String,
    pub(super) subject_table: String,
    pub(super) subject_key: String,
    pub(super) payload: Option<String>,
    pub(super) created_at_ms: u64,
}

impl LogRow {
    pub(super) fn occurrence(&self) -> EventOccurrence {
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

// internal is the internal error of a store's failure, which carries
// what failed: the endpoint logs it, once, and answers "Internal error"
// (#1170); a worker logs it as its message's failure.
fn internal(operation: &str, err: impl std::fmt::Display) -> EventError {
    EventError {
        code: INTERNAL_ERROR,
        message: format!("mcp events: {operation} failed: {err}"),
        data: None,
    }
}

/// The tenant a statement on a table whose tenant column is `column` names
/// (#1166): the task's, for a tenant's table, refused when the task runs
/// as none, as a repository refuses a read or a write with no tenant;
/// none for a table of the deployment.
pub(super) fn tenant_for(
    column: Option<&str>,
    what: &str,
    operation: &str,
) -> Result<Option<String>, EventError> {
    if column.is_none() {
        return Ok(None);
    }
    super::sql::current_tenant_id().map(Some).ok_or_else(|| {
        internal(
            operation,
            format!("no tenant context: the {what} is a tenant's"),
        )
    })
}

fn seq_of(value: i64) -> u64 {
    u64::try_from(value).unwrap_or(0)
}

fn seq_param(value: u64) -> i64 {
    i64::try_from(value).unwrap_or(i64::MAX)
}

/// The statements of an event set, with the dialect's placeholders. On a
/// tenant's log or subscriptions (#1166) a statement on the table names
/// the tenant too: an insert writes it, its value the insert's last, and
/// every WHERE matches it, its value after the WHERE's others and before
/// a LIMIT's.
pub(super) struct Statements {
    /// The log's newest and oldest `seq`, 0 for an empty log.
    bounds: String,
    /// The newest seq alone, under the append lock.
    head: String,
    /// A page of an event's occurrences past a `seq`: name, seq, limit.
    page: String,
    /// The `seq` of an event id's occurrence under a name: event id, name.
    find_event: String,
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
    /// A subscription's `callerSubject`, but not a webhook endpoint's
    /// (#821), which ends through its own operations: id.
    subscriber: Option<String>,
    /// Deletes a subscription: id.
    unsubscribe: Option<String>,
    /// The live subscriptions to an event, oldest first: their id, their
    /// `callerSubject` and their filter; event name, now.
    pub(super) live: Option<String>,
    /// The key one publish holds while it takes the next `seq`, a
    /// tenant's own on a tenant's log.
    lock: String,
    /// The tenant's column of the log, when it is a tenant's.
    pub(super) log_tenant: Option<&'static str>,
    /// The tenant's column of the subscriptions, when they are a tenant's.
    pub(super) subscription_tenant: Option<&'static str>,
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
        // A tenant's column, the insert's last column and value and every
        // WHERE's last condition; on Postgres a uuid the text is cast to.
        let scoped = |column: Option<&str>| match column {
            Some(column) => (
                format!(", {}", q(column)),
                format!(", {uuid}"),
                format!(" AND {} = {uuid}", q(column)),
                // The two edge subqueries share their only parameter.
                format!(
                    " WHERE {} = {}",
                    q(column),
                    if postgres { "$1::text::uuid" } else { "?1" }
                ),
            ),
            None => Default::default(),
        };
        let (log_column, log_value, log_and, log_where) = scoped(log.tenant);
        let (sub_column, sub_value, sub_and, _) = scoped(subscriptions.and_then(|s| s.tenant));
        let subscribe = subscriptions.map(|s| {
            let sc = &s.columns;
            d.bind(format!(
                "INSERT INTO {} ({}, {}, {}, {}, {}, {}, {}, {}, {}, {}{sub_column}) \
                 VALUES ({uuid}, ?, ?, {json}, ?, ?, {time}, ?, {time}, {time}{sub_value})",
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
        let subscriber = subscriptions.map(|s| {
            let sc = &s.columns;
            let client = s
                .endpoints
                .map(|e| format!(" AND NOT {}", q(e.endpoint)))
                .unwrap_or_default();
            d.bind(format!(
                "SELECT {} FROM {} WHERE {} = {uuid}{client}{sub_and}",
                q(sc.caller_subject),
                q(s.table),
                q(sc.id),
            ))
        });
        let unsubscribe = subscriptions.map(|s| {
            let sc = &s.columns;
            d.bind(format!(
                "DELETE FROM {} WHERE {} = {uuid}{sub_and}",
                q(s.table),
                q(sc.id),
            ))
        });
        let live = subscriptions.map(|s| {
            let sc = &s.columns;
            d.bind(format!(
                "SELECT {}, {}, {} FROM {} WHERE {} = ? AND {} > {time}{sub_and} ORDER BY {}",
                d.read_uuid(&q(sc.id)),
                q(sc.caller_subject),
                d.read_json(&q(sc.filter_json)),
                q(s.table),
                q(sc.event_name),
                q(sc.expires_at),
                q(sc.created_at),
            ))
        });
        let edge = |order: &str| {
            format!(
                "COALESCE((SELECT {seq} FROM {t}{log_where} ORDER BY {seq} {order} LIMIT 1), 0)",
                seq = q(c.seq),
            )
        };
        let newest = edge("DESC");
        Self {
            bounds: format!("SELECT {newest}, {}", edge("ASC")),
            head: format!("SELECT {newest}"),
            page: d.bind(format!(
                "SELECT {}, {}, {}, {}, {}, {}, {} FROM {t} WHERE {} = ? AND {} > ?{log_and} ORDER BY {} LIMIT ?",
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
            find_event: d.bind(format!(
                "SELECT {} FROM {t} WHERE {} = {uuid} AND {} = ?{log_and}",
                q(c.seq),
                q(c.event_id),
                q(c.name),
            )),
            insert: d.bind(format!(
                "INSERT INTO {t} ({}, {}, {}, {}, {}, {}, {}{log_column}) VALUES (?, {uuid}, ?, ?, ?, {json}, {time}{log_value})",
                q(c.seq),
                q(c.event_id),
                q(c.name),
                q(c.subject_table),
                q(c.subject_key),
                q(c.payload_json),
                q(c.created_at),
            )),
            trim_age: d.bind(format!(
                "DELETE FROM {t} WHERE {} = ? AND {} < {time} AND {} < ?{log_and}",
                q(c.name),
                q(c.created_at),
                q(c.seq),
            )),
            trim_count: d.bind(format!("DELETE FROM {t} WHERE {} < ?{log_and}", q(c.seq))),
            subscribe,
            subscriber,
            unsubscribe,
            live,
            lock: format!("superschematic.mcp_events.{}", log.table),
            log_tenant: log.tenant,
            subscription_tenant: subscriptions.and_then(|s| s.tenant),
        }
    }
}

/// The durable [`EventSet`] over an `@mcpEvents("log")` table, and an
/// `@mcpEvents("subscriptions")` table for `events/subscribe`, on Postgres
/// or on a SQLite file.
#[derive(Clone)]
pub struct SqlEventSet {
    pub(super) db: Database,
    sql: Arc<Statements>,
    log: McpEventLogTable,
    subscriptions: Option<McpEventSubscriptionTable>,
    order: Vec<String>,
    defs: Arc<HashMap<String, EventDefinition>>,
    retention: Arc<HashMap<String, u64>>,
    max_retained: Option<u64>,
    webhook_max_ttl_seconds: u64,
    webhook_policy: WebhookPolicy,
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
        Self::of(Database::Postgres(pool), log, definitions)
    }

    /// The event set of `definitions` on the API's SQLite file (D116), in
    /// the log table `log` names.
    #[cfg(feature = "sqlite")]
    pub fn sqlite(
        db: Arc<crate::orm::sqlite::Database>,
        log: &McpEventLogTable,
        definitions: Vec<EventDefinition>,
    ) -> Self {
        Self::of(Database::Sqlite(db), log, definitions)
    }

    fn of(db: Database, log: &McpEventLogTable, definitions: Vec<EventDefinition>) -> Self {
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
            webhook_policy: WebhookPolicy::default(),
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
        self.webhook_policy.allow_insecure_localhost = allow;
        self
    }

    /// The set that checks a callback URL against `policy`
    /// ([`WebhookPolicy::from_env`] reads it), the default policy unless
    /// set; [`SqlEventSet::with_allow_insecure_localhost`] adds to it.
    #[must_use]
    pub fn with_webhook_policy(mut self, policy: WebhookPolicy) -> Self {
        let localhost = self.webhook_policy.allow_insecure_localhost;
        self.webhook_policy = policy;
        self.webhook_policy.allow_insecure_localhost |= localhost;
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

    /// Whether the set's database is Postgres.
    pub(super) fn on_postgres(&self) -> bool {
        self.db.postgres()
    }

    /// The set's clock, in Unix milliseconds.
    pub(super) fn now_ms(&self) -> u64 {
        self.now()
    }

    /// The set's statements.
    pub(super) fn statements(&self) -> Arc<Statements> {
        Arc::clone(&self.sql)
    }

    /// The definition of the event `name`.
    pub(super) fn definition(&self, name: &str) -> Option<&EventDefinition> {
        self.defs.get(name)
    }

    /// How a filter's arguments match an occurrence's data.
    pub(super) fn filter_matcher(&self) -> &EventFilterMatcher {
        &self.match_filter
    }

    /// Whether the set's authorizer lets `caller` see an event at all.
    pub(super) fn offers(&self, caller: &str, def: &EventDefinition) -> bool {
        (self.authorize)(caller, def)
    }

    /// The definitions, in the API's order.
    pub(super) fn definitions(&self) -> impl Iterator<Item = &EventDefinition> {
        self.order.iter().filter_map(|name| self.defs.get(name))
    }

    /// The log's table.
    pub(super) fn log_table(&self) -> &McpEventLogTable {
        &self.log
    }

    /// The policy a callback URL is checked against.
    pub(super) fn target_policy(&self) -> &WebhookPolicy {
        &self.webhook_policy
    }

    /// A connection of the set's database, whose transactions run on
    /// either dialect.
    pub(super) async fn client(&self) -> Result<StoreClient, Error> {
        self.db.client().await
    }

    /// The subscriptions' table, when the set keeps them.
    pub(super) fn subscriptions_table(&self) -> Option<&McpEventSubscriptionTable> {
        self.subscriptions.as_ref()
    }

    /// The database's field keys, which seal and open a subscription's
    /// secret.
    pub(super) fn field_keys(&self) -> Option<&Arc<dyn FieldKeys>> {
        self.keys.as_ref()
    }

    fn require_event(
        &self,
        caller: &str,
        name: &str,
        mode: &str,
    ) -> Result<&EventDefinition, EventError> {
        let unknown = || EventError::invalid_params(format!("Unknown event: {name:?}"));
        let def = self.defs.get(name).ok_or_else(unknown)?;
        if !self.offers(caller, def) {
            return Err(unknown());
        }
        if !def.delivery_modes.iter().any(|m| m == mode) {
            return Err(EventError::invalid_params(format!(
                "Event {name:?} does not support delivery mode {mode:?}"
            )));
        }
        Ok(def)
    }

    async fn sees(&self, reader: &EventSubscriber, row: &LogRow) -> bool {
        if row.subject_table.is_empty() {
            return true;
        }
        match &self.subjects {
            Some(subjects) => {
                subjects
                    .allows_reader(reader, &row.subject_table, &row.subject_key)
                    .await
            }
            None => false,
        }
    }

    /// Appends an occurrence to the log and wakes the streams waiting for
    /// it: its occurrence, whose cursor is its `seq`. Its event id is kept
    /// as [`event_row_id`] makes it, and one the log holds under its name
    /// is not appended again: the occurrence is the one there, its cursor
    /// the `seq` it was appended under.
    pub async fn publish(&self, event: EventPublish) -> Result<EventOccurrence, EventError> {
        let event_id = event_row_id(event.event_id.as_deref().unwrap_or_default());
        let now = self.now();
        let created_at_ms = event.timestamp_ms.unwrap_or(now);
        let row = LogRow {
            seq: 0,
            event_id,
            name: event.name,
            subject_table: event.subject_table,
            subject_key: event.subject_key,
            payload: Some(event.data.to_string()),
            created_at_ms,
        };
        let mut append = self.append_of(&row.name, now);
        append.generated = event.event_id.as_deref().unwrap_or_default().is_empty();
        let tenant = tenant_for(self.log.tenant, "event log", "publish")?;
        let failed = |err| internal("publish", err);
        let mut client = self.client().await.map_err(failed)?;
        let tx = transaction(&mut client, tenant.as_deref())
            .await
            .map_err(failed)?;
        let (seq, appended) = append_in(tx.db(), &self.sql, &row, &append, tenant.as_deref())
            .await
            .map_err(failed)?;
        tx.commit().await.map_err(failed)?;
        if appended {
            self.local.notify_waiters();
        }
        Ok(LogRow { seq, ..row }.occurrence())
    }

    /// What an append of an occurrence of `name` at `now` does besides its
    /// insert: the log's retention.
    pub(super) fn append_of(&self, name: &str, now: u64) -> Append {
        let retention_ms = self
            .retention
            .get(name)
            .copied()
            .unwrap_or(DEFAULT_EVENT_RETENTION_SECONDS)
            .saturating_mul(1000);
        Append {
            generated: false,
            cutoff_ms: now.saturating_sub(retention_ms),
            max_retained: self.max_retained,
            notice_table: self.log.table,
        }
    }

    /// The log's tenant for `operation`: see [`tenant_for`].
    fn log_tenant(&self, operation: &str) -> Result<Option<String>, EventError> {
        tenant_for(self.log.tenant, "event log", operation)
    }

    /// Both statements must see the same log. Keep the Postgres
    /// read-only, repeatable-read transaction and the SQLite read
    /// connection's snapshot, including when the page is empty.
    async fn read(&self, name: &str, after: u64, tenant: Option<&str>) -> Result<Page, EventError> {
        let failed = |err| internal("read", err);
        let sql = Arc::clone(&self.sql);
        let tenant = sql.log_tenant.and(tenant);
        let scope = scoped(Vec::new(), tenant);
        let name = name.to_owned();
        let page_params = move |scope: Vec<SqlValue>| {
            let mut params = vec![text(name), int(seq_param(after))];
            params.extend(scope);
            params.push(int(PAGE));
            params
        };
        let d = self.db.dialect();
        let read = move |row: &SqlRow<'_>| LogRow::read(row, d);
        match self.client().await.map_err(failed)? {
            #[cfg(feature = "postgres")]
            StoreClient::Postgres(mut client) => {
                let tx = client
                    .build_transaction()
                    .isolation_level(tokio_postgres::IsolationLevel::RepeatableRead)
                    .read_only(true)
                    .start()
                    .await
                    .map_err(|err| failed(crate::orm::postgres::failure("BEGIN", &err)))?;
                let tx = crate::orm::store::StoreTx::Postgres(tx);
                super::sql::set_tenant(tx.db(), tenant)
                    .await
                    .map_err(failed)?;
                let mut page = tx
                    .query(&sql.bounds, &scope, Page::bounds)
                    .await
                    .and_then(one)
                    .map_err(failed)?;
                if after < page.watermark {
                    page.rows = tx
                        .query(&sql.page, &page_params(scope), read)
                        .await
                        .map_err(failed)?;
                }
                tx.commit().await.map_err(failed)?;
                Ok(page)
            }
            #[cfg(feature = "sqlite")]
            StoreClient::Sqlite(file) => file
                .read_async(move |connection| {
                    use crate::orm::store::sqlite_query;
                    let mut page =
                        one(sqlite_query(connection, &sql.bounds, &scope, Page::bounds)?)?;
                    if after < page.watermark {
                        page.rows = sqlite_query(connection, &sql.page, &page_params(scope), read)?;
                    }
                    Ok(page)
                })
                .await
                .map_err(failed),
        }
    }

    /// The occurrences of `name` past `after` the caller sees and the
    /// arguments match, up to `limit`, and the last `seq` it read.
    async fn collect(
        &self,
        reader: &EventSubscriber,
        name: &str,
        arguments: &Map<String, Value>,
        mut after: u64,
        limit: usize,
        tenant: Option<&str>,
    ) -> Result<(Page, Vec<EventOccurrence>), EventError> {
        let mut first: Option<Page> = None;
        let mut matched = Vec::new();
        loop {
            let page = self.read(name, after, tenant).await?;
            let full = i64::try_from(page.rows.len()).unwrap_or(i64::MAX) >= PAGE;
            for row in &page.rows {
                after = row.seq;
                if !self.sees(reader, row).await {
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
            Database::Sqlite(db) => Some(db.wake().seen()),
            #[cfg(feature = "postgres")]
            Database::Postgres(_) => None,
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
            if let (Database::Sqlite(db), Some(seen)) = (&self.db, seen) {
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
pub(super) struct Append {
    // Only a fresh local publish can skip checking for a retry. Bridge
    // occurrences always carry their stable upstream event ID.
    generated: bool,
    cutoff_ms: u64,
    max_retained: Option<u64>,
    notice_table: &'static str,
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
            .definitions()
            .filter(|def| self.offers(caller, def))
            .cloned()
            .collect())
    }

    async fn poll(
        &self,
        caller: &str,
        req: EventPollRequest,
    ) -> Result<EventPollResult, EventError> {
        self.poll_as(&EventSubscriber::caller_only(caller), req)
            .await
    }

    async fn stream(
        &self,
        caller: &str,
        req: EventStreamRequest,
    ) -> Result<EventStreamResult, EventError> {
        self.stream_as(&EventSubscriber::caller_only(caller), req)
            .await
    }

    async fn subscribe(
        &self,
        caller: &str,
        req: EventSubscribeRequest,
    ) -> Result<EventSubscribeResult, EventError> {
        self.subscribe_as(&EventSubscriber::caller_only(caller), req)
            .await
    }

    async fn poll_as(
        &self,
        reader: &EventSubscriber,
        req: EventPollRequest,
    ) -> Result<EventPollResult, EventError> {
        let caller = reader.caller.as_str();
        self.require_event(caller, &req.name, EVENT_DELIVERY_POLL)?;
        let tenant = self.log_tenant("poll")?;
        let tenant = tenant.as_deref();
        let Some(cursor) = req.cursor else {
            let page = self.read(&req.name, u64::MAX, tenant).await?;
            return Ok(EventPollResult {
                events: Vec::new(),
                cursor: page.watermark.to_string(),
                truncated: false,
            });
        };
        let after = parse_event_cursor(&cursor)?;
        let limit = req.limit.filter(|l| *l > 0).unwrap_or(100);
        let (page, mut matched) = self
            .collect(reader, &req.name, &req.arguments, after, limit, tenant)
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

    async fn stream_as(
        &self,
        reader: &EventSubscriber,
        req: EventStreamRequest,
    ) -> Result<EventStreamResult, EventError> {
        self.require_event(&reader.caller, &req.name, EVENT_DELIVERY_PUSH)?;
        let tenant = self.log_tenant("stream")?;
        let tenant = tenant.as_deref();
        let mut after = match req.cursor {
            Some(ref cursor) => parse_event_cursor(cursor)?,
            None => self.read(&req.name, u64::MAX, tenant).await?.watermark,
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
                .collect(reader, &req.name, &req.arguments, after, usize::MAX, tenant)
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

    async fn subscribe_as(
        &self,
        subscriber: &EventSubscriber,
        req: EventSubscribeRequest,
    ) -> Result<EventSubscribeResult, EventError> {
        self.require_event(&subscriber.caller, &req.name, EVENT_DELIVERY_WEBHOOK)?;
        validate_webhook_callback_url_with_policy(&req.callback_url, &self.webhook_policy)?;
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
        let log_tenant = self.log_tenant("subscribe")?;
        let tenant = tenant_for(table.tenant, "webhook subscriptions", "subscribe")?;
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
        let watermark = self
            .read(&req.name, u64::MAX, log_tenant.as_deref())
            .await?
            .watermark;
        let filter = (!req.arguments.is_empty()).then(|| canonical_object(&req.arguments));
        let failed = |err| internal("subscribe", err);
        let statement = self
            .sql
            .subscribe
            .as_deref()
            .ok_or_else(|| internal("subscribe", "no table"))?;
        let mut client = self.client().await.map_err(failed)?;
        let tenant = tenant.as_deref();
        let tx = transaction(&mut client, tenant).await.map_err(failed)?;
        let d = self.db.dialect();
        let params = scoped(
            vec![
                text(sub_id),
                text(subscriber.recorded()),
                text(req.name),
                SqlValue::Text(filter),
                text(req.callback_url),
                text(sealed),
                d.time(expires_at_ms),
                int(seq_param(watermark)),
                d.time(now),
                d.time(now),
            ],
            tenant,
        );
        tx.execute(statement, &params).await.map_err(failed)?;
        tx.commit().await.map_err(failed)?;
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
        let Some(table) = self.subscriptions.as_ref() else {
            return Ok(EventUnsubscribeResult {
                unsubscribed: false,
            });
        };
        let tenant = tenant_for(table.tenant, "webhook subscriptions", "unsubscribe")?;
        let failed = |err| internal("unsubscribe", err);
        let (Some(read), Some(delete)) = (
            self.sql.subscriber.as_deref(),
            self.sql.unsubscribe.as_deref(),
        ) else {
            return Err(internal("unsubscribe", "no table"));
        };
        let mut client = self.client().await.map_err(failed)?;
        let tenant = tenant.as_deref();
        let tx = transaction(&mut client, tenant).await.map_err(failed)?;
        let params = scoped(vec![text(id.to_string())], tenant);
        let recorded = tx
            .query(read, &params, |row| row.get::<String>(0))
            .await
            .and_then(optional)
            .map_err(failed)?;
        if !recorded.is_some_and(|s| EventSubscriber::parse(&s).caller == caller) {
            return Ok(EventUnsubscribeResult {
                unsubscribed: false,
            });
        }
        let deleted = tx.execute(delete, &params).await.map_err(failed)? == 1;
        tx.commit().await.map_err(failed)?;
        Ok(EventUnsubscribeResult {
            unsubscribed: deleted,
        })
    }
}

fn notice(table: &str, seq: u64) -> String {
    json!({"table": table, "key": seq.to_string(), "seq": seq}).to_string()
}

impl Page {
    fn bounds(row: &SqlRow<'_>) -> Result<Self, Error> {
        Ok(Self {
            watermark: seq_of(row.get(0)?),
            min_seq: seq_of(row.get(1)?),
            rows: Vec::new(),
        })
    }
}

impl LogRow {
    fn read(row: &SqlRow<'_>, d: Dialect) -> Result<Self, Error> {
        Ok(Self {
            seq: seq_of(row.get(0)?),
            event_id: row.get(1)?,
            name: row.get(2)?,
            subject_table: row.get(3)?,
            subject_key: row.get(4)?,
            payload: row.get(5)?,
            created_at_ms: d.millis(row, 6)?,
        })
    }
}

/// The publisher and the bridge both append on the caller's transaction.
/// The Postgres advisory lock or SQLite IMMEDIATE writer protects the
/// next sequence through commit, so a cursor cannot pass a later commit.
/// A retry reuses its sequence and skips both notice and fan-out.
pub(super) async fn append_in(
    db: Db<'_, PoolTransaction<'_>>,
    sql: &Statements,
    row: &LogRow,
    append: &Append,
    tenant: Option<&str>,
) -> Result<(u64, bool), Error> {
    if sql.log_tenant.is_some() && tenant.is_none() {
        return Err(Error::Database(
            "no tenant context: the event log is a tenant's".to_owned(),
        ));
    }
    let tenant = sql.log_tenant.and(tenant);
    let d = Dialect {
        postgres: !db.is_sqlite(),
    };
    if d.postgres {
        // A global log has one lock even when subscriptions are scoped.
        let lock = match tenant {
            Some(tenant) => format!("{}/{tenant}", sql.lock),
            None => sql.lock.clone(),
        };
        db.execute("SELECT pg_advisory_xact_lock(hashtext($1))", &[text(lock)])
            .await?;
    }
    if !append.generated {
        let params = scoped(vec![text(&row.event_id), text(&row.name)], tenant);
        if let Some(found) = optional(db.query(&sql.find_event, &params, |row| row.get(0)).await?)?
        {
            return Ok((seq_of(found), false));
        }
    }
    let head = one(db
        .query(&sql.head, &scoped(Vec::new(), tenant), |row| row.get(0))
        .await?)?;
    let seq = seq_of(head) + 1;
    let params = scoped(
        vec![
            int(seq_param(seq)),
            text(&row.event_id),
            text(&row.name),
            text(&row.subject_table),
            text(&row.subject_key),
            SqlValue::Text(row.payload.clone()),
            d.time(row.created_at_ms),
        ],
        tenant,
    );
    db.execute(&sql.insert, &params).await?;
    let trim = scoped(
        vec![
            text(&row.name),
            d.time(append.cutoff_ms),
            int(seq_param(seq)),
        ],
        tenant,
    );
    db.execute(&sql.trim_age, &trim).await?;
    if let Some(max) = append.max_retained {
        let keep_from = seq_param(seq.saturating_sub(max) + 1);
        db.execute(&sql.trim_count, &scoped(vec![int(keep_from)], tenant))
            .await?;
    }
    if d.postgres {
        db.execute(
            "SELECT pg_notify($1, $2)",
            &[
                text(MCP_EVENTS_NOTICE_CHANNEL),
                text(notice(append.notice_table, seq)),
            ],
        )
        .await?;
    }
    Ok((seq, true))
}
