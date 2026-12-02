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

use std::collections::{BTreeMap, HashMap};
use std::fmt;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, PoisonError};

use bytes::Bytes;
use http::{HeaderMap, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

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

/// Lightweight invalidation notice broadcast by Postgres triggers or SQLite
/// commit bridges. Contains only identity keys, never row contents.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SubscriptionNotice {
    pub table: String,
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub by: Option<BTreeMap<String, String>>,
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
}

/// Static runtime configuration for one `@subscribable` GET endpoint.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct OperationSubscribable {
    pub watches: &'static [SubscriptionWatch],
    pub max_streams_per_caller: usize,
    pub min_interval_ms: u64,
    pub max_lifetime_seconds: u64,
}

impl OperationSubscribable {
    pub fn effective_max_streams_per_caller(&self) -> usize {
        if self.max_streams_per_caller == 0 {
            DEFAULT_MAX_STREAMS_PER_CALLER
        } else {
            self.max_streams_per_caller
        }
    }

    pub fn effective_min_interval_ms(&self) -> u64 {
        if self.min_interval_ms == 0 {
            DEFAULT_MIN_INTERVAL_MS
        } else {
            self.min_interval_ms
        }
    }

    pub fn effective_max_lifetime_seconds(&self) -> u64 {
        if self.max_lifetime_seconds == 0 {
            DEFAULT_MAX_LIFETIME_SECONDS
        } else {
            self.max_lifetime_seconds
        }
    }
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
            return Self {
                id: p.subject.clone(),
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

/// Wire payload for terminal `event: error` frames.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SubscriptionErrorEvent {
    pub status: u16,
    pub code: String,
    pub message: String,
}

type NoticeListener = Arc<dyn Fn(Option<&SubscriptionNotice>) + Send + Sync>;
type CloseListener = Arc<dyn Fn() + Send + Sync>;

struct HubInner {
    state: Mutex<HubState>,
    next_id: AtomicU64,
}

#[derive(Default)]
struct HubState {
    listeners: HashMap<u64, NoticeListener>,
    close_listeners: HashMap<u64, CloseListener>,
    slots: HashMap<String, usize>,
    closed: bool,
}

fn lock_state(hub: &HubInner) -> std::sync::MutexGuard<'_, HubState> {
    hub.state.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Shared in-process pub/sub hub fanning out invalidation notices from
/// Postgres LISTEN, SQLite commit hooks, or direct tests to active SSE streams.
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
        Self {
            inner: Arc::new(HubInner {
                state: Mutex::new(HubState::default()),
                next_id: AtomicU64::new(1),
            }),
        }
    }

    /// Broadcast a specific change notice to all active stream listeners.
    pub fn notify(&self, notice: SubscriptionNotice) {
        let snapshot: Vec<NoticeListener> = {
            let state = lock_state(&self.inner);
            if state.closed {
                return;
            }
            state.listeners.values().cloned().collect()
        };
        for listener in snapshot {
            listener(Some(&notice));
        }
    }

    /// Convenience helper for in-process callers/tests to notify a SQL table.
    pub fn notify_table(&self, sql_table: impl Into<String>, key: impl Into<String>) {
        self.notify(SubscriptionNotice {
            table: sql_table.into(),
            key: key.into(),
            by: None,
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
            state.listeners.values().cloned().collect()
        };
        for listener in snapshot {
            listener(None);
        }
    }

    /// Register a notice listener. The returned guard unsubscribes on drop.
    pub fn subscribe(&self, listener: NoticeListener) -> SubscriptionGuard {
        let id = self.inner.next_id.fetch_add(1, Ordering::Relaxed);
        let mut state = lock_state(&self.inner);
        if !state.closed {
            state.listeners.insert(id, listener);
        }
        SubscriptionGuard {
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

    /// Close the hub, notifying all registered `on_close` callbacks once so
    /// active SSE streams emit `event: reconnect` and end cleanly.
    pub fn close(&self) {
        let snapshot: Vec<CloseListener> = {
            let mut state = lock_state(&self.inner);
            if state.closed {
                return;
            }
            state.closed = true;
            state.listeners.clear();
            state.close_listeners.drain().map(|(_, cb)| cb).collect()
        };
        for cb in snapshot {
            cb();
        }
    }

    pub fn is_closed(&self) -> bool {
        lock_state(&self.inner).closed
    }
}

/// RAII handle that removes a notice listener from [`SubscriptionHub`] on drop.
pub struct SubscriptionGuard {
    inner: Arc<HubInner>,
    id: u64,
}

impl Drop for SubscriptionGuard {
    fn drop(&mut self) {
        lock_state(&self.inner).listeners.remove(&self.id);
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
    Some(SubscriptionNotice {
        table: table.to_owned(),
        key: key.to_owned(),
        by,
    })
}

/// Reports whether `notice` can affect a stream configured with `watch`.
pub fn matches_watch(
    watch: &SubscriptionWatch,
    notice: &SubscriptionNotice,
    path_params: &BTreeMap<String, String>,
    caller: &SubscriptionCaller,
) -> bool {
    if notice.table != watch.sql_table {
        return false;
    }
    if let Some(key_param) = watch.key {
        if !notice.key.is_empty() {
            if let Some(expected) = path_params.get(key_param) {
                if !expected.is_empty() && notice.key != *expected {
                    return false;
                }
            }
        }
    }
    if !watch.by.is_empty() {
        if let Some(by) = notice.by.as_ref() {
            if let Some(override_perm) = watch.override_permission {
                if !caller.permissions.is_empty()
                    && has_any_permission(&caller.permissions, &[override_perm.to_owned()])
                {
                    return true;
                }
            }
            for filter in watch.by {
                let Some(notice_val) = by.get(filter.column) else {
                    continue;
                };
                if let Some(param_name) = filter.param {
                    if let Some(expected) = path_params.get(param_name) {
                        if !expected.is_empty() && notice_val != expected {
                            return false;
                        }
                    }
                } else if !caller.id.is_empty() && notice_val != &caller.id {
                    return false;
                }
            }
        }
    }
    true
}

fn canonicalize_value(value: &Value) -> Value {
    match value {
        Value::Array(items) => Value::Array(items.iter().map(canonicalize_value).collect()),
        Value::Object(map) => {
            let mut sorted: Vec<(&String, &Value)> = map.iter().collect();
            sorted.sort_by(|a, b| a.0.cmp(b.0));
            let mut out = Map::with_capacity(map.len());
            for (k, v) in sorted {
                out.insert(k.clone(), canonicalize_value(v));
            }
            Value::Object(out)
        }
        _ => value.clone(),
    }
}

/// Produces deterministic JSON with object keys sorted lexicographically.
pub fn canonical_json(value: &Value) -> String {
    serde_json::to_string(&canonicalize_value(value)).unwrap_or_else(|_| "null".to_owned())
}

/// Computes the 64-bit FNV-1a hex digest over UTF-16 code units of
/// [`canonical_json`], matching TypeScript `hashResult` and Go `HashResult`.
pub fn hash_result(value: &Value) -> String {
    let canonical = canonical_json(value);
    let mut h: u64 = 0xcbf2_9ce4_8422_2325;
    for unit in canonical.encode_utf16() {
        h ^= u64::from(unit);
        h = h.wrapping_mul(0x0100_0000_01b3);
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
    use serde_json::Value;
    use tokio::sync::{mpsc, Notify};
    use tokio::time::Instant;

    use super::{
        hash_result, matches_watch, parse_last_event_id, CloseGuard, OperationSubscribable,
        SlotGuard, SubscriptionCaller, SubscriptionErrorEvent, SubscriptionGuard, SubscriptionHub,
    };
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

    struct MpscEventStream {
        rx: mpsc::UnboundedReceiver<Result<Event, Infallible>>,
    }

    impl Stream for MpscEventStream {
        type Item = Result<Event, Infallible>;

        fn poll_next(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
            self.rx.poll_recv(cx)
        }
    }

    /// Serves one `@subscribable` GET request as an SSE stream.
    ///
    /// Returns HTTP 429 RFC 9457 JSON when the caller already has
    /// `config.effective_max_streams_per_caller()` active streams on `hub`.
    pub fn serve_subscription(params: ServeSubscriptionParams) -> Response {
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

        let (tx, rx) = mpsc::unbounded_channel::<Result<Event, Infallible>>();
        tokio::spawn(run_stream_loop(params, slot_guard, tx));

        let mut response = Sse::new(MpscEventStream { rx }).into_response();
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
        recheck_auth: Option<RecheckAuthFn>,
        run: RunReadFn,
        caller: Arc<std::sync::Mutex<SubscriptionCaller>>,
        tx: mpsc::UnboundedSender<Result<Event, Infallible>>,
        seq: u64,
        last_hash: Option<String>,
    }

    impl StreamRuntime {
        async fn execute_tick(&mut self, is_initial: bool) -> bool {
            if !is_initial {
                if let Some(recheck) = self.recheck_auth.as_ref() {
                    match recheck().await {
                        Ok(updated_caller) => {
                            if let Ok(mut guard) = self.caller.lock() {
                                *guard = updated_caller;
                            }
                        }
                        Err(err) => {
                            send_error_event(&self.tx, &err);
                            return false;
                        }
                    }
                }
            }
            let current_caller = self.caller.lock().map(|g| g.clone()).unwrap_or_default();
            let result = match (self.run)(current_caller).await {
                Ok(val) => val,
                Err(err) => {
                    send_error_event(&self.tx, &err);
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
            let event = Event::default()
                .id(format!("{}:{hash}", self.seq))
                .event("data")
                .data(payload);
            self.tx.send(Ok(event)).is_ok()
        }
    }

    fn send_error_event(
        tx: &mpsc::UnboundedSender<Result<Event, Infallible>>,
        err: &SubscriptionErrorEvent,
    ) {
        let data = serde_json::to_string(err).unwrap_or_else(|_| {
            r#"{"status":500,"code":"internal_error","message":"An unexpected error occurred"}"#
                .to_owned()
        });
        let _ = tx.send(Ok(Event::default().event("error").data(data)));
    }

    fn send_reconnect_event(tx: &mpsc::UnboundedSender<Result<Event, Infallible>>) {
        let _ = tx.send(Ok(Event::default().event("reconnect").data("{}")));
    }

    async fn run_stream_loop(
        params: ServeSubscriptionParams,
        _slot_guard: SlotGuard,
        tx: mpsc::UnboundedSender<Result<Event, Infallible>>,
    ) {
        let parsed_resume = parse_last_event_id(params.last_event_id.as_deref());
        let (init_seq, init_hash) = match parsed_resume {
            Some((seq, hash)) => (seq, Some(hash)),
            None => (0, None),
        };
        let shared_caller = Arc::new(std::sync::Mutex::new(params.caller));
        let path_params = Arc::new(params.path_params);

        let dirty = Arc::new(AtomicBool::new(false));
        let wakeup = Arc::new(Notify::new());
        let hub_closed = Arc::new(AtomicBool::new(false));

        let _sub_guard: SubscriptionGuard = {
            let dirty = Arc::clone(&dirty);
            let wakeup = Arc::clone(&wakeup);
            let watches = params.config.watches;
            let path_params = Arc::clone(&path_params);
            let caller = Arc::clone(&shared_caller);
            params.hub.subscribe(Arc::new(move |notice_opt| {
                let matched = match notice_opt {
                    None => true,
                    Some(notice) => {
                        let caller_snapshot = caller.lock().map(|g| g.clone()).unwrap_or_default();
                        watches
                            .iter()
                            .any(|w| matches_watch(w, notice, &path_params, &caller_snapshot))
                    }
                };
                if matched {
                    dirty.store(true, Ordering::Release);
                    wakeup.notify_one();
                }
            }))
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
            recheck_auth: params.recheck_auth,
            run: params.run,
            caller: shared_caller,
            tx,
            seq: init_seq,
            last_hash: init_hash,
        };

        if hub_closed.load(Ordering::Acquire) {
            send_reconnect_event(&rt.tx);
            return;
        }

        let min_interval = Duration::from_millis(rt.config.effective_min_interval_ms());
        let lifetime = Duration::from_secs(rt.config.effective_max_lifetime_seconds());
        let deadline = Instant::now() + lifetime;

        if !rt.execute_tick(true).await {
            return;
        }
        let mut last_run = Instant::now();

        loop {
            if hub_closed.load(Ordering::Acquire) {
                send_reconnect_event(&rt.tx);
                return;
            }
            if Instant::now() >= deadline {
                send_reconnect_event(&rt.tx);
                return;
            }
            if dirty.swap(false, Ordering::AcqRel) {
                let next_allowed = last_run + min_interval;
                let now = Instant::now();
                if next_allowed > now {
                    let wait_until = next_allowed.min(deadline);
                    tokio::select! {
                        () = rt.tx.closed() => return,
                        () = tokio::time::sleep_until(wait_until) => {}
                    }
                    if hub_closed.load(Ordering::Acquire) || Instant::now() >= deadline {
                        send_reconnect_event(&rt.tx);
                        return;
                    }
                    // Consume any notices that coalesced during the cooldown.
                    dirty.store(false, Ordering::Release);
                }
                if !rt.execute_tick(false).await {
                    return;
                }
                last_run = Instant::now();
                continue;
            }

            tokio::select! {
                () = rt.tx.closed() => return,
                () = tokio::time::sleep_until(deadline) => {
                    send_reconnect_event(&rt.tx);
                    return;
                }
                () = wakeup.notified() => {}
            }
        }
    }
}

#[cfg(feature = "server")]
pub use server_impl::{serve_subscription, RecheckAuthFn, RunReadFn, ServeSubscriptionParams};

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
        };

        let mut params = BTreeMap::new();
        params.insert("id".to_owned(), "ord_1".to_owned());

        let owner = SubscriptionCaller {
            id: "cust_1".to_owned(),
            permissions: vec!["orders.read".to_owned()],
            ..Default::default()
        };
        assert!(matches_watch(&watch, &notice, &params, &owner));

        let other = SubscriptionCaller {
            id: "cust_2".to_owned(),
            permissions: vec!["orders.read".to_owned()],
            ..Default::default()
        };
        assert!(!matches_watch(&watch, &notice, &params, &other));

        let admin = SubscriptionCaller {
            id: "cust_2".to_owned(),
            permissions: vec!["orders.admin".to_owned()],
            ..Default::default()
        };
        assert!(matches_watch(&watch, &notice, &params, &admin));

        // Empty notice.key acts as conservative table-level wildcard (SQLite).
        let wildcard = SubscriptionNotice {
            table: "order".to_owned(),
            key: String::new(),
            by: None,
        };
        assert!(matches_watch(&watch, &wildcard, &params, &other));
    }

    #[test]
    fn canonical_json_hash_and_last_event_id() {
        let a = json!({"b": 1, "a": {"z": true, "m": "hi"}});
        let b = json!({"a": {"m": "hi", "z": true}, "b": 1});
        assert_eq!(canonical_json(&a), canonical_json(&b));
        assert_eq!(hash_result(&a), hash_result(&b));
        assert_eq!(hash_result(&a).len(), 16);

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
        }];

        fn test_config(
            max_streams: usize,
            min_interval_ms: u64,
            max_lifetime_seconds: u64,
        ) -> OperationSubscribable {
            OperationSubscribable {
                watches: WATCHES,
                max_streams_per_caller: max_streams,
                min_interval_ms,
                max_lifetime_seconds,
            }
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
        }];
        let db_reader = Arc::clone(&db);
        let resp = serve_subscription(ServeSubscriptionParams {
            config: OperationSubscribable {
                watches: ITEM_WATCHES,
                max_streams_per_caller: 4,
                min_interval_ms: 10,
                max_lifetime_seconds: 30,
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
