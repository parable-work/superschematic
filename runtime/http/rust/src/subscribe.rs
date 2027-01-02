//! SSE subscription engine for `@subscribable` GET read operations (#696).
//!
//! Matches the TypeScript (`runtime/http/typescript/src/subscribe.ts`) and Go
//! (`runtime/http/go/subscribe/`) wire protocol:
//!
//! - `Accept: text/event-stream` opens an SSE stream; normal requests fall back
//!   to the standard JSON envelope response.
//! - Every `data` frame carries `id: <seq>:<fnv1a64-hex>`, `event: data`, and
//!   the canonical JSON payload; unchanged results are suppressed.
//! - `Last-Event-ID` suppresses duplicate initial frames and resumes `<seq>`.
//! - `max_streams_per_caller` returns HTTP 429 RFC 9457 JSON before opening SSE.
//! - Every refresh re-runs authentication and permission checks; auth or handler
//!   failure emits `event: error` with `{status, code, message}` and closes.
//! - `max_lifetime_seconds` and `SubscriptionHub::close()` emit
//!   `event: reconnect` with `{}` and close cleanly.

use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::fmt;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
#[cfg(feature = "server")]
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use bytes::Bytes;
use http::{HeaderMap, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::auth::{has_any_permission, Principal};
use crate::response::status_code_name;
use crate::service_auth::ServiceCaller;
use crate::ApiError;

/// Postgres LISTEN/NOTIFY channel shared by every database trigger.
pub const SUBSCRIPTION_CHANNEL: &str = "superschematic_changes";

/// Default maximum concurrent SSE streams per caller on one operation.
pub const DEFAULT_MAX_STREAMS_PER_CALLER: usize = 8;

/// Default minimum milliseconds between re-executions on a single stream.
pub const DEFAULT_MIN_INTERVAL_MS: u64 = 250;

/// Default maximum stream lifetime in seconds before `event: reconnect`.
pub const DEFAULT_MAX_LIFETIME_SECONDS: u64 = 300;

/// The shortest rerun interval, in seconds, a stream runs on the clock at
/// (#1053).
pub const MIN_RERUN_INTERVAL_SECONDS: u64 = 1;

/// Default maximum backfill rows emitted before `eose` in delta mode (#927).
pub const DEFAULT_MAX_BACKFILL_ROWS: usize = 500;

/// Default maximum concurrent subscriptions per multiplexed WebSocket (#927).
pub const DEFAULT_MAX_SUBS_PER_CONNECTION: usize = 64;

/// Default maximum queued outbound frames per stream/connection (#927).
pub const DEFAULT_MAX_QUEUE_FRAMES: usize = 256;

/// Default maximum queued outbound bytes per stream/connection (#927).
pub const DEFAULT_MAX_QUEUE_BYTES: usize = 1024 * 1024;

/// Default maximum tracked visible row IDs per delta subscription (#927).
pub const DEFAULT_MAX_TRACKED_VISIBLE_IDS: usize = 10_000;

/// The ref of the channel on which the subscription hubs over `database`
/// share their notices through a memory store (#696): the core's reserved
/// subscription-changes declaration, whose one part is the database's
/// service.
pub fn subscription_changes_ref(
    database: &str,
) -> Result<crate::memorystore::Ref, crate::memorystore::MemoryStoreError> {
    let declaration = crate::memorystore::SUBSCRIPTION_CHANGES_DECLARATION;
    Ok(crate::memorystore::Ref::new(
        declaration,
        crate::memorystore::name(declaration, &[database])?,
    ))
}

/// Delivery mode for a `@subscribable` operation (#696, #927).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum SubscribableMode {
    #[default]
    Snapshot,
    Delta,
}

/// Lightweight invalidation notice broadcast by Postgres triggers, SQLite
/// commit bridges, or MemoryStore pub/sub. Contains only identity keys, never row contents.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SubscriptionNotice {
    pub table: String,
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub by: Option<BTreeMap<String, String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub seq: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub origin: Option<String>,
    #[serde(default, rename = "scopeId", skip_serializing_if = "Option::is_none")]
    pub scope_id: Option<String>,
    #[serde(default, rename = "eventId", skip_serializing_if = "Option::is_none")]
    pub event_id: Option<String>,
    /// The behavior signal the notice carries (D77's primitive 2, #697): a
    /// stream open on its row is sent it as a signal frame, and one that is
    /// not ephemeral runs again as for a change. `None` for a change notice.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signal: Option<SubscriptionSignal>,
}

/// A behavior signal a notice carries to the streams open on its row (D77's
/// primitive 2, #697), in the shape the TypeScript runtime's
/// `SubscriptionSignal` has: the use whose behavior declares it, its name,
/// its data, and whether it is ephemeral (presence, typing, viewing), sent
/// to a stream with no run of its read.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SubscriptionSignal {
    #[serde(rename = "useId")]
    pub use_id: String,
    pub name: String,
    pub data: Value,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub ephemeral: bool,
}

/// One signal a committed transaction's behaviors sent (D77's primitive 2,
/// #697), as the TypeScript runtime's `BehaviorSignal` holds it: the row's
/// table, unquoted, and its key as a change notice names it (#1078), a UUID
/// key hyphenated, `None` for a signal about no row; the use whose behavior
/// declares it, its name and its data; and whether it is ephemeral.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct BehaviorSignal {
    pub table: String,
    pub key: Option<String>,
    pub use_id: String,
    pub name: String,
    pub data: Value,
    pub ephemeral: bool,
}

/// Hands committed behavior signals to `hub` (#1169), as the TypeScript
/// runtime's `behaviorSignalHook` does: each one about a row is a notice on
/// its table and key carrying the signal, which wakes the streams open on
/// the row and, through the hub's memory-store bridge, the other replicas'
/// (#696). A signal about no row reaches no stream. Call it only once the
/// transaction that sent them has committed.
pub fn publish_behavior_signals(hub: &SubscriptionHub, signals: Vec<BehaviorSignal>) {
    for signal in signals {
        let Some(key) = signal.key else {
            continue;
        };
        hub.notify_local(SubscriptionNotice {
            table: signal.table,
            key,
            signal: Some(SubscriptionSignal {
                use_id: signal.use_id,
                name: signal.name,
                data: signal.data,
                ephemeral: signal.ephemeral,
            }),
            ..Default::default()
        });
    }
}

/// Narrowing column declared by `@notifyChanges({ by })` on a table.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SubscriptionWatchFilter {
    pub column: &'static str,
    pub param: Option<&'static str>,
}

/// One resolved table watch on a `@subscribable` operation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SubscriptionWatch {
    pub table: &'static str,
    pub sql_table: &'static str,
    pub key: Option<&'static str>,
    pub by: &'static [SubscriptionWatchFilter],
    pub override_permission: Option<&'static str>,
    pub audience_scoped: bool,
}

/// Static runtime configuration for one `@subscribable` GET endpoint.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct OperationSubscribable {
    pub watches: &'static [SubscriptionWatch],
    pub mode: SubscribableMode,
    pub cursor_field: Option<&'static str>,
    pub max_backfill_rows: usize,
    pub retention_window_seconds: u64,
    pub max_streams_per_caller: usize,
    pub min_interval_ms: u64,
    pub max_lifetime_seconds: u64,
    /// Runs the operation again on the clock (#1053): a stream whose last
    /// run is this many seconds old runs once more, through the same gate
    /// as a run a notice asks for, so it checks the caller again, keeps
    /// `min_interval_ms` and sends nothing when the answer did not change.
    /// `0` runs a stream only on a notice.
    pub rerun_interval_seconds: u64,
}

impl OperationSubscribable {
    /// The time a stream waits after a run before it runs again on the
    /// clock (#1053), held to [`MIN_RERUN_INTERVAL_SECONDS`], the floor the
    /// build holds a schema to, or `None` when the operation declares no
    /// rerun interval.
    pub fn effective_rerun_interval(&self) -> Option<std::time::Duration> {
        if self.rerun_interval_seconds == 0 {
            None
        } else {
            Some(std::time::Duration::from_secs(
                self.rerun_interval_seconds.max(MIN_RERUN_INTERVAL_SECONDS),
            ))
        }
    }

    pub fn effective_max_streams_per_caller(&self) -> usize {
        if self.max_streams_per_caller == 0 {
            DEFAULT_MAX_STREAMS_PER_CALLER
        } else {
            self.max_streams_per_caller
        }
    }

    pub fn effective_min_interval_ms(&self) -> u64 {
        self.min_interval_ms
    }

    pub fn effective_max_lifetime_seconds(&self) -> u64 {
        if self.max_lifetime_seconds == 0 {
            DEFAULT_MAX_LIFETIME_SECONDS
        } else {
            self.max_lifetime_seconds
        }
    }

    pub fn effective_max_backfill_rows(&self) -> usize {
        if self.max_backfill_rows == 0 {
            DEFAULT_MAX_BACKFILL_ROWS
        } else {
            self.max_backfill_rows
        }
    }
}

/// Wire frame shared by delta SSE and multiplexed WebSocket subscriptions (#927).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "lowercase")]
pub enum SubscriptionFrame {
    Item {
        #[serde(rename = "subId")]
        sub_id: String,
        cursor: String,
        data: Value,
    },
    Snapshot {
        #[serde(rename = "subId")]
        sub_id: String,
        cursor: String,
        data: Value,
    },
    Gone {
        #[serde(rename = "subId")]
        sub_id: String,
        cursor: String,
        id: String,
    },
    Eose {
        #[serde(rename = "subId")]
        sub_id: String,
        cursor: String,
    },
    Reset {
        #[serde(rename = "subId")]
        sub_id: String,
        reason: String,
    },
    Closed {
        #[serde(rename = "subId")]
        sub_id: String,
        code: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        status: Option<u16>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        message: Option<String>,
    },
    /// A behavior signal about the subscription's row (D77's primitive 2,
    /// #697), sent as it is heard.
    Signal {
        #[serde(rename = "subId")]
        sub_id: String,
        signal: SubscriptionSignal,
    },
    Pong,
}

/// One normalized delta row extracted from a read result (#927).
#[derive(Clone, Debug)]
pub struct DeltaItem {
    pub id: String,
    pub cursor: String,
    pub data: Value,
    pub hash: String,
}

/// Extracts normalized [`DeltaItem`] records from a JSON array, `{ items: [...] }`
/// page, or single row object (#927).
pub fn extract_delta_items(value: &Value, cursor_field: &str, max_rows: usize) -> Vec<DeltaItem> {
    let rows: Vec<&Value> = match value {
        Value::Array(arr) => arr.iter().collect(),
        Value::Object(map) => {
            if let Some(Value::Array(items)) = map.get("items") {
                items.iter().collect()
            } else {
                vec![value]
            }
        }
        _ => return Vec::new(),
    };
    let limit = if max_rows > 0 {
        rows.len().min(max_rows)
    } else {
        rows.len()
    };
    let mut out = Vec::with_capacity(limit);
    for row in rows.into_iter().take(limit) {
        let Some(obj) = row.as_object() else {
            continue;
        };
        let hash = hash_result(row);
        let id = obj
            .get("id")
            .or_else(|| obj.get("key"))
            .or_else(|| obj.get("_id"))
            .and_then(|v| match v {
                Value::String(s) if !s.is_empty() => Some(s.clone()),
                Value::Number(n) => Some(n.to_string()),
                _ => None,
            })
            .unwrap_or_else(|| hash.clone());
        let cursor_val = obj
            .get(cursor_field)
            .map(normalize_cursor_value)
            .unwrap_or_default();
        let cursor = if cursor_val.is_empty() {
            format!("0|{id}")
        } else {
            format!("{cursor_val}|{id}")
        };
        out.push(DeltaItem {
            id,
            cursor,
            data: row.clone(),
            hash,
        });
    }
    out
}

fn normalize_cursor_value(val: &Value) -> String {
    match val {
        Value::Null => String::new(),
        Value::String(s) => s.clone(),
        Value::Number(n) => {
            // A number's text left-padded with zeros to 20 characters, as
            // the TypeScript runtime's String(n).padStart(20, '0') writes
            // it: 3 and 3.0 are both "3", and 3.5 is "3.5".
            let text = if let Some(i) = n.as_i64() {
                i.to_string()
            } else if let Some(u) = n.as_u64() {
                u.to_string()
            } else {
                n.as_f64().map_or_else(|| n.to_string(), |f| f.to_string())
            };
            format!("{text:0>20}")
        }
        other => other.to_string(),
    }
}

/// Checks whether a resume cursor predates `now_ms - retention_window_seconds * 1000` (#927).
pub fn is_delta_cursor_expired(cursor: &str, retention_window_seconds: u64, now_ms: i64) -> bool {
    if cursor.is_empty() || retention_window_seconds == 0 {
        return false;
    }
    let head = cursor.split('|').next().unwrap_or("").trim();
    if head.is_empty() {
        return false;
    }
    let ts_ms = if head.len() >= 10 && head.bytes().all(|b| b.is_ascii_digit()) {
        let Ok(n) = head.parse::<i64>() else {
            return false;
        };
        if n < 10_000_000_000 {
            n.saturating_mul(1000)
        } else {
            n
        }
    } else if let Some(at) = crate::civil::parse_timestamp(head, crate::civil::Syntax::Rfc3339) {
        at.millis()
    } else {
        return false;
    };
    let cutoff = now_ms.saturating_sub((retention_window_seconds as i64).saturating_mul(1000));
    ts_ms < cutoff
}

/// One delta subscription, independent of its transport. Keep insertion
/// order as well as hashes so eviction retires the oldest visible row.
#[cfg(feature = "server")]
#[derive(Default)]
pub(crate) struct DeltaState {
    cursor: String,
    seq: u64,
    visible_rows: HashMap<String, String>,
    visible_order: VecDeque<String>,
}

#[cfg(feature = "server")]
impl DeltaState {
    pub(crate) fn new(cursor: String, seq: u64) -> Self {
        Self {
            cursor,
            seq,
            ..Self::default()
        }
    }

    /// Reset before invoking the read. A rejected frame ends the pass
    /// immediately, keeping the transport's queue as the only frame buffer.
    /// The caller rechecks auth and closes on errors in its own protocol.
    pub(crate) async fn execute<R>(
        &mut self,
        sub_id: &str,
        config: &OperationSubscribable,
        is_backfill: bool,
        now_ms: impl Fn() -> i64,
        read: impl FnOnce() -> R,
        mut send: impl FnMut(SubscriptionFrame) -> bool,
    ) -> Result<bool, SubscriptionErrorEvent>
    where
        R: std::future::Future<Output = Result<Value, SubscriptionErrorEvent>>,
    {
        if is_backfill
            && !self.cursor.is_empty()
            && is_delta_cursor_expired(&self.cursor, config.retention_window_seconds, now_ms())
        {
            if !send(SubscriptionFrame::Reset {
                sub_id: sub_id.to_owned(),
                reason: "cursor_expired".to_owned(),
            }) {
                return Ok(false);
            }
            self.visible_rows.clear();
            self.visible_order.clear();
            self.cursor.clear();
        }

        let limit = config.effective_max_backfill_rows();
        let items = match read().await {
            Ok(value) => extract_delta_items(
                &value,
                config.cursor_field.unwrap_or("updatedAt"),
                if is_backfill { limit } else { 0 },
            ),
            // A previously visible result is gone. Initial and repeated
            // 404s remain errors, as do all other failed reads.
            Err(err) if !is_backfill && err.status == 404 && !self.visible_rows.is_empty() => {
                Vec::new()
            }
            Err(err) => return Err(err),
        };
        let max_tracked = DEFAULT_MAX_TRACKED_VISIBLE_IDS.max(limit.saturating_mul(4));
        Ok(self.apply(items, sub_id, is_backfill, max_tracked, now_ms, send))
    }

    fn apply(
        &mut self,
        items: Vec<DeltaItem>,
        sub_id: &str,
        is_backfill: bool,
        max_tracked: usize,
        now_ms: impl Fn() -> i64,
        mut send: impl FnMut(SubscriptionFrame) -> bool,
    ) -> bool {
        let mut present = HashSet::new();
        let mut watermark = self.cursor.clone();
        for item in items {
            if !is_backfill {
                present.insert(item.id.clone());
            }
            if item.cursor > watermark {
                watermark.clone_from(&item.cursor);
            }

            // Even rows at or before the resume cursor are visible. A
            // later refresh must be able to suppress them or report loss.
            let previous = self.visible_rows.get(&item.id);
            let changed = previous != Some(&item.hash);
            if previous.is_none() {
                if self.visible_rows.len() >= max_tracked {
                    if let Some(oldest) = self.visible_order.pop_front() {
                        self.visible_rows.remove(&oldest);
                    }
                }
                self.visible_order.push_back(item.id.clone());
            }
            if changed {
                self.visible_rows.insert(item.id, item.hash);
            }
            let emit = if is_backfill {
                item.cursor > self.cursor
            } else {
                changed
            };
            if emit
                && !send(SubscriptionFrame::Item {
                    sub_id: sub_id.to_owned(),
                    cursor: item.cursor,
                    data: item.data,
                })
            {
                return false;
            }
        }

        if !is_backfill {
            let gone: Vec<_> = self
                .visible_rows
                .keys()
                .filter(|id| !present.contains(*id))
                .cloned()
                .collect();
            if !gone.is_empty() {
                // Forget the old position too. A returning row joins the
                // back exactly once, and churn cannot grow the queue.
                self.visible_order.retain(|id| present.contains(id));
            }
            for id in gone {
                self.visible_rows.remove(&id);
                self.seq += 1;
                let cursor = if watermark.is_empty() {
                    format!("{}|{}", now_ms(), self.seq)
                } else {
                    watermark.clone()
                };
                // Gone carries the ID only, never any fields of the row.
                if !send(SubscriptionFrame::Gone {
                    sub_id: sub_id.to_owned(),
                    cursor,
                    id,
                }) {
                    return false;
                }
            }
        }

        self.cursor = watermark;
        if is_backfill {
            if self.cursor.is_empty() {
                self.cursor = format!("{}|0", now_ms());
            }
            return send(SubscriptionFrame::Eose {
                sub_id: sub_id.to_owned(),
                cursor: self.cursor.clone(),
            });
        }
        true
    }
}

#[cfg(feature = "server")]
pub(crate) fn now_unix_millis() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or(0)
}

/// Caller identity and granted permissions used for watch narrowing,
/// per-caller concurrent stream caps, and refreshed request context on ticks.
#[derive(Clone, Debug, Default)]
pub struct SubscriptionCaller {
    pub id: String,
    pub permissions: Vec<String>,
    pub principal: Option<Principal>,
    pub service_caller: Option<ServiceCaller>,
}

impl SubscriptionCaller {
    pub fn from_request(
        principal: Option<&Principal>,
        service_caller: Option<&ServiceCaller>,
        fallback_client_key: &str,
    ) -> Self {
        if let Some(p) = principal {
            // Everyone who holds a share link has its id as their subject,
            // so their streams are counted by their address too (#1360).
            let id = if p.is_link() {
                format!("link:{}:{fallback_client_key}", p.subject)
            } else {
                p.subject.clone()
            };
            return Self {
                id,
                permissions: p.permissions.clone(),
                principal: Some(p.clone()),
                service_caller: service_caller.cloned(),
            };
        }
        if let Some(sc) = service_caller {
            let name = if sc.deployable.is_empty() {
                sc.subject.as_str()
            } else {
                sc.deployable.as_str()
            };
            return Self {
                id: format!("service:{name}"),
                permissions: Vec::new(),
                principal: None,
                service_caller: Some(sc.clone()),
            };
        }
        let id = if fallback_client_key.is_empty() {
            "anonymous".to_owned()
        } else {
            format!("ip:{fallback_client_key}")
        };
        Self {
            id,
            permissions: Vec::new(),
            principal: None,
            service_caller: None,
        }
    }
}

/// The client address an anonymous caller's streams are counted by
/// against `maxStreamsPerCaller` ([`SubscriptionCaller::from_request`]'s
/// fallback): the [`crate::ClientIp`] a service's own layer set from the
/// header of a proxy it trusts, else the peer address axum records, as a
/// rate limit's key ([`crate::client_key`]). Empty when the request has
/// neither, which counts every such caller as one.
pub fn subscription_client_address(extensions: &http::Extensions) -> String {
    let key = crate::client_key(extensions);
    if key == "unknown" {
        String::new()
    } else {
        key
    }
}

/// Wire payload for terminal `event: error` frames.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SubscriptionErrorEvent {
    pub status: u16,
    pub code: String,
    pub message: String,
}

type NoticeListener = Arc<dyn Fn(Option<&SubscriptionNotice>) + Send + Sync>;
type PublishListener = Arc<dyn Fn(&SubscriptionNotice) + Send + Sync>;
type CloseListener = Arc<dyn Fn() + Send + Sync>;

struct HubInner {
    replica_id: String,
    dedup_ring_size: usize,
    state: Mutex<HubState>,
    next_id: AtomicU64,
}

#[derive(Default)]
struct HubState {
    listeners: HashMap<u64, NoticeListener>,
    indexed_listeners: HashMap<String, HashMap<u64, NoticeListener>>,
    all_registered: HashMap<u64, NoticeListener>,
    publish_listeners: HashMap<u64, PublishListener>,
    close_listeners: HashMap<u64, CloseListener>,
    slots: HashMap<String, usize>,
    seen_events: HashSet<String>,
    seen_ring: VecDeque<String>,
    closed: bool,
}

fn lock_state(hub: &HubInner) -> std::sync::MutexGuard<'_, HubState> {
    hub.state.lock().unwrap_or_else(PoisonError::into_inner)
}

fn table_index_key(scope_id: &str, table: &str) -> String {
    format!("{scope_id}\0{table}")
}

/// Shared in-process pub/sub registry fanning out invalidation notices from
/// Postgres LISTEN, SQLite commit hooks, MemoryStore pub/sub, or direct tests
/// to active SSE and multiplexed WebSocket streams (#696, #927).
///
/// Compares by identity (`Arc::ptr_eq`) so it fits on [`crate::RouterOptions`]
/// alongside [`crate::RateLimits`].
#[derive(Clone)]
pub struct SubscriptionHub {
    inner: Arc<HubInner>,
}

impl Default for SubscriptionHub {
    fn default() -> Self {
        Self::new()
    }
}

impl fmt::Debug for SubscriptionHub {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("SubscriptionHub")
            .field("replica_id", &self.inner.replica_id)
            .field("active_streams", &self.active_streams(None))
            .finish()
    }
}

impl PartialEq for SubscriptionHub {
    fn eq(&self, other: &Self) -> bool {
        Arc::ptr_eq(&self.inner, &other.inner)
    }
}

impl Eq for SubscriptionHub {}

impl SubscriptionHub {
    pub fn new() -> Self {
        Self::with_replica_id(uuid::Uuid::new_v4().to_string())
    }

    /// Creates a new `SubscriptionHub` with an explicit replica ID for local-echo dedup (#927).
    pub fn with_replica_id(replica_id: impl Into<String>) -> Self {
        Self {
            inner: Arc::new(HubInner {
                replica_id: replica_id.into(),
                dedup_ring_size: 4096,
                state: Mutex::new(HubState::default()),
                next_id: AtomicU64::new(1),
            }),
        }
    }

    /// Returns this hub's replica identifier used for local-echo deduplication (#927).
    pub fn replica_id(&self) -> &str {
        &self.inner.replica_id
    }

    /// Broadcast a specific change notice to matching active stream listeners,
    /// dropping local echoes whose `origin` matches [`Self::replica_id`] (#927).
    pub fn notify(&self, notice: SubscriptionNotice) {
        if notice.origin.as_deref() == Some(self.inner.replica_id.as_str()) {
            return;
        }
        let snapshot = {
            let mut state = lock_state(&self.inner);
            if state.closed
                || !remember_event(
                    &mut state,
                    self.inner.dedup_ring_size,
                    notice.event_id.as_deref(),
                )
            {
                return;
            }
            collect_targets(&state, &notice)
        };
        for listener in snapshot {
            listener(Some(&notice));
        }
    }

    /// Broadcasts a locally committed notice to matching local listeners and
    /// forwards it to attached remote pub/sub publishers tagged with `origin = replica_id` (#927).
    pub fn notify_local(&self, mut notice: SubscriptionNotice) {
        notice.origin = Some(self.inner.replica_id.clone());
        let (snapshot, pubs) = {
            let mut state = lock_state(&self.inner);
            if state.closed
                || !remember_event(
                    &mut state,
                    self.inner.dedup_ring_size,
                    notice.event_id.as_deref(),
                )
            {
                return;
            }
            let targets = collect_targets(&state, &notice);
            let pubs: Vec<PublishListener> = state.publish_listeners.values().cloned().collect();
            (targets, pubs)
        };
        for listener in snapshot {
            listener(Some(&notice));
        }
        for p in pubs {
            p(&notice);
        }
    }

    /// Convenience helper for in-process callers/tests to notify a SQL table.
    pub fn notify_table(&self, sql_table: impl Into<String>, key: impl Into<String>) {
        self.notify(SubscriptionNotice {
            table: sql_table.into(),
            key: key.into(),
            ..Default::default()
        });
    }

    /// Broadcast a wildcard invalidation (e.g., after LISTEN reconnect or a
    /// SQLite commit) so every open stream re-runs and dedupes.
    pub fn notify_all(&self) {
        let snapshot: Vec<NoticeListener> = {
            let state = lock_state(&self.inner);
            if state.closed {
                return;
            }
            state
                .listeners
                .values()
                .chain(state.all_registered.values())
                .cloned()
                .collect()
        };
        for listener in snapshot {
            listener(None);
        }
    }

    /// Register a wildcard notice listener. The returned guard unsubscribes on drop.
    pub fn subscribe(&self, listener: NoticeListener) -> SubscriptionGuard {
        let id = self.inner.next_id.fetch_add(1, Ordering::Relaxed);
        let mut state = lock_state(&self.inner);
        if !state.closed {
            state.listeners.insert(id, listener);
        }
        SubscriptionGuard {
            inner: Arc::clone(&self.inner),
            id,
            keys: Vec::new(),
        }
    }

    /// Register a notice listener indexed by `(scope_id, table)` (#927).
    pub fn register(
        &self,
        tables: &[&str],
        scope_id: &str,
        listener: NoticeListener,
    ) -> SubscriptionGuard {
        if tables.is_empty() {
            return self.subscribe(listener);
        }
        let id = self.inner.next_id.fetch_add(1, Ordering::Relaxed);
        let mut keys = Vec::with_capacity(tables.len());
        let mut state = lock_state(&self.inner);
        if !state.closed {
            state.all_registered.insert(id, Arc::clone(&listener));
            for table in tables {
                let k = table_index_key(scope_id, table);
                keys.push(k.clone());
                state
                    .indexed_listeners
                    .entry(k)
                    .or_default()
                    .insert(id, Arc::clone(&listener));
            }
        }
        SubscriptionGuard {
            inner: Arc::clone(&self.inner),
            id,
            keys,
        }
    }

    /// Registers a publisher hook invoked on [`Self::notify_local`] (#927).
    pub fn on_publish(&self, listener: PublishListener) -> PublishGuard {
        let id = self.inner.next_id.fetch_add(1, Ordering::Relaxed);
        let mut state = lock_state(&self.inner);
        if !state.closed {
            state.publish_listeners.insert(id, listener);
        }
        PublishGuard {
            inner: Arc::clone(&self.inner),
            id,
        }
    }

    /// Register a close listener. If already closed, invokes `listener` immediately.
    pub fn on_close(&self, listener: CloseListener) -> CloseGuard {
        let id = self.inner.next_id.fetch_add(1, Ordering::Relaxed);
        let already_closed = {
            let mut state = lock_state(&self.inner);
            if state.closed {
                true
            } else {
                state.close_listeners.insert(id, listener.clone());
                false
            }
        };
        if already_closed {
            listener();
        }
        CloseGuard {
            inner: Arc::clone(&self.inner),
            id,
        }
    }

    /// Attempt to acquire a per-caller stream slot. Dropping the returned guard
    /// releases the slot immediately.
    pub fn acquire_slot(&self, caller_key: &str, max_streams: usize) -> Option<SlotGuard> {
        let mut state = lock_state(&self.inner);
        let current = state.slots.get(caller_key).copied().unwrap_or(0);
        if current >= max_streams {
            return None;
        }
        state.slots.insert(caller_key.to_owned(), current + 1);
        Some(SlotGuard {
            inner: Arc::clone(&self.inner),
            caller_key: caller_key.to_owned(),
        })
    }

    /// Active stream count for one caller (when `Some`) or across all callers.
    pub fn active_streams(&self, caller_key: Option<&str>) -> usize {
        let state = lock_state(&self.inner);
        if let Some(key) = caller_key {
            state.slots.get(key).copied().unwrap_or(0)
        } else {
            state.slots.values().sum()
        }
    }

    /// Close the hub immediately, notifying all registered `on_close` callbacks once.
    pub fn close(&self) {
        let snapshot = self.take_close_listeners();
        for cb in snapshot {
            cb();
        }
    }

    /// Gracefully drains the hub by spreading close callbacks uniformly over
    /// `[0, jitter]` so clients do not reconnect in lockstep on SIGTERM (#927).
    #[cfg(feature = "server")]
    pub async fn drain(&self, jitter: Duration) {
        let snapshot = self.take_close_listeners();
        if snapshot.is_empty() {
            return;
        }
        let max_ms = jitter.as_millis() as u64;
        if max_ms == 0 {
            for cb in snapshot {
                cb();
            }
            return;
        }
        let mut seed = now_unix_millis() as u64 ^ 0x9e37_79b9_7f4a_7c15;
        let mut handles = Vec::with_capacity(snapshot.len());
        for cb in snapshot {
            // SplitMix64 for fast uniform jitter across [0, max_ms].
            seed = seed.wrapping_add(0x9e37_79b9_7f4a_7c15);
            let mut z = seed;
            z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
            z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
            let delay_ms = (z ^ (z >> 31)) % (max_ms + 1);
            handles.push(tokio::spawn(async move {
                if delay_ms > 0 {
                    tokio::time::sleep(Duration::from_millis(delay_ms)).await;
                }
                cb();
            }));
        }
        for h in handles {
            let _ = h.await;
        }
    }

    fn take_close_listeners(&self) -> Vec<CloseListener> {
        let mut state = lock_state(&self.inner);
        if state.closed {
            return Vec::new();
        }
        state.closed = true;
        state.listeners.clear();
        state.indexed_listeners.clear();
        state.all_registered.clear();
        state.close_listeners.drain().map(|(_, cb)| cb).collect()
    }

    pub fn is_closed(&self) -> bool {
        lock_state(&self.inner).closed
    }
}

fn remember_event(state: &mut HubState, cap: usize, event_id: Option<&str>) -> bool {
    let Some(id) = event_id.filter(|s| !s.is_empty()) else {
        return true;
    };
    if state.seen_events.contains(id) {
        return false;
    }
    state.seen_events.insert(id.to_owned());
    state.seen_ring.push_back(id.to_owned());
    if state.seen_ring.len() > cap {
        if let Some(oldest) = state.seen_ring.pop_front() {
            state.seen_events.remove(&oldest);
        }
    }
    true
}

fn collect_targets(state: &HubState, notice: &SubscriptionNotice) -> Vec<NoticeListener> {
    let mut seen_ids = HashSet::new();
    let mut out = Vec::new();
    for (&id, l) in &state.listeners {
        if seen_ids.insert(id) {
            out.push(Arc::clone(l));
        }
    }
    let scope = notice.scope_id.as_deref().unwrap_or("");
    if let Some(bucket) = state
        .indexed_listeners
        .get(&table_index_key(scope, &notice.table))
    {
        for (&id, l) in bucket {
            if seen_ids.insert(id) {
                out.push(Arc::clone(l));
            }
        }
    }
    if !scope.is_empty() {
        if let Some(bucket) = state
            .indexed_listeners
            .get(&table_index_key("", &notice.table))
        {
            for (&id, l) in bucket {
                if seen_ids.insert(id) {
                    out.push(Arc::clone(l));
                }
            }
        }
    }
    out
}

/// RAII handle that removes a notice listener from [`SubscriptionHub`] on drop.
pub struct SubscriptionGuard {
    inner: Arc<HubInner>,
    id: u64,
    keys: Vec<String>,
}

impl Drop for SubscriptionGuard {
    fn drop(&mut self) {
        let mut state = lock_state(&self.inner);
        state.listeners.remove(&self.id);
        state.all_registered.remove(&self.id);
        for key in &self.keys {
            if let Some(bucket) = state.indexed_listeners.get_mut(key) {
                bucket.remove(&self.id);
                if bucket.is_empty() {
                    state.indexed_listeners.remove(key);
                }
            }
        }
    }
}

/// RAII handle that removes a publish listener from [`SubscriptionHub`] on drop.
pub struct PublishGuard {
    inner: Arc<HubInner>,
    id: u64,
}

impl Drop for PublishGuard {
    fn drop(&mut self) {
        lock_state(&self.inner).publish_listeners.remove(&self.id);
    }
}

/// RAII handle that removes a close listener from [`SubscriptionHub`] on drop.
pub struct CloseGuard {
    inner: Arc<HubInner>,
    id: u64,
}

impl Drop for CloseGuard {
    fn drop(&mut self) {
        lock_state(&self.inner).close_listeners.remove(&self.id);
    }
}

/// RAII handle that releases one per-caller SSE stream slot on drop.
pub struct SlotGuard {
    inner: Arc<HubInner>,
    caller_key: String,
}

impl Drop for SlotGuard {
    fn drop(&mut self) {
        let mut state = lock_state(&self.inner);
        if let Some(count) = state.slots.get_mut(&self.caller_key) {
            if *count <= 1 {
                state.slots.remove(&self.caller_key);
            } else {
                *count -= 1;
            }
        }
    }
}

/// Reports whether `headers` asks for `text/event-stream` with a positive
/// quality factor.
pub fn accepts_event_stream(headers: &HeaderMap) -> bool {
    for raw in headers.get_all(http::header::ACCEPT) {
        let Ok(text) = raw.to_str() else {
            continue;
        };
        for range in text.split(',') {
            let mut parts = range.trim().split(';');
            let media_type = parts
                .next()
                .map(|s| s.trim().to_ascii_lowercase())
                .unwrap_or_default();
            if media_type != "text/event-stream" {
                continue;
            }
            let mut q = 1.0_f64;
            for param in parts {
                if let Some((k, v)) = param.split_once('=') {
                    if k.trim().eq_ignore_ascii_case("q") {
                        if let Ok(parsed) = v.trim().parse::<f64>() {
                            q = parsed;
                        }
                    }
                }
            }
            if q > 0.0 {
                return true;
            }
        }
    }
    false
}

/// Parses a JSON payload emitted by Postgres `pg_notify` into a
/// [`SubscriptionNotice`], returning `None` on malformed input.
pub fn parse_subscription_notice(payload: &str) -> Option<SubscriptionNotice> {
    let value: Value = serde_json::from_str(payload).ok()?;
    let obj = value.as_object()?;
    let table = obj.get("table")?.as_str()?;
    let key = obj.get("key")?.as_str()?;
    if table.is_empty() {
        return None;
    }
    let by = match obj.get("by") {
        None | Some(Value::Null) => None,
        Some(Value::Object(map)) => {
            let mut out = BTreeMap::new();
            for (k, v) in map {
                if let Some(s) = v.as_str() {
                    out.insert(k.clone(), s.to_owned());
                }
            }
            Some(out)
        }
        Some(_) => None,
    };
    let seq = obj.get("seq").and_then(Value::as_i64);
    let origin = obj
        .get("origin")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    let scope_id = obj
        .get("scopeId")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    let event_id = obj
        .get("eventId")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    // A signal a memory store carries between replicas (#696, #1169), read
    // as the TypeScript runtime's parseSubscriptionNotice reads it: an
    // object whose useId and name are strings, or the notice is refused.
    let signal = match obj.get("signal") {
        None => None,
        Some(Value::Object(sig)) => Some(SubscriptionSignal {
            use_id: sig.get("useId")?.as_str()?.to_owned(),
            name: sig.get("name")?.as_str()?.to_owned(),
            data: sig.get("data").cloned().unwrap_or(Value::Null),
            ephemeral: sig
                .get("ephemeral")
                .and_then(Value::as_bool)
                .unwrap_or(false),
        }),
        Some(_) => return None,
    };
    Some(SubscriptionNotice {
        table: table.to_owned(),
        key: key.to_owned(),
        by,
        seq,
        origin,
        scope_id,
        event_id,
        signal,
    })
}

/// Whether a notice's key or `by` value names what a path parameter or
/// caller subject names (#1078): the same text, or, for a UUID column, whose
/// notice value is hyphenated (the trigger writes `<column>::text`), the
/// same UUID in the form a client sends, base62 as a response writes it,
/// or hyphenated.
fn same_notice_value(actual: &str, expected: &str) -> bool {
    if actual == expected {
        return true;
    }
    if actual.len() != 36 {
        return false;
    }
    match (
        crate::uuid62::parse_uuid(actual),
        crate::uuid62::parse_uuid(expected),
    ) {
        (Some(a), Some(b)) => a == b,
        _ => false,
    }
}

/// Reports whether `notice` can affect a stream configured with `watch`,
/// as the TypeScript and Go runtimes decide it: path parameter filters are
/// ANDed; an `@audience` table's watch is not narrowed by the caller; and
/// caller filters are ORed, bypassed by `override_permission`, and match
/// nothing for a caller with no principal. A filter whose column the notice
/// does not carry matches, so a notice without `by` wakes the stream. A
/// notice holds a UUID key or column hyphenated, and matches a parameter or
/// subject that names the same UUID in base62 (#1078).
pub fn matches_watch(
    watch: &SubscriptionWatch,
    notice: &SubscriptionNotice,
    path_params: &BTreeMap<String, String>,
    caller: &SubscriptionCaller,
) -> bool {
    if notice.table != watch.sql_table && notice.table != watch.table {
        return false;
    }
    if let Some(key_param) = watch.key {
        if !notice.key.is_empty() {
            if let Some(expected) = path_params.get(key_param) {
                if !expected.is_empty() && !same_notice_value(&notice.key, expected) {
                    return false;
                }
            }
        }
    }
    if watch.by.is_empty() {
        return true;
    }

    // Parent path parameter filters are ANDed.
    for filter in watch.by {
        let Some(param_name) = filter.param else {
            continue;
        };
        let Some(expected) = path_params.get(param_name) else {
            continue;
        };
        if expected.is_empty() {
            continue;
        }
        if let Some(actual) = notice.by.as_ref().and_then(|by| by.get(filter.column)) {
            if !same_notice_value(actual, expected) {
                return false;
            }
        }
    }

    // An @audience table's notices are never skipped by the caller alone:
    // removing a caller from the audience must still send a `gone` (#927).
    if watch.audience_scoped {
        return true;
    }

    // Caller row-rule filters are ORed, and bypassed when the caller holds
    // the override permission.
    let mut caller_filters = watch.by.iter().filter(|f| f.param.is_none()).peekable();
    if caller_filters.peek().is_none() {
        return true;
    }
    // A share link is nobody a row could name (#1360).
    let principal = caller.principal.as_ref();
    let Some(principal) = principal.filter(|p| !p.subject.is_empty() && !p.is_link()) else {
        return false;
    };
    if let Some(override_perm) = watch.override_permission {
        if has_any_permission(&caller.permissions, &[override_perm.to_owned()]) {
            return true;
        }
    }
    for filter in caller_filters {
        let Some(actual) = notice.by.as_ref().and_then(|by| by.get(filter.column)) else {
            // A column the notice does not carry (or carries as null) may
            // hold the caller: run the read, whose row rules decide.
            return true;
        };
        if same_notice_value(actual, &principal.subject) {
            return true;
        }
    }
    false
}

/// `value` as canonical JSON in the ECMAScript profile
/// ([`crate::mcp::canonical_json`]), which the TypeScript runtime's
/// `canonicalJson` and the Go runtime's `canonicaljson.JS` write too, so a
/// result hashes alike in every runtime and a client that reconnects to
/// another is not sent a result it holds.
pub fn canonical_json(value: &Value) -> String {
    crate::mcp::canonical_json(value)
}

/// Computes the 64-bit FNV-1a hex digest over UTF-16 code units of
/// [`canonical_json`], matching TypeScript `hashResult` and Go `HashResult`.
pub fn hash_result(value: &Value) -> String {
    let canonical = canonical_json(value);
    let mut h: u64 = 0xcbf2_9ce4_8422_2325;
    // Each UTF-16 unit's low byte, then its high byte when it is above
    // 0xff, as TypeScript's and Go's hashes read them.
    for unit in canonical.encode_utf16() {
        h ^= u64::from(unit & 0xff);
        h = h.wrapping_mul(0x0100_0000_01b3);
        if unit > 0xff {
            h ^= u64::from(unit >> 8);
            h = h.wrapping_mul(0x0100_0000_01b3);
        }
    }
    format!("{h:016x}")
}

/// Parses a `Last-Event-ID` header in `<seq>:<16-hex>` format.
pub fn parse_last_event_id(raw: Option<&str>) -> Option<(u64, String)> {
    let trimmed = raw?.trim();
    let (seq_str, hash) = trimmed.split_once(':')?;
    if seq_str.is_empty() || !seq_str.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    if hash.len() != 16 || !hash.bytes().all(|b| b.is_ascii_hexdigit()) {
        return None;
    }
    let seq: u64 = seq_str.parse().ok()?;
    Some((seq, hash.to_ascii_lowercase()))
}

/// Converts an [`ApiError`] into a client-safe [`SubscriptionErrorEvent`].
pub fn error_event_from_api_error(err: &ApiError) -> SubscriptionErrorEvent {
    let status = err.status.as_u16();
    let code = if err.code.is_empty() {
        status_code_name(err.status).to_owned()
    } else {
        err.code.clone()
    };
    let message = if err.message.is_empty() {
        crate::status_title(err.status).to_owned()
    } else {
        err.message.clone()
    };
    SubscriptionErrorEvent {
        status,
        code,
        message,
    }
}

/// Extracts either the unwrapped `data` JSON payload (on 2xx) or a
/// [`SubscriptionErrorEvent`] (on 4xx/5xx) from a generated `run_*` response.
pub fn extract_subscription_payload(
    response: http::Response<Bytes>,
) -> Result<Value, SubscriptionErrorEvent> {
    let status = response.status();
    let body = response.into_body();
    if status.is_success() {
        if body.is_empty() {
            return Ok(Value::Null);
        }
        let parsed: Value = serde_json::from_slice(&body).map_err(|_| SubscriptionErrorEvent {
            status: StatusCode::INTERNAL_SERVER_ERROR.as_u16(),
            code: "internal_error".to_owned(),
            message: "Failed to encode subscription payload".to_owned(),
        })?;
        if let Value::Object(mut obj) = parsed {
            if let Some(data) = obj.remove("data") {
                return Ok(data);
            }
            return Ok(Value::Object(obj));
        }
        return Ok(parsed);
    }

    let mut code = status_code_name(status).to_owned();
    let mut message = crate::status_title(status).to_owned();
    if let Ok(Value::Object(obj)) = serde_json::from_slice::<Value>(&body) {
        if let Some(c) = obj.get("code").and_then(Value::as_str) {
            if !c.is_empty() {
                code = c.to_owned();
            }
        }
        if let Some(m) = obj
            .get("detail")
            .or_else(|| obj.get("message"))
            .or_else(|| obj.get("title"))
            .and_then(Value::as_str)
        {
            if !m.is_empty() {
                message = m.to_owned();
            }
        }
    }
    Err(SubscriptionErrorEvent {
        status: status.as_u16(),
        code,
        message,
    })
}

#[cfg(feature = "server")]
mod server_impl {
    use std::convert::Infallible;
    use std::future::Future;
    use std::pin::Pin;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Arc;
    use std::task::{Context, Poll};
    use std::time::Duration;

    use axum::response::sse::{Event, Sse};
    use axum::response::{IntoResponse, Response};
    use futures_core::Stream;
    use http::header::{HeaderName, CACHE_CONTROL};
    use http::{HeaderMap, HeaderValue};
    use serde_json::{json, Value};
    use tokio::sync::Notify;
    use tokio::time::Instant;

    use super::{
        hash_result, matches_watch, now_unix_millis, parse_last_event_id,
        parse_subscription_notice, CloseGuard, DeltaState, OperationSubscribable, PublishGuard,
        SlotGuard, SubscribableMode, SubscriptionCaller, SubscriptionErrorEvent, SubscriptionFrame,
        SubscriptionGuard, SubscriptionHub, DEFAULT_MAX_QUEUE_BYTES, DEFAULT_MAX_QUEUE_FRAMES,
    };
    use crate::memorystore::{MemoryStore, Ref, Subscription};
    use crate::subscribe_outbound::{outbound_queue, OutboundReceiver, OutboundSender, PushError};
    use crate::{error_response, ApiError};

    /// Boxed async re-auth callback run before every refresh tick.
    pub type RecheckAuthFn = Box<
        dyn Fn() -> Pin<
                Box<dyn Future<Output = Result<SubscriptionCaller, SubscriptionErrorEvent>> + Send>,
            > + Send
            + Sync,
    >;

    /// Boxed async execution callback returning the view JSON value to emit.
    pub type RunReadFn = Box<
        dyn Fn(
                SubscriptionCaller,
            )
                -> Pin<Box<dyn Future<Output = Result<Value, SubscriptionErrorEvent>> + Send>>
            + Send
            + Sync,
    >;

    /// Inputs for [`serve_subscription`].
    pub struct ServeSubscriptionParams {
        pub config: OperationSubscribable,
        pub hub: SubscriptionHub,
        pub path_params: std::collections::BTreeMap<String, String>,
        pub caller: SubscriptionCaller,
        pub last_event_id: Option<String>,
        pub recheck_auth: Option<RecheckAuthFn>,
        pub run: RunReadFn,
    }

    /// Additional runtime options for [`serve_subscription_with_options`] (#927).
    ///
    /// A stream holds at most `max_queue_frames` frames and
    /// `max_queue_bytes` bytes its client has not read yet, as the
    /// TypeScript and Go runtimes' do. A stream past either ends with
    /// `closed("slow_consumer")`, sent after the frames still queued are
    /// dropped.
    #[derive(Clone)]
    pub struct ServeSubscriptionOptions {
        pub sub_id: Option<String>,
        pub scope_id: String,
        pub max_queue_frames: usize,
        pub max_queue_bytes: usize,
        pub now_ms: Option<Arc<dyn Fn() -> i64 + Send + Sync>>,
    }

    impl Default for ServeSubscriptionOptions {
        fn default() -> Self {
            Self {
                sub_id: None,
                scope_id: String::new(),
                max_queue_frames: DEFAULT_MAX_QUEUE_FRAMES,
                max_queue_bytes: DEFAULT_MAX_QUEUE_BYTES,
                now_ms: None,
            }
        }
    }

    /// The SSE body: the frames of the stream's queue.
    struct QueuedEventStream {
        rx: OutboundReceiver<Event>,
    }

    impl Stream for QueuedEventStream {
        type Item = Result<Event, Infallible>;

        fn poll_next(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
            self.rx.poll_recv(cx).map(|event| event.map(Ok))
        }
    }

    /// One SSE frame and the bytes it takes on the wire, near enough for
    /// the queue's byte limit.
    fn sse_frame(event: &str, id: Option<String>, data: String) -> (Event, usize) {
        let size = event.len() + id.as_ref().map_or(0, String::len) + data.len() + 24;
        let mut frame = Event::default().event(event).data(data);
        if let Some(id) = id {
            frame = frame.id(id);
        }
        (frame, size)
    }

    /// Bridges a [`MemoryStore`] pub/sub channel into `hub` with local-echo deduplication (#927).
    pub struct MemoryStoreSubscriptionBridge {
        _pub_guard: PublishGuard,
        sub: Option<Subscription>,
    }

    impl MemoryStoreSubscriptionBridge {
        pub async fn close(mut self) {
            if let Some(sub) = self.sub.take() {
                sub.unsubscribe();
            }
        }
    }

    /// Attaches a [`MemoryStore`] channel to `hub` for cross-replica notice
    /// fan-out (#927); a generated server attaches each database's hub to
    /// [`super::subscription_changes_ref`] of the database (#696).
    pub async fn attach_memory_store_subscriptions(
        store: Arc<dyn MemoryStore>,
        channel: Ref,
        hub: SubscriptionHub,
    ) -> MemoryStoreSubscriptionBridge {
        let store_pub = Arc::clone(&store);
        let ch_pub = channel.clone();
        let pub_guard = hub.on_publish(Arc::new(move |notice| {
            if !store_pub.available() {
                return;
            }
            if let Ok(encoded) = serde_json::to_vec(notice) {
                let store = Arc::clone(&store_pub);
                let ch = ch_pub.clone();
                tokio::spawn(async move {
                    let _ = store.publish(&ch, &encoded).await;
                });
            }
        }));

        // Subscribes whether or not the store is up yet, since a store that
        // is connecting subscribes once it is (D75); a notice the hub hears
        // while the store is down reaches this replica alone. A disabled
        // store refuses, and the hub keeps to its own replica.
        let hub_sub = hub.clone();
        let handler = Arc::new(move |data: &[u8]| {
            if let Ok(text) = std::str::from_utf8(data) {
                if let Some(notice) = parse_subscription_notice(text) {
                    hub_sub.notify(notice);
                }
            }
        });
        let sub = store.subscribe(&channel, handler).await.ok();

        MemoryStoreSubscriptionBridge {
            _pub_guard: pub_guard,
            sub,
        }
    }

    /// Serves one `@subscribable` GET request as an SSE stream (#696, #927).
    pub fn serve_subscription(params: ServeSubscriptionParams) -> Response {
        serve_subscription_with_options(params, ServeSubscriptionOptions::default())
    }

    /// Serves one `@subscribable` GET request with explicit queue/subId/clock options (#927).
    pub fn serve_subscription_with_options(
        params: ServeSubscriptionParams,
        options: ServeSubscriptionOptions,
    ) -> Response {
        let max_streams = params.config.effective_max_streams_per_caller();
        let caller_key = if params.caller.id.is_empty() {
            "anonymous".to_owned()
        } else {
            params.caller.id.clone()
        };
        let Some(slot_guard) = params.hub.acquire_slot(&caller_key, max_streams) else {
            return error_response(ApiError::too_many_requests(
                "Too many active subscription streams for this caller.",
            ))
            .into_response();
        };

        let (tx, rx) = outbound_queue::<Event>(
            options.max_queue_frames.max(1),
            options.max_queue_bytes.max(256),
        );
        tokio::spawn(run_stream_loop(params, options, slot_guard, tx));

        let mut response = Sse::new(QueuedEventStream { rx }).into_response();
        let headers: &mut HeaderMap = response.headers_mut();
        headers.insert(
            CACHE_CONTROL,
            HeaderValue::from_static("no-cache, no-transform"),
        );
        headers.insert(
            HeaderName::from_static("x-accel-buffering"),
            HeaderValue::from_static("no"),
        );
        response
    }

    struct StreamRuntime {
        config: OperationSubscribable,
        output: SseOutput,
        now_ms: Arc<dyn Fn() -> i64 + Send + Sync>,
        recheck_auth: Option<RecheckAuthFn>,
        run: RunReadFn,
        caller: Arc<std::sync::Mutex<SubscriptionCaller>>,
        seq: u64,
        last_hash: Option<String>,
        delta: DeltaState,
    }

    struct SseOutput {
        tx: OutboundSender<Event>,
        sub_id: String,
    }

    impl SseOutput {
        /// Queues one frame. A client that fell behind gets
        /// `closed("slow_consumer")` in place of the frames it had not
        /// read, and the stream ends (#927).
        fn send(&self, event: &str, id: Option<String>, data: String) -> bool {
            let (frame, size) = sse_frame(event, id, data);
            match self.tx.push(frame, size) {
                Ok(()) => true,
                Err(PushError::Full) => {
                    self.tx.close_with([sse_frame(
                        "closed",
                        None,
                        json!({"subId": self.sub_id, "code": "slow_consumer"}).to_string(),
                    )]);
                    false
                }
                Err(PushError::Closed) => false,
            }
        }

        /// Queues the frame that ends the stream, past the queue's limits.
        fn send_terminal(&self, event: &str, data: String) {
            let (frame, size) = sse_frame(event, None, data);
            let _ = self.tx.push_terminal(frame, size);
        }

        /// SSE carries the frame type in the event name and repeats a
        /// cursor, when present, as the Last-Event-ID.
        fn send_delta(&self, frame: SubscriptionFrame) -> bool {
            let (event, id, data) = match frame {
                SubscriptionFrame::Reset { sub_id, reason } => {
                    ("reset", None, json!({"subId": sub_id, "reason": reason}))
                }
                SubscriptionFrame::Item {
                    sub_id,
                    cursor,
                    data,
                } => {
                    let data = json!({"subId": sub_id, "cursor": cursor, "data": data});
                    ("item", Some(cursor), data)
                }
                SubscriptionFrame::Gone { sub_id, cursor, id } => {
                    let data = json!({"subId": sub_id, "cursor": cursor, "id": id});
                    ("gone", Some(cursor), data)
                }
                SubscriptionFrame::Eose { sub_id, cursor } => {
                    let data = json!({"subId": sub_id, "cursor": cursor});
                    ("eose", Some(cursor), data)
                }
                _ => unreachable!("only delta updates are sent here"),
            };
            self.send(event, id, data.to_string())
        }

        fn close_stream(&self, is_delta: bool, code: &str) {
            if is_delta {
                self.send_terminal(
                    "closed",
                    json!({"subId": self.sub_id, "code": code}).to_string(),
                );
            } else {
                self.send_terminal("reconnect", "{}".to_owned());
            }
        }

        fn close_delta(&self, err: SubscriptionErrorEvent) {
            self.send_terminal(
                "closed",
                json!({
                    "subId": self.sub_id,
                    "code": err.code,
                    "status": err.status,
                    "message": err.message,
                })
                .to_string(),
            );
        }
    }

    impl StreamRuntime {
        async fn execute_tick(&mut self, is_initial: bool) -> bool {
            if self.config.mode == SubscribableMode::Delta {
                self.execute_delta(is_initial).await
            } else {
                self.execute_snapshot(is_initial).await
            }
        }

        async fn execute_delta(&mut self, is_backfill: bool) -> bool {
            if !is_backfill {
                if let Some(recheck) = self.recheck_auth.as_ref() {
                    match recheck().await {
                        Ok(updated_caller) => {
                            if let Ok(mut guard) = self.caller.lock() {
                                *guard = updated_caller;
                            }
                        }
                        Err(err) => {
                            self.output.close_delta(err);
                            return false;
                        }
                    }
                }
            }
            let result = self
                .delta
                .execute(
                    &self.output.sub_id,
                    &self.config,
                    is_backfill,
                    || (self.now_ms)(),
                    || {
                        let caller = self.caller.lock().map(|g| g.clone()).unwrap_or_default();
                        (self.run)(caller)
                    },
                    |frame| self.output.send_delta(frame),
                )
                .await;
            match result {
                Ok(open) => open,
                Err(err) => {
                    self.output.close_delta(err);
                    false
                }
            }
        }

        async fn execute_snapshot(&mut self, is_initial: bool) -> bool {
            if !is_initial {
                if let Some(recheck) = self.recheck_auth.as_ref() {
                    match recheck().await {
                        Ok(updated_caller) => {
                            if let Ok(mut guard) = self.caller.lock() {
                                *guard = updated_caller;
                            }
                        }
                        Err(err) => {
                            self.send_error(&err);
                            return false;
                        }
                    }
                }
            }
            let current_caller = self.caller.lock().map(|g| g.clone()).unwrap_or_default();
            let result = match (self.run)(current_caller).await {
                Ok(val) => val,
                Err(err) => {
                    self.send_error(&err);
                    return false;
                }
            };
            let hash = hash_result(&result);
            if self.last_hash.as_deref() == Some(hash.as_str()) {
                return true;
            }
            self.last_hash = Some(hash.clone());
            self.seq += 1;
            let payload = serde_json::to_string(&result).unwrap_or_else(|_| "null".to_owned());
            self.output
                .send("data", Some(format!("{}:{hash}", self.seq)), payload)
        }

        /// Queues a snapshot stream's terminal `event: error`.
        fn send_error(&self, err: &SubscriptionErrorEvent) {
            let data = serde_json::to_string(err).unwrap_or_else(|_| {
                r#"{"status":500,"code":"internal_error","message":"An unexpected error occurred"}"#
                    .to_owned()
            });
            self.output.send_terminal("error", data);
        }
    }

    /// Queues the behavior signal `notice` carries, if any, for the stream
    /// to send as it is (#697, #1169), and reports whether it is
    /// ephemeral: one that is runs no read, as the TypeScript runtime sends
    /// it.
    fn queue_signal(
        notice: Option<&super::SubscriptionNotice>,
        signals: &std::sync::Mutex<Vec<String>>,
    ) -> bool {
        let Some(signal) = notice.and_then(|n| n.signal.as_ref()) else {
            return false;
        };
        if let (Ok(payload), Ok(mut pending)) = (serde_json::to_string(signal), signals.lock()) {
            pending.push(payload);
        }
        signal.ephemeral
    }

    /// Sends the stream the signals queued for it, in the order they were
    /// heard: false once the client has gone.
    fn send_signals(rt: &StreamRuntime, signals: &std::sync::Mutex<Vec<String>>) -> bool {
        let pending: Vec<String> = signals
            .lock()
            .map(|mut pending| std::mem::take(&mut *pending))
            .unwrap_or_default();
        pending
            .into_iter()
            .all(|payload| rt.output.send("signal", None, payload))
    }

    async fn run_stream_loop(
        params: ServeSubscriptionParams,
        options: ServeSubscriptionOptions,
        _slot_guard: SlotGuard,
        tx: OutboundSender<Event>,
    ) {
        let parsed_resume = parse_last_event_id(params.last_event_id.as_deref());
        let (init_seq, init_hash) = match parsed_resume {
            Some((seq, hash)) => (seq, Some(hash)),
            None => (0, None),
        };
        let is_delta = params.config.mode == SubscribableMode::Delta;
        let sub_id = options.sub_id.unwrap_or_else(|| "sub-1".to_owned());
        let now_ms = options.now_ms.unwrap_or_else(|| Arc::new(now_unix_millis));
        let shared_caller = Arc::new(std::sync::Mutex::new(params.caller));
        let path_params = Arc::new(params.path_params);

        let dirty = Arc::new(AtomicBool::new(false));
        let wakeup = Arc::new(Notify::new());
        let hub_closed = Arc::new(AtomicBool::new(false));
        // The behavior signals the hub handed the stream (#697, #1169),
        // which the loop sends, in the order it heard them, before the run
        // they may ask for.
        let signals: Arc<std::sync::Mutex<Vec<String>>> = Arc::default();

        // Step 2: Register in SubscriptionHub BEFORE executing backfill (#927).
        let _sub_guard: SubscriptionGuard = {
            let dirty = Arc::clone(&dirty);
            let wakeup = Arc::clone(&wakeup);
            let signals = Arc::clone(&signals);
            let watches = params.config.watches;
            let path_params = Arc::clone(&path_params);
            let caller = Arc::clone(&shared_caller);
            let mut table_names: Vec<&str> = Vec::new();
            for w in watches {
                if !table_names.contains(&w.sql_table) {
                    table_names.push(w.sql_table);
                }
                if !table_names.contains(&w.table) {
                    table_names.push(w.table);
                }
            }
            params.hub.register(
                &table_names,
                &options.scope_id,
                Arc::new(move |notice_opt| {
                    let matched = match notice_opt {
                        None => true,
                        Some(notice) => {
                            let caller_snapshot =
                                caller.lock().map(|g| g.clone()).unwrap_or_default();
                            watches
                                .iter()
                                .any(|w| matches_watch(w, notice, &path_params, &caller_snapshot))
                        }
                    };
                    if !matched {
                        return;
                    }
                    if queue_signal(notice_opt, &signals) {
                        wakeup.notify_one();
                        return;
                    }
                    dirty.store(true, Ordering::Release);
                    wakeup.notify_one();
                }),
            )
        };

        let _close_guard: CloseGuard = {
            let hub_closed = Arc::clone(&hub_closed);
            let wakeup = Arc::clone(&wakeup);
            params.hub.on_close(Arc::new(move || {
                hub_closed.store(true, Ordering::Release);
                wakeup.notify_one();
            }))
        };

        let mut rt = StreamRuntime {
            config: params.config,
            output: SseOutput { sub_id, tx },
            now_ms,
            recheck_auth: params.recheck_auth,
            run: params.run,
            caller: shared_caller,
            seq: init_seq,
            last_hash: init_hash,
            delta: DeltaState::new(params.last_event_id.unwrap_or_default(), init_seq),
        };

        if hub_closed.load(Ordering::Acquire) {
            rt.output.close_stream(is_delta, "server_draining");
            return;
        }

        let min_interval = Duration::from_millis(rt.config.effective_min_interval_ms());
        let lifetime = Duration::from_secs(rt.config.effective_max_lifetime_seconds());
        let deadline = Instant::now() + lifetime;

        // Step 3: Execute backfill AFTER registering listener (#927).
        if !rt.execute_tick(true).await {
            return;
        }
        let mut last_run = Instant::now();

        // Step 4: Drain notices buffered during Step 3 immediately before live loop (#927).
        if dirty.swap(false, Ordering::AcqRel) {
            if !rt.execute_tick(false).await {
                return;
            }
            last_run = Instant::now();
        }

        // The run on the clock (#1053): each run moves `last_run`, so the
        // clock asks for a run only on a stream whose last run is a whole
        // interval old, and asks as a notice does, by marking it dirty.
        let rerun_interval = rt.config.effective_rerun_interval();

        loop {
            if hub_closed.load(Ordering::Acquire) {
                rt.output.close_stream(is_delta, "server_draining");
                return;
            }
            if Instant::now() >= deadline {
                rt.output.close_stream(is_delta, "max_lifetime");
                return;
            }
            if !send_signals(&rt, &signals) {
                return;
            }
            let rerun_at = rerun_interval.map(|interval| last_run + interval);
            if take_run_request(&dirty, rerun_at) {
                if !min_interval.is_zero() {
                    let next_allowed = last_run + min_interval;
                    let now = Instant::now();
                    if next_allowed > now {
                        let wait_until = next_allowed.min(deadline);
                        tokio::select! {
                            () = rt.output.tx.closed() => return,
                            () = tokio::time::sleep_until(wait_until) => {}
                        }
                        if hub_closed.load(Ordering::Acquire) {
                            rt.output.close_stream(is_delta, "server_draining");
                            return;
                        }
                        if Instant::now() >= deadline {
                            rt.output.close_stream(is_delta, "max_lifetime");
                            return;
                        }
                        dirty.store(false, Ordering::Release);
                    }
                }
                if !rt.execute_tick(false).await {
                    return;
                }
                last_run = Instant::now();
                continue;
            }

            tokio::select! {
                () = rt.output.tx.closed() => return,
                () = tokio::time::sleep_until(deadline) => {
                    rt.output.close_stream(is_delta, "max_lifetime");
                    return;
                }
                () = sleep_until_rerun(rerun_at) => {}
                () = wakeup.notified() => {}
            }
        }
    }

    /// Takes a stream's request for a run: a notice's, which `dirty` holds,
    /// or the clock's, when its rerun interval has passed since its last
    /// run (#1053).
    pub(crate) fn take_run_request(dirty: &AtomicBool, rerun_at: Option<Instant>) -> bool {
        let noticed = dirty.swap(false, Ordering::AcqRel);
        noticed || rerun_at.is_some_and(|at| Instant::now() >= at)
    }

    /// Waits for a stream's next run on the clock (#1053), and for ever on
    /// a stream with no rerun interval.
    pub(crate) async fn sleep_until_rerun(at: Option<Instant>) {
        match at {
            Some(at) => tokio::time::sleep_until(at).await,
            None => std::future::pending().await,
        }
    }
}

#[cfg(feature = "server")]
pub use server_impl::{
    attach_memory_store_subscriptions, serve_subscription, serve_subscription_with_options,
    MemoryStoreSubscriptionBridge, RecheckAuthFn, RunReadFn, ServeSubscriptionOptions,
    ServeSubscriptionParams,
};
#[cfg(feature = "server")]
pub(crate) use server_impl::{sleep_until_rerun, take_run_request};

#[cfg(feature = "postgres")]
mod postgres_impl {
    use std::time::Duration;

    use tokio::sync::Mutex;

    use super::{parse_subscription_notice, SubscriptionHub, SUBSCRIPTION_CHANNEL};
    use crate::postgres::{listen_channel, ConnectOptions};
    use crate::stackconfig::Database;
    use crate::CancellationToken;

    /// Configuration for [`spawn_postgres_subscription_listener_with`].
    #[derive(Clone)]
    pub struct PostgresSubscriptionOptions {
        pub channel: String,
        pub connect_options: ConnectOptions,
        pub initial_backoff: Duration,
        pub max_backoff: Duration,
    }

    impl Default for PostgresSubscriptionOptions {
        fn default() -> Self {
            Self {
                channel: SUBSCRIPTION_CHANNEL.to_owned(),
                connect_options: ConnectOptions::default(),
                initial_backoff: Duration::from_millis(500),
                max_backoff: Duration::from_secs(30),
            }
        }
    }

    /// Background Postgres `LISTEN` task feeding a [`SubscriptionHub`].
    pub struct PostgresSubscriptionListener {
        cancel: CancellationToken,
        handle: Mutex<Option<tokio::task::JoinHandle<()>>>,
    }

    impl PostgresSubscriptionListener {
        /// Stops the background `LISTEN` loop cleanly.
        pub async fn close(&self) {
            self.cancel.cancel();
            let handle = self.handle.lock().await.take();
            if let Some(h) = handle {
                let _ = h.await;
            }
        }
    }

    /// Spawns a dedicated-connection Postgres `LISTEN` loop feeding `hub`.
    pub fn spawn_postgres_subscription_listener(
        db: Database,
        hub: SubscriptionHub,
    ) -> PostgresSubscriptionListener {
        spawn_postgres_subscription_listener_with(db, hub, PostgresSubscriptionOptions::default())
    }

    /// [`spawn_postgres_subscription_listener`] with custom options.
    pub fn spawn_postgres_subscription_listener_with(
        db: Database,
        hub: SubscriptionHub,
        options: PostgresSubscriptionOptions,
    ) -> PostgresSubscriptionListener {
        let cancel = CancellationToken::new();
        let stop = cancel.clone();
        let handle = tokio::spawn(async move {
            let mut backoff = options.initial_backoff;
            let mut connected_once = false;
            loop {
                if stop.is_cancelled() {
                    break;
                }
                let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel::<String>();
                let (ready_tx, ready_rx) = tokio::sync::oneshot::channel::<()>();
                let hub_fanout = hub.clone();
                let fanout = tokio::spawn(async move {
                    while let Some(payload) = rx.recv().await {
                        if let Some(notice) = parse_subscription_notice(&payload) {
                            hub_fanout.notify(notice);
                        }
                    }
                });

                let hub_reconnect = hub.clone();
                let was_connected = connected_once;
                let ready_watch = tokio::spawn(async move {
                    if ready_rx.await.is_ok() {
                        if was_connected {
                            hub_reconnect.notify_all();
                        }
                        true
                    } else {
                        false
                    }
                });

                let res = listen_channel(
                    &db,
                    &options.connect_options,
                    &options.channel,
                    tx,
                    ready_tx,
                    stop.clone(),
                )
                .await;
                let _ = fanout.await;
                let became_ready = ready_watch.await.unwrap_or(false);
                if became_ready {
                    connected_once = true;
                    backoff = options.initial_backoff;
                }

                if stop.is_cancelled() {
                    break;
                }
                if let Err(err) = res {
                    tracing::warn!(error = %err, "postgres subscription listener disconnected");
                }
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = tokio::time::sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(options.max_backoff);
            }
        });
        PostgresSubscriptionListener {
            cancel,
            handle: Mutex::new(Some(handle)),
        }
    }
}

#[cfg(feature = "postgres")]
pub use postgres_impl::{
    spawn_postgres_subscription_listener, spawn_postgres_subscription_listener_with,
    PostgresSubscriptionListener, PostgresSubscriptionOptions,
};

#[cfg(feature = "sqlite")]
mod sqlite_impl {
    use std::sync::Arc;

    use tokio::sync::Mutex;

    use super::SubscriptionHub;
    use crate::worker::Wake;
    use crate::CancellationToken;

    /// Background task forwarding SQLite commit wakes to a [`SubscriptionHub`].
    pub struct SqliteSubscriptionBridge {
        cancel: CancellationToken,
        handle: Mutex<Option<tokio::task::JoinHandle<()>>>,
    }

    impl SqliteSubscriptionBridge {
        /// Stops the SQLite subscription bridge cleanly.
        pub async fn close(&self) {
            self.cancel.cancel();
            let handle = self.handle.lock().await.take();
            if let Some(h) = handle {
                let _ = h.await;
            }
        }
    }

    /// Spawns a bridge listening to `orm::sqlite::Database::wake()` commits and
    /// triggering re-evaluation on `hub`.
    pub fn spawn_sqlite_subscription_bridge(
        wake: Arc<Wake>,
        hub: SubscriptionHub,
    ) -> SqliteSubscriptionBridge {
        let cancel = CancellationToken::new();
        let stop = cancel.clone();
        let handle = tokio::spawn(async move {
            let mut seen = wake.seen();
            loop {
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = wake.woken(seen) => {
                        seen = wake.seen();
                        hub.notify_all();
                    }
                }
            }
        });
        SqliteSubscriptionBridge {
            cancel,
            handle: Mutex::new(Some(handle)),
        }
    }
}

#[cfg(feature = "sqlite")]
pub use sqlite_impl::{spawn_sqlite_subscription_bridge, SqliteSubscriptionBridge};

#[cfg(test)]
mod tests {
    use super::*;
    use http::HeaderValue;
    use serde_json::json;

    #[test]
    fn delta_cursor_expiration_uses_the_whole_timestamp() {
        // The cutoff is exactly 1970-01-02T00:00:00.500Z.
        let expired = |cursor| is_delta_cursor_expired(cursor, 60, 86_460_500);
        assert!(!expired("1970-01-02T00:00:00.5Z|a"));
        assert!(expired("1970-01-02T00:00:00.499999999Z|a"));
        assert!(expired("1970-01-02T05:30:00.499+05:30|b"));
        assert!(!expired("1970-01-01T22:30:00.500-01:30|c"));
        for invalid in [
            "1970-01-01T00:00:00Zjunk|d",
            "1970-01-01T00:00:00.250+01:00junk|e",
            "1970-01-01T00:00:00.250|f",
            "1970-01-01T00:00:00+0100|g",
            "1970-01-01 00:00:00Z|h",
        ] {
            assert!(!expired(invalid), "{invalid}");
        }
    }

    #[test]
    fn accepts_event_stream_header_parsing() {
        let mut h = HeaderMap::new();
        assert!(!accepts_event_stream(&h));

        h.insert(
            http::header::ACCEPT,
            HeaderValue::from_static("application/json"),
        );
        assert!(!accepts_event_stream(&h));

        h.insert(
            http::header::ACCEPT,
            HeaderValue::from_static("text/event-stream"),
        );
        assert!(accepts_event_stream(&h));

        h.insert(
            http::header::ACCEPT,
            HeaderValue::from_static("application/json, TEXT/EVENT-STREAM;q=0.5"),
        );
        assert!(accepts_event_stream(&h));

        h.insert(
            http::header::ACCEPT,
            HeaderValue::from_static("text/event-stream;q=0"),
        );
        assert!(!accepts_event_stream(&h));
    }

    /// A caller as a request's principal makes it.
    fn user_caller(subject: &str, permissions: &[&str]) -> SubscriptionCaller {
        let principal = Principal {
            subject: subject.to_owned(),
            permissions: permissions.iter().map(|p| (*p).to_owned()).collect(),
            ..Default::default()
        };
        SubscriptionCaller::from_request(Some(&principal), None, "")
    }

    /// Caller filters as the TypeScript and Go runtimes apply them: ORed,
    /// bypassed by the override permission (which still keeps the path's
    /// filters), and matching nothing for a caller with no principal.
    #[test]
    fn watch_caller_filters_are_ored_and_need_a_principal() {
        static BY: &[SubscriptionWatchFilter] = &[
            SubscriptionWatchFilter {
                column: "team_id",
                param: Some("teamId"),
            },
            SubscriptionWatchFilter {
                column: "customer_id",
                param: None,
            },
            SubscriptionWatchFilter {
                column: "assignee_id",
                param: None,
            },
        ];
        let watch = SubscriptionWatch {
            table: "Order",
            sql_table: "order",
            key: Some("id"),
            by: BY,
            override_permission: Some("orders.admin"),
            audience_scoped: false,
        };
        let params: BTreeMap<String, String> = [
            ("teamId".to_owned(), "t-1".to_owned()),
            ("id".to_owned(), "o-1".to_owned()),
        ]
        .into_iter()
        .collect();
        let notice = |team: &str, customer: &str, assignee: &str| {
            parse_subscription_notice(&format!(
                r#"{{"table":"order","key":"o-1","by":{{"team_id":"{team}","customer_id":"{customer}","assignee_id":"{assignee}"}}}}"#
            ))
            .expect("valid notice")
        };
        let user = user_caller("u-1", &["orders.read"]);
        let admin = user_caller("admin-1", &["orders.read", "orders.admin"]);

        // Either caller column may hold the caller.
        assert!(matches_watch(
            &watch,
            &notice("t-1", "u-1", "u-2"),
            &params,
            &user
        ));
        assert!(matches_watch(
            &watch,
            &notice("t-1", "u-2", "u-1"),
            &params,
            &user
        ));
        // Neither does.
        assert!(!matches_watch(
            &watch,
            &notice("t-1", "u-2", "u-3"),
            &params,
            &user
        ));
        // The path's filter is ANDed with them.
        assert!(!matches_watch(
            &watch,
            &notice("t-2", "u-1", "u-2"),
            &params,
            &user
        ));
        // The override bypasses the caller filters but not the path's.
        assert!(matches_watch(
            &watch,
            &notice("t-1", "u-2", "u-3"),
            &params,
            &admin
        ));
        assert!(!matches_watch(
            &watch,
            &notice("t-2", "u-2", "u-3"),
            &params,
            &admin
        ));

        // A caller with no principal, anonymous or a service, matches no
        // notice a caller filter narrows, even one whose columns hold its id.
        for nobody in [
            SubscriptionCaller::from_request(None, None, ""),
            SubscriptionCaller::from_request(None, None, "203.0.113.9"),
            // Nor a share link with nobody signed in (#1360).
            SubscriptionCaller::from_request(Some(&Principal::share_link("u-1")), None, "::1"),
            SubscriptionCaller {
                id: "u-1".to_owned(),
                ..Default::default()
            },
        ] {
            assert!(!matches_watch(
                &watch,
                &notice("t-1", "u-1", "u-1"),
                &params,
                &nobody
            ));
            assert!(!matches_watch(
                &watch,
                &notice("t-1", "anonymous", "anonymous"),
                &params,
                &nobody
            ));
        }

        // A notice that carries no caller column may hold the caller.
        let bare = SubscriptionNotice {
            table: "order".to_owned(),
            key: "o-1".to_owned(),
            ..Default::default()
        };
        assert!(matches_watch(&watch, &bare, &params, &user));

        // An @audience table's watch is not narrowed by the caller (#927).
        let audience = SubscriptionWatch {
            audience_scoped: true,
            ..watch
        };
        let anonymous = SubscriptionCaller::from_request(None, None, "");
        assert!(matches_watch(
            &audience,
            &notice("t-1", "u-2", "u-3"),
            &params,
            &anonymous
        ));
        assert!(!matches_watch(
            &audience,
            &notice("t-2", "u-2", "u-3"),
            &params,
            &anonymous
        ));
    }

    /// A notice a memory store carries between replicas keeps its signal,
    /// and a malformed one is refused, as parseSubscriptionNotice reads it
    /// (#1169).
    #[test]
    fn parse_notice_keeps_the_signal() {
        let notice = parse_subscription_notice(
            r#"{"table":"note","key":"n-1","origin":"rep-a","signal":{"useId":"Collaborative","name":"presence","data":{"clientId":"tab-b","n":12},"ephemeral":true}}"#,
        )
        .expect("a notice");
        assert_eq!(
            notice.signal,
            Some(SubscriptionSignal {
                use_id: "Collaborative".to_owned(),
                name: "presence".to_owned(),
                data: json!({"clientId": "tab-b", "n": 12}),
                ephemeral: true,
            })
        );
        assert_eq!(
            serde_json::to_value(&notice).unwrap()["signal"],
            json!({"useId": "Collaborative", "name": "presence", "data": {"clientId": "tab-b", "n": 12}, "ephemeral": true})
        );
        let change = parse_subscription_notice(r#"{"table":"note","key":"n-1"}"#).unwrap();
        assert_eq!(change.signal, None);
        for bad in [
            r#"{"table":"note","key":"n-1","signal":"presence"}"#,
            r#"{"table":"note","key":"n-1","signal":null}"#,
            r#"{"table":"note","key":"n-1","signal":{"name":"presence"}}"#,
            r#"{"table":"note","key":"n-1","signal":{"useId":"Collaborative","name":3}}"#,
        ] {
            assert_eq!(parse_subscription_notice(bad), None, "{bad}");
        }
    }

    /// publish_behavior_signals hands the hub a notice per signal on the
    /// row's table and key, carrying the signal, from this replica, as
    /// behaviorSignalHook does; a signal about no row reaches no stream.
    #[test]
    fn publish_behavior_signals_notifies_the_row() {
        let hub = SubscriptionHub::with_replica_id("rep-a");
        let heard: Arc<std::sync::Mutex<Vec<SubscriptionNotice>>> = Arc::default();
        let heard_c = Arc::clone(&heard);
        let _guard = hub.register(
            &["order"],
            "",
            Arc::new(move |notice| {
                if let Some(notice) = notice {
                    heard_c.lock().unwrap().push(notice.clone());
                }
            }),
        );
        let signal = |key: Option<&str>, name: &str, ephemeral: bool| BehaviorSignal {
            table: "order".to_owned(),
            key: key.map(str::to_owned),
            use_id: "Collaborative".to_owned(),
            name: name.to_owned(),
            data: json!({"seq": 1}),
            ephemeral,
        };
        publish_behavior_signals(
            &hub,
            vec![
                signal(Some("ord_1"), "presence", true),
                signal(None, "draftUpdate", false),
                signal(Some("ord_1"), "draftCommitted", false),
            ],
        );
        let heard = heard.lock().unwrap();
        let names: Vec<_> = heard
            .iter()
            .map(|n| n.signal.as_ref().map(|s| (s.name.as_str(), s.ephemeral)))
            .collect();
        assert_eq!(
            names,
            vec![Some(("presence", true)), Some(("draftCommitted", false))]
        );
        assert!(heard.iter().all(|n| n.table == "order"
            && n.key == "ord_1"
            && n.origin.as_deref() == Some("rep-a")));
    }

    #[test]
    fn parse_notice_and_watch_matching() {
        let notice = parse_subscription_notice(
            r#"{"table":"order","key":"ord_1","by":{"customer_id":"cust_1"}}"#,
        )
        .expect("valid notice");
        assert_eq!(notice.table, "order");
        assert_eq!(notice.key, "ord_1");
        assert_eq!(
            notice
                .by
                .as_ref()
                .and_then(|m| m.get("customer_id"))
                .map(String::as_str),
            Some("cust_1")
        );

        assert!(parse_subscription_notice("not json").is_none());
        assert!(parse_subscription_notice(r#"{"table":"","key":"1"}"#).is_none());

        static BY_FILTERS: &[SubscriptionWatchFilter] = &[SubscriptionWatchFilter {
            column: "customer_id",
            param: None,
        }];
        let watch = SubscriptionWatch {
            table: "Order",
            sql_table: "order",
            key: Some("id"),
            by: BY_FILTERS,
            override_permission: Some("orders.admin"),
            audience_scoped: false,
        };

        let mut params = BTreeMap::new();
        params.insert("id".to_owned(), "ord_1".to_owned());

        let owner = user_caller("cust_1", &["orders.read"]);
        assert!(matches_watch(&watch, &notice, &params, &owner));

        let other = user_caller("cust_2", &["orders.read"]);
        assert!(!matches_watch(&watch, &notice, &params, &other));

        let admin = user_caller("cust_2", &["orders.admin"]);
        assert!(matches_watch(&watch, &notice, &params, &admin));

        // Empty notice.key acts as conservative table-level wildcard (SQLite).
        let wildcard = SubscriptionNotice {
            table: "order".to_owned(),
            key: String::new(),
            ..Default::default()
        };
        assert!(matches_watch(&watch, &wildcard, &params, &other));
    }

    /// A notice holds a UUID key or `by` column as the trigger writes it,
    /// `<column>::text`, hyphenated; a client names the row by the id a
    /// response wrote, base62. The two name one row (#1078).
    #[test]
    fn matches_watch_compares_uuid_forms() {
        let order_db = "0b6d4e9a-5f3c-4c2e-9a1b-7d8e9f0a1b2c";
        let team_db = "6a1f2e3d-4c5b-4a69-8877-665544332211";
        let customer_db = "f0e1d2c3-b4a5-4968-8776-655443322110";
        let wire =
            |db: &str| crate::uuid62::uuid_to_base62(crate::uuid62::parse_uuid(db).expect("uuid"));
        let (order, team, customer) = (wire(order_db), wire(team_db), wire(customer_db));

        static KEYED_BY: &[SubscriptionWatchFilter] = &[SubscriptionWatchFilter {
            column: "team_id",
            param: Some("teamId"),
        }];
        let keyed = SubscriptionWatch {
            table: "Order",
            sql_table: "order",
            key: Some("id"),
            by: KEYED_BY,
            override_permission: None,
            audience_scoped: false,
        };
        let notice_of = |key: &str, team_id: &str| SubscriptionNotice {
            table: "order".to_owned(),
            key: key.to_owned(),
            by: Some(
                [("team_id".to_owned(), team_id.to_owned())]
                    .into_iter()
                    .collect(),
            ),
            ..Default::default()
        };
        let anyone = SubscriptionCaller::default();
        for (id, team_id) in [
            (order.clone(), team.clone()),
            (order_db.to_owned(), team_db.to_owned()),
            (order_db.to_uppercase(), team_db.to_uppercase()),
        ] {
            let params: BTreeMap<String, String> =
                [("id".to_owned(), id), ("teamId".to_owned(), team_id)]
                    .into_iter()
                    .collect();
            assert!(matches_watch(
                &keyed,
                &notice_of(order_db, team_db),
                &params,
                &anyone
            ));
        }
        let params: BTreeMap<String, String> = [
            ("id".to_owned(), order.clone()),
            ("teamId".to_owned(), team.clone()),
        ]
        .into_iter()
        .collect();
        assert!(!matches_watch(
            &keyed,
            &notice_of(customer_db, team_db),
            &params,
            &anyone
        ));
        assert!(!matches_watch(
            &keyed,
            &notice_of(order_db, customer_db),
            &params,
            &anyone
        ));

        static OWNER_BY: &[SubscriptionWatchFilter] = &[SubscriptionWatchFilter {
            column: "customer_id",
            param: None,
        }];
        let owned = SubscriptionWatch {
            table: "Order",
            sql_table: "order",
            key: None,
            by: OWNER_BY,
            override_permission: None,
            audience_scoped: false,
        };
        let owner_notice = SubscriptionNotice {
            table: "order".to_owned(),
            key: order_db.to_owned(),
            by: Some(
                [("customer_id".to_owned(), customer_db.to_owned())]
                    .into_iter()
                    .collect(),
            ),
            ..Default::default()
        };
        let owner = user_caller(&customer, &[]);
        let other = user_caller(&team, &[]);
        assert!(matches_watch(
            &owned,
            &owner_notice,
            &BTreeMap::new(),
            &owner
        ));
        assert!(!matches_watch(
            &owned,
            &owner_notice,
            &BTreeMap::new(),
            &other
        ));
    }

    #[test]
    fn canonical_json_hash_and_last_event_id() {
        let a = json!({"b": 1, "a": {"z": true, "m": "hi"}});
        let b = json!({"a": {"m": "hi", "z": true}, "b": 1});
        assert_eq!(canonical_json(&a), canonical_json(&b));
        assert_eq!(hash_result(&a), hash_result(&b));
        assert_eq!(hash_result(&a).len(), 16);
        // The text is the ECMAScript profile's, which the TypeScript and Go
        // runtimes write too: a whole double as an integer, members by
        // their UTF-16 code units, U+2028 as it is.
        assert_eq!(
            canonical_json(&json!({"\u{e000}": 3.0, "\u{1F600}": 1e21, "s": "\u{2028}"})),
            "{\"s\":\"\u{2028}\",\"\u{1F600}\":1e+21,\"\u{e000}\":3}"
        );
        // A number cursor is its text padded to 20 characters, as
        // TypeScript's String(n).padStart(20, '0'): 3.0 and 3 alike.
        let rows = json!([
            {"id": "a", "n": 3.0},
            {"id": "b", "n": 3},
            {"id": "c", "n": 3.5},
            {"id": "d", "n": "2026-01-02T03:04:05Z"}
        ]);
        let cursors: Vec<String> = extract_delta_items(&rows, "n", 0)
            .into_iter()
            .map(|item| item.cursor)
            .collect();
        assert_eq!(
            cursors,
            [
                "00000000000000000003|a",
                "00000000000000000003|b",
                "000000000000000003.5|c",
                "2026-01-02T03:04:05Z|d"
            ]
        );
        // The digest TypeScript's hashResult and Go's HashResult give for
        // this text, whose units above 0xff count by their two bytes.
        assert_eq!(
            hash_result(&json!({"name": "Zo\u{eb} \u{6771}\u{4eac} \u{1F600}"})),
            "21207c99654a9ed9"
        );

        let parsed = parse_last_event_id(Some("42:0123456789abcdef"));
        assert_eq!(parsed, Some((42, "0123456789abcdef".to_owned())));
        assert!(parse_last_event_id(Some("bad")).is_none());
        assert!(parse_last_event_id(Some("1:short")).is_none());
    }

    #[test]
    fn extract_payload_envelope_and_problem() {
        let ok = crate::json_bytes_response(
            StatusCode::OK,
            json!({"data": {"id": "1", "status": "open"}, "meta": {"requestId": "req-1"}}),
        );
        let val = extract_subscription_payload(ok).expect("unwrap data");
        assert_eq!(val, json!({"id": "1", "status": "open"}));

        let err_resp = crate::error_bytes_response(ApiError::forbidden("Missing permission"));
        let ev = extract_subscription_payload(err_resp).expect_err("error event");
        assert_eq!(ev.status, 403);
        assert_eq!(ev.code, "forbidden");
        assert_eq!(ev.message, "Missing permission");
    }

    #[test]
    fn an_anonymous_caller_is_counted_by_its_client_address() {
        let mut extensions = http::Extensions::new();
        assert_eq!(subscription_client_address(&extensions), "");
        assert_eq!(
            SubscriptionCaller::from_request(None, None, "").id,
            "anonymous"
        );
        extensions.insert(crate::ClientIp(std::net::IpAddr::from([203, 0, 113, 9])));
        let client = subscription_client_address(&extensions);
        assert_eq!(client, "203.0.113.9");
        assert_eq!(
            SubscriptionCaller::from_request(None, None, &client).id,
            "ip:203.0.113.9"
        );
    }

    #[cfg(feature = "server")]
    mod server_tests {
        use super::*;
        use http_body_util::BodyExt;
        use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
        use std::time::Duration;

        static WATCHES: &[SubscriptionWatch] = &[SubscriptionWatch {
            table: "Order",
            sql_table: "order",
            key: Some("id"),
            by: &[],
            override_permission: None,
            audience_scoped: false,
        }];

        fn test_config(
            max_streams: usize,
            min_interval_ms: u64,
            max_lifetime_seconds: u64,
        ) -> OperationSubscribable {
            OperationSubscribable {
                watches: WATCHES,
                mode: SubscribableMode::Snapshot,
                cursor_field: None,
                max_backfill_rows: DEFAULT_MAX_BACKFILL_ROWS,
                retention_window_seconds: 0,
                max_streams_per_caller: max_streams,
                min_interval_ms,
                max_lifetime_seconds,
                rerun_interval_seconds: 0,
            }
        }

        #[test]
        fn a_returning_delta_row_is_evicted_in_its_new_insertion_order() {
            fn update(state: &mut DeltaState, ids: &[&str]) {
                let rows = Value::Array(ids.iter().map(|id| json!({"id": id})).collect());
                let items = extract_delta_items(&rows, "updatedAt", 0);
                assert!(state.apply(items, "sub", false, 3, || 0, |_| true));
                assert_eq!(state.visible_rows.len(), state.visible_order.len());
                assert!(state.visible_rows.len() <= 3);
            }

            let mut state = DeltaState::default();
            update(&mut state, &["a", "b", "c"]);
            update(&mut state, &["b"]);
            assert_eq!(state.visible_order, ["b"]);
            update(&mut state, &["b", "a", "d"]);
            assert_eq!(state.visible_order, ["b", "a", "d"]);
            update(&mut state, &["b", "a", "d", "e"]);
            assert_eq!(state.visible_order, ["a", "d", "e"]);
            assert!(!state.visible_rows.contains_key("b"));
            assert!(state.visible_rows.contains_key("a"));
        }

        #[tokio::test]
        async fn delta_stops_on_a_rejected_reset_or_item() {
            let mut state = DeltaState::new("1970-01-01T00:00:00Z|old".to_owned(), 0);
            let mut config = test_config(1, 0, 60);
            config.mode = SubscribableMode::Delta;
            config.retention_window_seconds = 1;
            let open = state
                .execute(
                    "sub",
                    &config,
                    true,
                    || 10_000,
                    || async { panic!("a rejected reset must stop before the read") },
                    |frame| {
                        assert!(matches!(frame, SubscriptionFrame::Reset { .. }));
                        false
                    },
                )
                .await
                .unwrap();
            assert!(!open);

            let mut frames = Vec::new();
            let open = state
                .execute(
                    "sub",
                    &config,
                    true,
                    || 10_000,
                    || std::future::ready(Ok(json!([{"id": "first"}, {"id": "second"}]))),
                    |frame| {
                        let accepted = matches!(frame, SubscriptionFrame::Reset { .. });
                        frames.push(frame);
                        accepted
                    },
                )
                .await
                .unwrap();
            assert!(!open);
            assert!(matches!(
                frames.as_slice(),
                [
                    SubscriptionFrame::Reset { .. },
                    SubscriptionFrame::Item { .. }
                ]
            ));
            assert!(!state.visible_rows.contains_key("second"));
        }

        async fn read_next_chunk(body: &mut axum::body::Body) -> Option<String> {
            let frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
                .await
                .ok()??
                .ok()?;
            let bytes = frame.into_data().ok()?;
            Some(String::from_utf8_lossy(&bytes).into_owned())
        }

        #[tokio::test]
        async fn live_sse_stream_dedupe_resume_cap_and_reauth() {
            let hub = SubscriptionHub::new();
            let status = Arc::new(Mutex::new("pending".to_owned()));
            let auth_ok = Arc::new(AtomicBool::new(true));
            let runs = Arc::new(AtomicUsize::new(0));

            let mut path_params = BTreeMap::new();
            path_params.insert("id".to_owned(), "ord_1".to_owned());

            let caller = SubscriptionCaller {
                id: "user_1".to_owned(),
                permissions: vec!["orders.read".to_owned()],
                ..Default::default()
            };

            let status_c = Arc::clone(&status);
            let runs_c = Arc::clone(&runs);
            let auth_c = Arc::clone(&auth_ok);

            let resp = serve_subscription(ServeSubscriptionParams {
                config: test_config(1, 10, 30),
                hub: hub.clone(),
                path_params: path_params.clone(),
                caller: caller.clone(),
                last_event_id: None,
                recheck_auth: Some(Box::new(move || {
                    let auth_c = Arc::clone(&auth_c);
                    Box::pin(async move {
                        if auth_c.load(Ordering::Acquire) {
                            Ok(SubscriptionCaller {
                                id: "user_1".to_owned(),
                                permissions: vec!["orders.read".to_owned()],
                                ..Default::default()
                            })
                        } else {
                            Err(SubscriptionErrorEvent {
                                status: 401,
                                code: "unauthorized".to_owned(),
                                message: "Session expired".to_owned(),
                            })
                        }
                    })
                })),
                run: Box::new(move |_| {
                    let status_c = Arc::clone(&status_c);
                    let runs_c = Arc::clone(&runs_c);
                    Box::pin(async move {
                        runs_c.fetch_add(1, Ordering::Relaxed);
                        let s = status_c.lock().unwrap().clone();
                        Ok(json!({"id": "ord_1", "status": s}))
                    })
                }),
            });

            assert_eq!(resp.status(), StatusCode::OK);
            assert_eq!(
                resp.headers()
                    .get(http::header::CONTENT_TYPE)
                    .and_then(|v| v.to_str().ok()),
                Some("text/event-stream")
            );

            // Second concurrent stream for same caller hits 429 cap (max=1).
            let capped = serve_subscription(ServeSubscriptionParams {
                config: test_config(1, 10, 30),
                hub: hub.clone(),
                path_params: path_params.clone(),
                caller: caller.clone(),
                last_event_id: None,
                recheck_auth: None,
                run: Box::new(|_| Box::pin(async { Ok(json!({})) })),
            });
            assert_eq!(capped.status(), StatusCode::TOO_MANY_REQUESTS);

            let mut body = resp.into_body();
            let first = read_next_chunk(&mut body).await.expect("initial event");
            assert!(first.contains("event: data"), "got: {first}");
            assert!(first.contains(r#""status":"pending""#), "got: {first}");

            // Unmatched key notice does not re-run.
            hub.notify_table("order", "ord_other");
            tokio::time::sleep(Duration::from_millis(30)).await;
            assert_eq!(runs.load(Ordering::Relaxed), 1);

            // Matching notice with changed state emits second frame.
            *status.lock().unwrap() = "shipped".to_owned();
            hub.notify_table("order", "ord_1");
            let second = read_next_chunk(&mut body).await.expect("second event");
            assert!(second.contains("event: data"), "got: {second}");
            assert!(second.contains(r#""status":"shipped""#), "got: {second}");

            // Revoke auth and notify -> emits terminal event: error and closes.
            auth_ok.store(false, Ordering::Release);
            hub.notify_table("order", "ord_1");
            let err_chunk = read_next_chunk(&mut body).await.expect("error event");
            assert!(err_chunk.contains("event: error"), "got: {err_chunk}");
            assert!(err_chunk.contains(r#""status":401"#), "got: {err_chunk}");

            // Stream ends and releases caller slot.
            assert!(read_next_chunk(&mut body).await.is_none());
            tokio::time::sleep(Duration::from_millis(20)).await;
            assert_eq!(hub.active_streams(Some("user_1")), 0);
        }

        #[tokio::test]
        async fn hub_close_emits_reconnect_and_last_event_id_dedupes() {
            let hub = SubscriptionHub::new();
            let payload = json!({"id": "ord_1", "status": "open"});
            let initial_id = format!("5:{}", hash_result(&payload));

            let resp = serve_subscription(ServeSubscriptionParams {
                config: test_config(4, 10, 30),
                hub: hub.clone(),
                path_params: BTreeMap::new(),
                caller: SubscriptionCaller {
                    id: "user_2".to_owned(),
                    permissions: vec![],
                    ..Default::default()
                },
                last_event_id: Some(initial_id),
                recheck_auth: None,
                run: Box::new(move |_| {
                    let p = payload.clone();
                    Box::pin(async move { Ok(p) })
                }),
            });

            let mut body = resp.into_body();
            // Since initial payload matches Last-Event-ID, closing hub should
            // produce `event: reconnect` as the very first frame on the wire.
            tokio::time::sleep(Duration::from_millis(30)).await;
            hub.close();
            let chunk = read_next_chunk(&mut body).await.expect("reconnect frame");
            assert!(chunk.contains("event: reconnect"), "got: {chunk}");
        }

        /// A client that reads none of a stream's frames past the queue's
        /// limit gets `closed("slow_consumer")` in place of the frames it
        /// had not read, and the stream ends (#927).
        #[tokio::test]
        async fn a_stream_past_its_queue_closes_as_a_slow_consumer() {
            let hub = SubscriptionHub::new();
            let rows: Vec<Value> = (0..10)
                .map(|n| json!({"id": format!("ord_{n}"), "updatedAt": n}))
                .collect();
            let mut config = test_config(4, 0, 30);
            config.mode = SubscribableMode::Delta;
            config.cursor_field = Some("updatedAt");
            let resp = serve_subscription_with_options(
                ServeSubscriptionParams {
                    config,
                    hub: hub.clone(),
                    path_params: BTreeMap::new(),
                    caller: SubscriptionCaller {
                        id: "user_slow".to_owned(),
                        ..Default::default()
                    },
                    last_event_id: None,
                    recheck_auth: None,
                    run: Box::new(move |_| {
                        let rows = rows.clone();
                        Box::pin(async move { Ok(Value::Array(rows)) })
                    }),
                },
                ServeSubscriptionOptions {
                    sub_id: Some("listOrders".to_owned()),
                    max_queue_frames: 4,
                    ..ServeSubscriptionOptions::default()
                },
            );
            assert_eq!(resp.status(), StatusCode::OK);
            // The backfill's ten items and eose outrun a queue of four
            // while nothing reads the body.
            tokio::time::sleep(Duration::from_millis(50)).await;
            let mut body = resp.into_body();
            let mut text = String::new();
            while let Some(chunk) = read_next_chunk(&mut body).await {
                text.push_str(&chunk);
            }
            assert_eq!(text.matches("event: ").count(), 1, "got: {text}");
            assert!(text.contains("event: closed"), "got: {text}");
            assert!(text.contains(r#""code":"slow_consumer""#), "got: {text}");
            assert!(text.contains(r#""subId":"listOrders""#), "got: {text}");
            tokio::time::sleep(Duration::from_millis(20)).await;
            assert_eq!(hub.active_streams(Some("user_slow")), 0);
        }

        /// A byte limit ends a stream as the frame limit does.
        #[tokio::test]
        async fn a_stream_past_its_queued_bytes_closes_as_a_slow_consumer() {
            let hub = SubscriptionHub::new();
            let rows: Vec<Value> = (0..2)
                .map(|n| json!({"id": format!("ord_{n}"), "updatedAt": n, "note": "x".repeat(200)}))
                .collect();
            let mut config = test_config(4, 0, 30);
            config.mode = SubscribableMode::Delta;
            config.cursor_field = Some("updatedAt");
            let resp = serve_subscription_with_options(
                ServeSubscriptionParams {
                    config,
                    hub: hub.clone(),
                    path_params: BTreeMap::new(),
                    caller: SubscriptionCaller::default(),
                    last_event_id: None,
                    recheck_auth: None,
                    run: Box::new(move |_| {
                        let rows = rows.clone();
                        Box::pin(async move { Ok(Value::Array(rows)) })
                    }),
                },
                ServeSubscriptionOptions {
                    max_queue_bytes: 256,
                    ..ServeSubscriptionOptions::default()
                },
            );
            tokio::time::sleep(Duration::from_millis(50)).await;
            let mut body = resp.into_body();
            let mut text = String::new();
            while let Some(chunk) = read_next_chunk(&mut body).await {
                text.push_str(&chunk);
            }
            assert_eq!(text.matches("event: ").count(), 1, "got: {text}");
            assert!(text.contains("event: closed"), "got: {text}");
            assert!(text.contains("slow_consumer"), "got: {text}");
        }

        // A stream with a rerun interval runs again on the clock (#1053):
        // with no notice it runs once the interval after its last run, sends
        // nothing while the answer stands, sends the answer when it changed,
        // and checks the caller again. tokio's clock is paused, so the test
        // waits no second.
        #[tokio::test(start_paused = true)]
        async fn rerun_interval_runs_the_read_on_the_clock() {
            let hub = SubscriptionHub::new();
            let quiet = Arc::new(AtomicBool::new(false));
            let auth_ok = Arc::new(AtomicBool::new(true));
            let runs = Arc::new(AtomicUsize::new(0));
            let quiet_c = Arc::clone(&quiet);
            let runs_c = Arc::clone(&runs);
            let auth_c = Arc::clone(&auth_ok);

            let mut config = test_config(1, 10, 60);
            config.rerun_interval_seconds = 5;
            let resp = serve_subscription(ServeSubscriptionParams {
                config,
                hub: hub.clone(),
                path_params: BTreeMap::new(),
                caller: SubscriptionCaller {
                    id: "user_clock".to_owned(),
                    permissions: vec![],
                    ..Default::default()
                },
                last_event_id: None,
                recheck_auth: Some(Box::new(move || {
                    let auth_c = Arc::clone(&auth_c);
                    Box::pin(async move {
                        if auth_c.load(Ordering::Acquire) {
                            Ok(SubscriptionCaller {
                                id: "user_clock".to_owned(),
                                permissions: vec![],
                                ..Default::default()
                            })
                        } else {
                            Err(SubscriptionErrorEvent {
                                status: 401,
                                code: "unauthorized".to_owned(),
                                message: "Session expired".to_owned(),
                            })
                        }
                    })
                })),
                run: Box::new(move |_| {
                    let quiet_c = Arc::clone(&quiet_c);
                    let runs_c = Arc::clone(&runs_c);
                    Box::pin(async move {
                        runs_c.fetch_add(1, Ordering::Relaxed);
                        Ok(json!({"quiet": quiet_c.load(Ordering::Acquire)}))
                    })
                }),
            });
            let mut body = resp.into_body();
            let first = read_next_chunk(&mut body).await.expect("initial event");
            assert!(first.contains(r#""quiet":false"#), "got: {first}");

            // Short of the interval the stream has run once; past it, twice,
            // and the unchanged answer is not sent.
            tokio::time::sleep(Duration::from_millis(4900)).await;
            assert_eq!(runs.load(Ordering::Relaxed), 1);
            tokio::time::sleep(Duration::from_millis(200)).await;
            assert_eq!(runs.load(Ordering::Relaxed), 2);

            // A run a notice asks for starts the wait again: the clock's
            // next run comes a whole interval after it, not after the last
            // run on the clock.
            tokio::time::sleep(Duration::from_millis(3000)).await;
            hub.notify_table("order", "ord_1");
            tokio::time::sleep(Duration::from_millis(100)).await;
            assert_eq!(runs.load(Ordering::Relaxed), 3);
            tokio::time::sleep(Duration::from_millis(4700)).await;
            assert_eq!(runs.load(Ordering::Relaxed), 3);

            // The answer changes with the clock and no table is written.
            quiet.store(true, Ordering::Release);
            let second = read_next_chunk(&mut body).await.expect("second event");
            assert!(second.contains(r#""quiet":true"#), "got: {second}");
            assert_eq!(runs.load(Ordering::Relaxed), 4);

            // A run on the clock checks the caller again.
            auth_ok.store(false, Ordering::Release);
            tokio::time::sleep(Duration::from_millis(4000)).await;
            let err_chunk = read_next_chunk(&mut body).await.expect("error event");
            assert!(err_chunk.contains("event: error"), "got: {err_chunk}");
            assert!(err_chunk.contains(r#""status":401"#), "got: {err_chunk}");
        }

        /// A stream open on a row is sent each signal about it as event:
        /// signal (#697, #1169); an ephemeral one runs no read, one that is
        /// not runs the read again after the signal, and a signal about
        /// another row reaches the stream not at all.
        #[tokio::test]
        async fn a_stream_is_sent_the_signals_about_its_row() {
            let hub = SubscriptionHub::new();
            let runs = Arc::new(AtomicUsize::new(0));
            let runs_c = Arc::clone(&runs);
            let resp = serve_subscription(ServeSubscriptionParams {
                config: test_config(1, 0, 60),
                hub: hub.clone(),
                path_params: BTreeMap::from([("id".to_owned(), "ord_1".to_owned())]),
                caller: SubscriptionCaller {
                    id: "user_signals".to_owned(),
                    ..Default::default()
                },
                last_event_id: None,
                recheck_auth: None,
                run: Box::new(move |_| {
                    let runs_c = Arc::clone(&runs_c);
                    Box::pin(async move {
                        let run = runs_c.fetch_add(1, Ordering::Relaxed);
                        Ok(json!({"run": run}))
                    })
                }),
            });
            let mut body = resp.into_body();
            let first = read_next_chunk(&mut body).await.expect("initial event");
            assert!(first.contains(r#""run":0"#), "got: {first}");

            let signal = |key: &str, name: &str, ephemeral: bool| BehaviorSignal {
                table: "order".to_owned(),
                key: Some(key.to_owned()),
                use_id: "Collaborative".to_owned(),
                name: name.to_owned(),
                data: json!({"clientId": "tab-b"}),
                ephemeral,
            };
            publish_behavior_signals(&hub, vec![signal("ord_1", "presence", true)]);
            let presence = read_next_chunk(&mut body).await.expect("presence");
            assert!(presence.contains("event: signal"), "got: {presence}");
            assert!(
                presence.contains(r#"data: {"useId":"Collaborative","name":"presence","data":{"clientId":"tab-b"},"ephemeral":true}"#),
                "got: {presence}"
            );
            tokio::time::sleep(Duration::from_millis(100)).await;
            assert_eq!(
                runs.load(Ordering::Relaxed),
                1,
                "an ephemeral signal ran the read"
            );

            publish_behavior_signals(&hub, vec![signal("ord_2", "draftUpdate", false)]);
            publish_behavior_signals(&hub, vec![signal("ord_1", "draftUpdate", false)]);
            let update = read_next_chunk(&mut body).await.expect("draftUpdate");
            assert!(update.contains("event: signal"), "got: {update}");
            assert!(update.contains(r#""name":"draftUpdate""#), "got: {update}");
            let refreshed = read_next_chunk(&mut body)
                .await
                .expect("the refreshed read");
            assert!(refreshed.contains(r#""run":1"#), "got: {refreshed}");
            assert_eq!(runs.load(Ordering::Relaxed), 2);
            hub.close();
        }

        #[test]
        fn rerun_interval_is_held_to_its_floor() {
            let mut config = test_config(1, 10, 60);
            assert_eq!(config.effective_rerun_interval(), None);
            config.rerun_interval_seconds = 1;
            assert_eq!(
                config.effective_rerun_interval(),
                Some(Duration::from_secs(MIN_RERUN_INTERVAL_SECONDS))
            );
            config.rerun_interval_seconds = 90;
            assert_eq!(
                config.effective_rerun_interval(),
                Some(Duration::from_secs(90))
            );
        }
    }

    #[cfg(all(feature = "server", feature = "sqlite"))]
    #[tokio::test]
    async fn sqlite_wake_bridge_triggers_live_sse() {
        use http_body_util::BodyExt;
        use std::time::Duration;

        let dir = std::env::temp_dir().join(format!(
            "superschematic-subscribe-sqlite-{}",
            uuid::Uuid::new_v4()
        ));
        std::fs::create_dir_all(&dir).expect("create temp dir");
        let db_path = dir.join("test.sqlite");
        {
            let init = rusqlite::Connection::open(&db_path).expect("create sqlite file");
            init.execute_batch(
                "CREATE TABLE item (id TEXT PRIMARY KEY, title TEXT NOT NULL);
                 INSERT INTO item (id, title) VALUES ('1', 'v1');",
            )
            .expect("seed sqlite");
        }
        let db = Arc::new(crate::orm::sqlite::Database::open(&db_path).expect("open sqlite db"));

        let hub = SubscriptionHub::new();
        let bridge = spawn_sqlite_subscription_bridge(Arc::clone(db.wake()), hub.clone());

        static ITEM_WATCHES: &[SubscriptionWatch] = &[SubscriptionWatch {
            table: "Item",
            sql_table: "item",
            key: None,
            by: &[],
            override_permission: None,
            audience_scoped: false,
        }];
        let db_reader = Arc::clone(&db);
        let resp = serve_subscription(ServeSubscriptionParams {
            config: OperationSubscribable {
                watches: ITEM_WATCHES,
                mode: SubscribableMode::Snapshot,
                cursor_field: None,
                max_backfill_rows: DEFAULT_MAX_BACKFILL_ROWS,
                retention_window_seconds: 0,
                max_streams_per_caller: 4,
                min_interval_ms: 10,
                max_lifetime_seconds: 30,
                rerun_interval_seconds: 0,
            },
            hub: hub.clone(),
            path_params: BTreeMap::new(),
            caller: SubscriptionCaller {
                id: "sqlite_user".to_owned(),
                permissions: vec![],
                ..Default::default()
            },
            last_event_id: None,
            recheck_auth: None,
            run: Box::new(move |_| {
                let db_reader = Arc::clone(&db_reader);
                Box::pin(async move {
                    let title: String = db_reader
                        .read(|conn| -> Result<String, crate::orm::Error> {
                            Ok(conn
                                .query_row("SELECT title FROM item WHERE id = '1'", [], |row| {
                                    row.get(0)
                                })
                                .expect("select item"))
                        })
                        .map_err(|e| SubscriptionErrorEvent {
                            status: 500,
                            code: "internal_error".to_owned(),
                            message: e.to_string(),
                        })?;
                    Ok(json!({"id": "1", "title": title}))
                })
            }),
        });

        let mut body = resp.into_body();
        let first_frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
            .await
            .expect("first timeout")
            .expect("first frame")
            .expect("first ok")
            .into_data()
            .expect("first data");
        assert!(String::from_utf8_lossy(&first_frame).contains(r#""title":"v1""#));

        // Perform a real SQLite transaction commit through orm::sqlite::Database.
        db.write(|tx| -> Result<(), crate::orm::Error> {
            tx.execute("UPDATE item SET title = 'v2' WHERE id = '1'", [])
                .expect("update item");
            Ok(())
        })
        .expect("update sqlite");

        let second_frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
            .await
            .expect("second timeout")
            .expect("second frame")
            .expect("second ok")
            .into_data()
            .expect("second data");
        assert!(String::from_utf8_lossy(&second_frame).contains(r#""title":"v2""#));

        bridge.close().await;
        hub.close();
        let _ = std::fs::remove_dir_all(&dir);
    }
}
