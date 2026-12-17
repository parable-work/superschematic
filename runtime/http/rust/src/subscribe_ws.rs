//! Multiplexed WebSocket subscription session and RFC 6455 framing helpers (#927).
//!
//! Accepts client JSON tuple frames:
//! - `["SUB", subId, op, params?, cursor?]`
//! - `["UNSUB", subId]`
//! - `["PING"]`
//!
//! Emits server JSON frames (`SubscriptionFrame`):
//! - `item`, `snapshot`, `gone` (zero row fields), `eose`, `reset`, `closed`, `pong`.

use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use aws_lc_rs::digest::{digest, SHA1_FOR_LEGACY_USE_ONLY};
use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use serde_json::{json, Value};
use tokio::sync::{mpsc, Notify};
use tokio::time::Instant;
use tokio_util::sync::CancellationToken;

use crate::subscribe::{
    extract_delta_items, hash_result, is_delta_cursor_expired, matches_watch, now_unix_millis,
    sleep_until_rerun, take_run_request, CloseGuard, OperationSubscribable, RecheckAuthFn,
    SlotGuard, SubscribableMode, SubscriptionCaller, SubscriptionErrorEvent, SubscriptionFrame,
    SubscriptionGuard, SubscriptionHub, DEFAULT_MAX_QUEUE_BYTES, DEFAULT_MAX_QUEUE_FRAMES,
    DEFAULT_MAX_SUBS_PER_CONNECTION, DEFAULT_MAX_TRACKED_VISIBLE_IDS,
};
use crate::subscribe_outbound::{outbound_queue, OutboundReceiver, OutboundSender, PushError};

const WS_GUID: &str = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";

/// Computes RFC 6455 `Sec-WebSocket-Accept` for a client's `Sec-WebSocket-Key`.
pub fn ws_accept_key(sec_websocket_key: &str) -> String {
    let mut input = Vec::with_capacity(sec_websocket_key.len() + WS_GUID.len());
    input.extend_from_slice(sec_websocket_key.trim().as_bytes());
    input.extend_from_slice(WS_GUID.as_bytes());
    let hash = digest(&SHA1_FOR_LEGACY_USE_ONLY, &input);
    BASE64.encode(hash.as_ref())
}

/// Encodes one unmasked server RFC 6455 UTF-8 text frame.
pub fn encode_ws_text_frame(payload: &[u8]) -> Vec<u8> {
    encode_ws_frame(0x1, payload)
}

/// Encodes one unmasked server RFC 6455 Close control frame.
pub fn encode_ws_close_frame(code: u16, reason: &str) -> Vec<u8> {
    let mut payload = Vec::with_capacity(2 + reason.len());
    payload.extend_from_slice(&code.to_be_bytes());
    payload.extend_from_slice(reason.as_bytes());
    encode_ws_frame(0x8, &payload)
}

fn encode_ws_frame(opcode: u8, payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(10 + payload.len());
    out.push(0x80 | (opcode & 0x0F));
    let len = payload.len();
    if len < 126 {
        out.push(len as u8);
    } else if len <= 65535 {
        out.push(126);
        out.extend_from_slice(&(len as u16).to_be_bytes());
    } else {
        out.push(127);
        out.extend_from_slice(&(len as u64).to_be_bytes());
    }
    out.extend_from_slice(payload);
    out
}

/// Decodes one RFC 6455 frame from `buf`, returning `(opcode, payload, bytes_consumed)`
/// if a complete frame is buffered, or `None` if more bytes are needed.
pub fn decode_ws_frame(buf: &[u8]) -> Option<(u8, Vec<u8>, usize)> {
    if buf.len() < 2 {
        return None;
    }
    let opcode = buf[0] & 0x0F;
    let masked = (buf[1] & 0x80) != 0;
    let mut len = u64::from(buf[1] & 0x7F);
    let mut offset = 2usize;
    if len == 126 {
        if buf.len() < offset + 2 {
            return None;
        }
        len = u64::from(u16::from_be_bytes([buf[offset], buf[offset + 1]]));
        offset += 2;
    } else if len == 127 {
        if buf.len() < offset + 8 {
            return None;
        }
        let mut bytes = [0u8; 8];
        bytes.copy_from_slice(&buf[offset..offset + 8]);
        len = u64::from_be_bytes(bytes);
        offset += 8;
    }
    let mask = if masked {
        if buf.len() < offset + 4 {
            return None;
        }
        let m = [
            buf[offset],
            buf[offset + 1],
            buf[offset + 2],
            buf[offset + 3],
        ];
        offset += 4;
        Some(m)
    } else {
        None
    };
    let payload_len = usize::try_from(len).ok()?;
    if buf.len() < offset.checked_add(payload_len)? {
        return None;
    }
    let mut payload = buf[offset..offset + payload_len].to_vec();
    if let Some(m) = mask {
        for (i, b) in payload.iter_mut().enumerate() {
            *b ^= m[i % 4];
        }
    }
    Some((opcode, payload, offset + payload_len))
}

/// Async operation handler invoked by a multiplexed WebSocket `SUB` frame.
pub type MultiplexRunFn = Arc<
    dyn Fn(
            SubscriptionCaller,
            BTreeMap<String, Value>,
        ) -> Pin<Box<dyn Future<Output = Result<Value, SubscriptionErrorEvent>> + Send>>
        + Send
        + Sync,
>;

/// Optional per-SUB open gate (runs `@rateLimit`, permissions, validation).
pub type MultiplexCheckOpenFn = Arc<
    dyn Fn(
            SubscriptionCaller,
            BTreeMap<String, Value>,
        ) -> Pin<Box<dyn Future<Output = Result<(), SubscriptionErrorEvent>> + Send>>
        + Send
        + Sync,
>;

/// One `@subscribable` operation registered on a [`MultiplexSession`].
#[derive(Clone)]
pub struct MultiplexOperation {
    pub config: OperationSubscribable,
    pub check_open: Option<MultiplexCheckOpenFn>,
    pub run: MultiplexRunFn,
}

/// Configuration for [`MultiplexSession`].
///
/// The socket holds at most `max_queue_frames` frames and
/// `max_queue_bytes` bytes its client has not read yet (0 for the
/// defaults), as the TypeScript and Go runtimes' do. Past either, every
/// subscription ends with `closed("slow_consumer")`, sent after the frames
/// still queued are dropped, and the socket closes with 1008.
pub struct MultiplexConfig {
    pub hub: SubscriptionHub,
    pub operations: HashMap<String, MultiplexOperation>,
    pub caller: SubscriptionCaller,
    pub recheck_auth: Option<Arc<RecheckAuthFn>>,
    pub max_subs_per_connection: usize,
    pub max_queue_frames: usize,
    pub max_queue_bytes: usize,
}

struct ActiveSub {
    cancel: CancellationToken,
    _sub_guard: SubscriptionGuard,
    _slot_guard: SlotGuard,
}

struct SessionState {
    subs: HashMap<String, ActiveSub>,
    closed: bool,
    /// The WebSocket close frame's code and reason once the session ended.
    close: Option<(u16, String)>,
}

/// Single-socket multiplexed subscription session managing up to
/// `max_subs_per_connection` independent `@subscribable` streams (#927).
pub struct MultiplexSession {
    hub: SubscriptionHub,
    operations: Arc<HashMap<String, MultiplexOperation>>,
    caller: Arc<Mutex<SubscriptionCaller>>,
    recheck_auth: Option<Arc<RecheckAuthFn>>,
    max_subs: usize,
    tx: OutboundSender<String>,
    state: Arc<Mutex<SessionState>>,
    _close_guard: CloseGuard,
}

fn lock_session(state: &Mutex<SessionState>) -> std::sync::MutexGuard<'_, SessionState> {
    state.lock().unwrap_or_else(PoisonError::into_inner)
}

impl MultiplexSession {
    /// Creates a new `MultiplexSession` and returns `(session, outbound_rx)` where
    /// `outbound_rx` yields JSON-encoded server frames through a bounded queue
    /// enforcing slow-consumer backpressure (`closed("slow_consumer")`). It
    /// ends when the session does; [`MultiplexSession::close_frame`] then
    /// says how to close the socket.
    pub fn new(config: MultiplexConfig) -> (Arc<Self>, OutboundReceiver<String>) {
        let queue_cap = if config.max_queue_frames == 0 {
            DEFAULT_MAX_QUEUE_FRAMES
        } else {
            config.max_queue_frames
        };
        let queue_bytes = if config.max_queue_bytes == 0 {
            DEFAULT_MAX_QUEUE_BYTES
        } else {
            config.max_queue_bytes.max(256)
        };
        let max_subs = if config.max_subs_per_connection == 0 {
            DEFAULT_MAX_SUBS_PER_CONNECTION
        } else {
            config.max_subs_per_connection
        };
        let (tx, rx) = outbound_queue(queue_cap, queue_bytes);
        let state = Arc::new(Mutex::new(SessionState {
            subs: HashMap::new(),
            closed: false,
            close: None,
        }));

        let close_state = Arc::clone(&state);
        let close_tx = tx.clone();
        let close_guard = config.hub.on_close(Arc::new(move || {
            close_all_inner(&close_state, &close_tx, "server_draining", None, None);
        }));

        let session = Arc::new(Self {
            hub: config.hub,
            operations: Arc::new(config.operations),
            caller: Arc::new(Mutex::new(config.caller)),
            recheck_auth: config.recheck_auth,
            max_subs,
            tx,
            state,
            _close_guard: close_guard,
        });
        (session, rx)
    }

    /// Returns the number of currently active subscriptions on this connection.
    pub fn active_count(&self) -> usize {
        lock_session(&self.state).subs.len()
    }

    /// Returns true once the session has been closed.
    pub fn is_closed(&self) -> bool {
        lock_session(&self.state).closed
    }

    /// Processes one incoming JSON text frame from the WebSocket client.
    pub async fn handle_message(self: &Arc<Self>, text: &str) {
        if self.is_closed() {
            return;
        }
        let Ok(Value::Array(arr)) = serde_json::from_str::<Value>(text) else {
            let _ = self.send_frame(&SubscriptionFrame::Closed {
                sub_id: String::new(),
                code: "bad_request".to_owned(),
                status: Some(400),
                message: Some("Invalid JSON frame".to_owned()),
            });
            return;
        };
        let Some(cmd) = arr.first().and_then(Value::as_str) else {
            return;
        };
        match cmd {
            "PING" => {
                let _ = self.send_frame(&SubscriptionFrame::Pong);
            }
            "UNSUB" => {
                if let Some(sub_id) = arr.get(1).and_then(Value::as_str) {
                    if !sub_id.is_empty() {
                        self.close_sub(sub_id, "unsubscribed", None, None);
                    }
                }
            }
            "SUB" => {
                let sub_id = arr
                    .get(1)
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                let op_name = arr
                    .get(2)
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                let mut params = BTreeMap::new();
                if let Some(Value::Object(map)) = arr.get(3) {
                    for (k, v) in map {
                        params.insert(k.clone(), v.clone());
                    }
                }
                let cursor = arr
                    .get(4)
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                self.open_sub(sub_id, op_name, params, cursor).await;
            }
            other => {
                let _ = self.send_frame(&SubscriptionFrame::Closed {
                    sub_id: String::new(),
                    code: "bad_request".to_owned(),
                    status: Some(400),
                    message: Some(format!("Unknown command {other:?}")),
                });
            }
        }
    }

    /// Closes all active subscriptions with `code` and terminates the session.
    pub fn close_all(&self, code: &str, status: Option<u16>, message: Option<String>) {
        close_all_inner(&self.state, &self.tx, code, status, message);
    }

    /// Ends the session when its socket closed: every subscription stops,
    /// and no frame is sent.
    pub fn socket_closed(&self) {
        let subs: Vec<ActiveSub> = {
            let mut guard = lock_session(&self.state);
            if guard.closed {
                return;
            }
            guard.closed = true;
            guard.close = Some((1000, String::new()));
            guard.subs.drain().map(|(_, sub)| sub).collect()
        };
        for sub in subs {
            sub.cancel.cancel();
        }
        self.tx.finish();
    }

    /// The code and reason of the WebSocket close frame that ends the
    /// socket once the session ended, as TypeScript's: 1008 for a slow
    /// consumer, 4401 for a caller who no longer passes, else 1000.
    pub fn close_frame(&self) -> (u16, String) {
        lock_session(&self.state)
            .close
            .clone()
            .unwrap_or((1000, String::new()))
    }

    fn send_frame(&self, frame: &SubscriptionFrame) -> bool {
        let Ok(encoded) = serde_json::to_string(frame) else {
            return false;
        };
        let size = encoded.len();
        match self.tx.push(encoded, size) {
            Ok(()) => true,
            Err(PushError::Full) => {
                close_slow_consumer(&self.state, &self.tx);
                false
            }
            Err(PushError::Closed) => false,
        }
    }

    /// Queues a subscription's `closed`, past the queue's limits: its last
    /// word always reaches the client.
    fn send_closed(&self, frame: &SubscriptionFrame) {
        if let Ok(encoded) = serde_json::to_string(frame) {
            let size = encoded.len();
            let _ = self.tx.push_terminal(encoded, size);
        }
    }

    fn close_sub(&self, sub_id: &str, code: &str, status: Option<u16>, message: Option<String>) {
        let removed = lock_session(&self.state).subs.remove(sub_id);
        if let Some(sub) = removed {
            sub.cancel.cancel();
            let frame = SubscriptionFrame::Closed {
                sub_id: sub_id.to_owned(),
                code: code.to_owned(),
                status,
                message,
            };
            // A close the client asked for is held to the queue's limits,
            // so a client that sends SUB after SUB and reads nothing cannot
            // queue past them.
            if code == "replaced" || code == "unsubscribed" {
                let _ = self.send_frame(&frame);
            } else {
                self.send_closed(&frame);
            }
        }
    }

    async fn open_sub(
        self: &Arc<Self>,
        sub_id: String,
        op_name: String,
        params: BTreeMap<String, Value>,
        cursor: String,
    ) {
        if sub_id.is_empty() {
            let _ = self.send_frame(&SubscriptionFrame::Closed {
                sub_id,
                code: "bad_request".to_owned(),
                status: Some(400),
                message: Some("subId is required".to_owned()),
            });
            return;
        }
        self.close_sub(&sub_id, "replaced", None, None);

        {
            let state = lock_session(&self.state);
            if state.closed {
                return;
            }
            if state.subs.len() >= self.max_subs {
                drop(state);
                let _ = self.send_frame(&SubscriptionFrame::Closed {
                    sub_id,
                    code: "too_many_subscriptions".to_owned(),
                    status: Some(429),
                    message: Some(format!(
                        "Maximum concurrent subscriptions per connection ({}) exceeded",
                        self.max_subs
                    )),
                });
                return;
            }
        }

        let Some(op) = self.operations.get(&op_name).cloned() else {
            let _ = self.send_frame(&SubscriptionFrame::Closed {
                sub_id,
                code: "not_found".to_owned(),
                status: Some(404),
                message: Some(format!("Unknown subscribable operation {op_name:?}")),
            });
            return;
        };

        // Step 1: Authenticate & run per-SUB open gate.
        if let Some(recheck) = self.recheck_auth.as_ref() {
            match recheck().await {
                Ok(updated) => {
                    if let Ok(mut guard) = self.caller.lock() {
                        *guard = updated;
                    }
                }
                Err(err) => {
                    if err.status == 401 || err.status == 403 {
                        let code = if err.status == 401 {
                            "unauthorized"
                        } else {
                            "forbidden"
                        };
                        self.close_all(code, Some(err.status), Some(err.message));
                        return;
                    }
                    let _ = self.send_frame(&SubscriptionFrame::Closed {
                        sub_id,
                        code: err.code,
                        status: Some(err.status),
                        message: Some(err.message),
                    });
                    return;
                }
            }
        }

        let current_caller = self.caller.lock().map(|g| g.clone()).unwrap_or_default();
        if let Some(check) = op.check_open.as_ref() {
            if let Err(err) = check(current_caller.clone(), params.clone()).await {
                if err.status == 401 || err.status == 403 {
                    let code = if err.status == 401 {
                        "unauthorized"
                    } else {
                        "forbidden"
                    };
                    self.close_all(code, Some(err.status), Some(err.message));
                    return;
                }
                let _ = self.send_frame(&SubscriptionFrame::Closed {
                    sub_id,
                    code: err.code,
                    status: Some(err.status),
                    message: Some(err.message),
                });
                return;
            }
        }

        let caller_key = if current_caller.id.is_empty() {
            "anonymous".to_owned()
        } else {
            current_caller.id.clone()
        };
        let slot_cap = op
            .config
            .effective_max_streams_per_caller()
            .max(self.max_subs);
        let Some(slot_guard) = self.hub.acquire_slot(&caller_key, slot_cap) else {
            let _ = self.send_frame(&SubscriptionFrame::Closed {
                sub_id,
                code: "too_many_requests".to_owned(),
                status: Some(429),
                message: Some("Too many active subscription streams".to_owned()),
            });
            return;
        };

        let mut path_params = BTreeMap::new();
        for (k, v) in &params {
            match v {
                Value::String(s) => {
                    path_params.insert(k.clone(), s.clone());
                }
                Value::Number(n) => {
                    path_params.insert(k.clone(), n.to_string());
                }
                Value::Bool(b) => {
                    path_params.insert(k.clone(), b.to_string());
                }
                _ => {}
            }
        }

        let dirty = Arc::new(AtomicBool::new(false));
        let wakeup = Arc::new(Notify::new());

        // Step 2: Register in SubscriptionHub BEFORE executing backfill (#927).
        let sub_guard = {
            let dirty = Arc::clone(&dirty);
            let wakeup = Arc::clone(&wakeup);
            let session = Arc::downgrade(self);
            let signal_sub_id = sub_id.clone();
            let watches = op.config.watches;
            let caller = Arc::clone(&self.caller);
            let pp = path_params.clone();
            let mut tables: Vec<&str> = Vec::new();
            for w in watches {
                if !tables.contains(&w.sql_table) {
                    tables.push(w.sql_table);
                }
                if !tables.contains(&w.table) {
                    tables.push(w.table);
                }
            }
            self.hub.register(
                &tables,
                "",
                Arc::new(move |notice_opt| {
                    let matched = match notice_opt {
                        None => true,
                        Some(notice) => {
                            let c = caller.lock().map(|g| g.clone()).unwrap_or_default();
                            watches.iter().any(|w| matches_watch(w, notice, &pp, &c))
                        }
                    };
                    if !matched {
                        return;
                    }
                    if let Some(signal) = notice_opt.and_then(|n| n.signal.as_ref()) {
                        // A behavior signal about the row is sent as it is
                        // heard, and one that is ephemeral runs no read, as
                        // the TypeScript multiplex sends it (#697).
                        if let Some(session) = session.upgrade() {
                            let _ = session.send_frame(&SubscriptionFrame::Signal {
                                sub_id: signal_sub_id.clone(),
                                signal: signal.clone(),
                            });
                        }
                        if signal.ephemeral {
                            return;
                        }
                    }
                    dirty.store(true, Ordering::Release);
                    wakeup.notify_one();
                }),
            )
        };

        let cancel = CancellationToken::new();
        {
            let mut state = lock_session(&self.state);
            if state.closed {
                return;
            }
            state.subs.insert(
                sub_id.clone(),
                ActiveSub {
                    cancel: cancel.clone(),
                    _sub_guard: sub_guard,
                    _slot_guard: slot_guard,
                },
            );
        }

        let sess = Arc::clone(self);
        tokio::spawn(async move {
            sess.run_sub_loop(sub_id, op, params, cursor, dirty, wakeup, cancel)
                .await;
        });
    }

    #[allow(clippy::too_many_arguments)]
    async fn run_sub_loop(
        self: Arc<Self>,
        sub_id: String,
        op: MultiplexOperation,
        params: BTreeMap<String, Value>,
        init_cursor: String,
        dirty: Arc<AtomicBool>,
        wakeup: Arc<Notify>,
        cancel: CancellationToken,
    ) {
        let mut cursor = init_cursor;
        let mut seq: u64 = 0;
        let mut last_hash: Option<String> = None;
        let mut visible_rows: HashMap<String, String> = HashMap::new();
        let mut visible_order: VecDeque<String> = VecDeque::new();

        // Step 3: Backfill AFTER registering listener (#927).
        if !self
            .execute_sub(
                &sub_id,
                &op,
                &params,
                true,
                &mut cursor,
                &mut seq,
                &mut last_hash,
                &mut visible_rows,
                &mut visible_order,
            )
            .await
        {
            return;
        }

        // Step 4: Drain notices buffered during backfill before live loop (#927).
        if dirty.swap(false, Ordering::AcqRel)
            && !self
                .execute_sub(
                    &sub_id,
                    &op,
                    &params,
                    false,
                    &mut cursor,
                    &mut seq,
                    &mut last_hash,
                    &mut visible_rows,
                    &mut visible_order,
                )
                .await
        {
            return;
        }

        let min_interval = Duration::from_millis(op.config.effective_min_interval_ms());
        let deadline =
            Instant::now() + Duration::from_secs(op.config.effective_max_lifetime_seconds());
        let mut last_run = Instant::now();
        // The run on the clock (#1053): each run moves `last_run`, so the
        // clock asks for a run only on a subscription whose last run is a
        // whole interval old, and asks as a notice does, by marking it dirty.
        let rerun_interval = op.config.effective_rerun_interval();

        loop {
            if cancel.is_cancelled() || self.is_closed() {
                return;
            }
            if Instant::now() >= deadline {
                self.close_sub(&sub_id, "max_lifetime", None, None);
                return;
            }
            let rerun_at = rerun_interval.map(|interval| last_run + interval);
            if take_run_request(&dirty, rerun_at) {
                if !min_interval.is_zero() {
                    let next_allowed = last_run + min_interval;
                    if next_allowed > Instant::now() {
                        let wait_until = next_allowed.min(deadline);
                        tokio::select! {
                            () = cancel.cancelled() => return,
                            () = tokio::time::sleep_until(wait_until) => {}
                        }
                        if cancel.is_cancelled() || self.is_closed() {
                            return;
                        }
                        dirty.store(false, Ordering::Release);
                    }
                }
                if !self
                    .execute_sub(
                        &sub_id,
                        &op,
                        &params,
                        false,
                        &mut cursor,
                        &mut seq,
                        &mut last_hash,
                        &mut visible_rows,
                        &mut visible_order,
                    )
                    .await
                {
                    return;
                }
                last_run = Instant::now();
                continue;
            }

            tokio::select! {
                () = cancel.cancelled() => return,
                () = tokio::time::sleep_until(deadline) => {
                    self.close_sub(&sub_id, "max_lifetime", None, None);
                    return;
                }
                () = sleep_until_rerun(rerun_at) => {}
                () = wakeup.notified() => {}
            }
        }
    }

    #[allow(clippy::too_many_arguments, clippy::cognitive_complexity)]
    async fn execute_sub(
        &self,
        sub_id: &str,
        op: &MultiplexOperation,
        params: &BTreeMap<String, Value>,
        is_backfill: bool,
        cursor: &mut String,
        seq: &mut u64,
        last_hash: &mut Option<String>,
        visible_rows: &mut HashMap<String, String>,
        visible_order: &mut VecDeque<String>,
    ) -> bool {
        if !is_backfill {
            if let Some(recheck) = self.recheck_auth.as_ref() {
                match recheck().await {
                    Ok(updated) => {
                        if let Ok(mut guard) = self.caller.lock() {
                            *guard = updated;
                        }
                    }
                    Err(err) => {
                        if err.status == 401 || err.status == 403 {
                            let code = if err.status == 401 {
                                "unauthorized"
                            } else {
                                "forbidden"
                            };
                            self.close_all(code, Some(err.status), Some(err.message));
                            return false;
                        }
                        self.close_sub(sub_id, &err.code, Some(err.status), Some(err.message));
                        return false;
                    }
                }
            }
        }

        let is_delta = op.config.mode == SubscribableMode::Delta;
        let mut resume_from = if is_backfill && !cursor.is_empty() {
            Some(cursor.clone())
        } else {
            None
        };

        if is_backfill && is_delta {
            if let Some(ref cur) = resume_from {
                if is_delta_cursor_expired(
                    cur,
                    op.config.retention_window_seconds,
                    now_unix_millis(),
                ) {
                    if !self.send_frame(&SubscriptionFrame::Reset {
                        sub_id: sub_id.to_owned(),
                        reason: "cursor_expired".to_owned(),
                    }) {
                        return false;
                    }
                    visible_rows.clear();
                    visible_order.clear();
                    cursor.clear();
                    resume_from = None;
                }
            }
        }

        let caller = self.caller.lock().map(|g| g.clone()).unwrap_or_default();
        let val = match (op.run)(caller, params.clone()).await {
            Ok(v) => v,
            Err(err) => {
                if !is_backfill && err.status == 404 && !visible_rows.is_empty() {
                    let ids: Vec<String> = visible_rows.keys().cloned().collect();
                    visible_rows.clear();
                    visible_order.clear();
                    for id in ids {
                        *seq += 1;
                        let cur = if cursor.is_empty() {
                            format!("{}|{seq}", now_unix_millis())
                        } else {
                            cursor.clone()
                        };
                        if !self.send_frame(&SubscriptionFrame::Gone {
                            sub_id: sub_id.to_owned(),
                            cursor: cur,
                            id,
                        }) {
                            return false;
                        }
                    }
                    return true;
                }
                self.close_sub(sub_id, &err.code, Some(err.status), Some(err.message));
                return false;
            }
        };

        if is_delta {
            let cursor_field = op.config.cursor_field.unwrap_or("updatedAt");
            let max_rows = if is_backfill {
                op.config.effective_max_backfill_rows()
            } else {
                0
            };
            let items = extract_delta_items(&val, cursor_field, max_rows);
            let max_tracked =
                DEFAULT_MAX_TRACKED_VISIBLE_IDS.max(op.config.effective_max_backfill_rows() * 4);
            let mut present_ids = HashSet::with_capacity(items.len());
            let mut watermark = cursor.clone();

            for item in items {
                present_ids.insert(item.id.clone());
                if item.cursor > watermark {
                    watermark = item.cursor.clone();
                }
                let prev = visible_rows.get(&item.id).cloned();
                if prev.is_none() {
                    if visible_rows.len() >= max_tracked {
                        if let Some(oldest) = visible_order.pop_front() {
                            visible_rows.remove(&oldest);
                        }
                    }
                    visible_order.push_back(item.id.clone());
                }
                visible_rows.insert(item.id.clone(), item.hash.clone());
                if is_backfill {
                    if let Some(ref resume) = resume_from {
                        if item.cursor.as_str() <= resume.as_str() {
                            continue;
                        }
                    }
                    if !self.send_frame(&SubscriptionFrame::Item {
                        sub_id: sub_id.to_owned(),
                        cursor: item.cursor,
                        data: item.data,
                    }) {
                        return false;
                    }
                } else if prev.as_deref() != Some(item.hash.as_str())
                    && !self.send_frame(&SubscriptionFrame::Item {
                        sub_id: sub_id.to_owned(),
                        cursor: item.cursor,
                        data: item.data,
                    })
                {
                    return false;
                }
            }

            if !is_backfill {
                let gone_ids: Vec<String> = visible_rows
                    .keys()
                    .filter(|id| !present_ids.contains(*id))
                    .cloned()
                    .collect();
                for id in gone_ids {
                    visible_rows.remove(&id);
                    *seq += 1;
                    let cur = if watermark.is_empty() {
                        format!("{}|{seq}", now_unix_millis())
                    } else {
                        watermark.clone()
                    };
                    if !self.send_frame(&SubscriptionFrame::Gone {
                        sub_id: sub_id.to_owned(),
                        cursor: cur,
                        id,
                    }) {
                        return false;
                    }
                }
            }

            if !watermark.is_empty() {
                *cursor = watermark;
            }
            if is_backfill {
                if cursor.is_empty() {
                    *cursor = format!("{}|0", now_unix_millis());
                }
                if !self.send_frame(&SubscriptionFrame::Eose {
                    sub_id: sub_id.to_owned(),
                    cursor: cursor.clone(),
                }) {
                    return false;
                }
            }
            return true;
        }

        // Snapshot mode over multiplex WebSocket.
        let hash = hash_result(&val);
        if last_hash.as_deref() != Some(hash.as_str()) {
            *last_hash = Some(hash.clone());
            *seq += 1;
            *cursor = format!("{seq}:{hash}");
            if !self.send_frame(&SubscriptionFrame::Snapshot {
                sub_id: sub_id.to_owned(),
                cursor: cursor.clone(),
                data: val,
            }) {
                return false;
            }
        }
        if is_backfill {
            return self.send_frame(&SubscriptionFrame::Eose {
                sub_id: sub_id.to_owned(),
                cursor: cursor.clone(),
            });
        }
        true
    }
}

fn close_all_inner(
    state: &Mutex<SessionState>,
    tx: &OutboundSender<String>,
    code: &str,
    status: Option<u16>,
    message: Option<String>,
) {
    let subs: Vec<(String, ActiveSub)> = {
        let mut guard = lock_session(state);
        if guard.closed {
            return;
        }
        guard.closed = true;
        let ws_code = if code == "unauthorized" || code == "forbidden" {
            4401
        } else {
            1000
        };
        guard.close = Some((ws_code, code.to_owned()));
        guard.subs.drain().collect()
    };
    for (sub_id, sub) in subs {
        sub.cancel.cancel();
        let frame = json!({
            "type": "closed",
            "subId": sub_id,
            "code": code,
            "status": status,
            "message": message,
        })
        .to_string();
        let size = frame.len();
        let _ = tx.push_terminal(frame, size);
    }
    tx.finish();
}

/// Ends a session whose client fell behind (#927): the frames it had not
/// read are dropped, each subscription gets `closed("slow_consumer")`, and
/// the socket closes with 1008.
fn close_slow_consumer(state: &Mutex<SessionState>, tx: &OutboundSender<String>) {
    let subs: Vec<(String, ActiveSub)> = {
        let mut guard = lock_session(state);
        if guard.closed {
            return;
        }
        guard.closed = true;
        guard.close = Some((1008, "slow_consumer".to_owned()));
        guard.subs.drain().collect()
    };
    let mut closing = Vec::with_capacity(subs.len());
    for (sub_id, sub) in subs {
        sub.cancel.cancel();
        let frame = json!({"type": "closed", "subId": sub_id, "code": "slow_consumer"}).to_string();
        let size = frame.len();
        closing.push((frame, size));
    }
    tx.close_with(closing);
}

// The multiplexed socket's route (#927): the upgrade, the frames read and
// written on the upgraded connection, and each subscription's run as a
// request to its operation's route.

/// The longest message a client may send on the socket, its fragments
/// joined: a `SUB` frame's parameters and cursor fit in far less.
const MAX_CLIENT_MESSAGE_BYTES: usize = 1024 * 1024;

/// Headers of the socket's request that a subscription's request to its
/// route does not carry: the upgrade's and the connection's, and its own
/// body's and conditions. Every other one goes on, so the credentials that
/// opened the socket authenticate each run, as a tool call's request
/// carries the MCP endpoint's.
const UNFORWARDED: [&str; 20] = [
    "accept",
    "connection",
    "content-encoding",
    "content-length",
    "content-type",
    "expect",
    "if-match",
    "if-modified-since",
    "if-none-match",
    "if-range",
    "if-unmodified-since",
    "keep-alive",
    "last-event-id",
    "sec-websocket-extensions",
    "sec-websocket-key",
    "sec-websocket-protocol",
    "sec-websocket-version",
    "te",
    "transfer-encoding",
    "upgrade",
];

/// The request a multiplexed subscription's run makes to its operation's
/// route, as the Go server's does: `GET` on `path_template`, the route's
/// path with a `{name}` for each path parameter, a parameter of `params`
/// in the path where the template names it and in the query string
/// otherwise (a list once per item). It carries the socket request's
/// headers but those [`UNFORWARDED`], `Accept: application/json`, and the
/// client address a rate limit counts by ([`crate::ClientIp`], or the peer
/// address).
///
/// The `Err` is a 400 for a path parameter `params` leaves out.
pub fn route_request(
    path_template: &str,
    params: &BTreeMap<String, Value>,
    incoming: &http::request::Parts,
) -> Result<http::Request<bytes::Bytes>, SubscriptionErrorEvent> {
    use crate::mcp::{encode, wire_text, PATH_KEPT, QUERY_KEPT};

    let mut path = path_template.to_owned();
    let mut query: Vec<(String, String)> = Vec::new();
    for (name, value) in params {
        let placeholder = format!("{{{name}}}");
        if path.contains(&placeholder) {
            if !value.is_null() {
                path = path.replace(&placeholder, &encode(&wire_text(value), PATH_KEPT, false));
            }
            continue;
        }
        match value {
            Value::Null => {}
            Value::Array(items) => {
                for item in items {
                    query.push((name.clone(), wire_text(item)));
                }
            }
            single => query.push((name.clone(), wire_text(single))),
        }
    }
    if let Some(start) = path.find('{') {
        let missing = path[start + 1..]
            .split('}')
            .next()
            .unwrap_or_default()
            .to_owned();
        return Err(SubscriptionErrorEvent {
            status: 400,
            code: "bad_request".to_owned(),
            message: format!("The subscription's parameter {missing} is required"),
        });
    }
    for (index, (key, value)) in query.iter().enumerate() {
        path.push(if index == 0 { '?' } else { '&' });
        path.push_str(&encode(key, QUERY_KEPT, true));
        path.push('=');
        path.push_str(&encode(value, QUERY_KEPT, true));
    }
    let uri: http::Uri = path.parse().map_err(|_| SubscriptionErrorEvent {
        status: 400,
        code: "bad_request".to_owned(),
        message: "The subscription's parameters make no request path".to_owned(),
    })?;
    let mut request = http::Request::new(bytes::Bytes::new());
    *request.method_mut() = http::Method::GET;
    *request.uri_mut() = uri;
    let headers = request.headers_mut();
    for (name, value) in &incoming.headers {
        if !UNFORWARDED.contains(&name.as_str()) {
            headers.append(name.clone(), value.clone());
        }
    }
    headers.insert(
        http::header::ACCEPT,
        http::HeaderValue::from_static("application/json"),
    );
    if let Some(ip) = incoming.extensions.get::<crate::ClientIp>() {
        request.extensions_mut().insert(*ip);
    }
    if let Some(peer) = incoming
        .extensions
        .get::<axum::extract::ConnectInfo<std::net::SocketAddr>>()
    {
        request.extensions_mut().insert(*peer);
    }
    Ok(request)
}

/// A [`MultiplexRunFn`] that runs a subscription as a request to its
/// operation's route on `routes` ([`route_request`]), so each run passes
/// the route's own authentication, permissions, rate limit and handler,
/// and answers what the route's JSON answer holds.
pub fn route_run(
    routes: axum::Router,
    path_template: &'static str,
    incoming: Arc<http::request::Parts>,
) -> MultiplexRunFn {
    Arc::new(move |_caller, params| {
        let routes = routes.clone();
        let incoming = Arc::clone(&incoming);
        Box::pin(async move {
            let request = route_request(path_template, &params, &incoming)?;
            let response = crate::handle::handle(&routes, request).await;
            crate::subscribe::extract_subscription_payload(response)
        })
    })
}

/// Whether a comma-separated header of `headers` lists `token`, in any
/// case.
fn header_has_token(
    headers: &http::HeaderMap,
    name: http::header::HeaderName,
    token: &str,
) -> bool {
    headers.get_all(name).iter().any(|value| {
        value.to_str().is_ok_and(|text| {
            text.split(',')
                .any(|part| part.trim().eq_ignore_ascii_case(token))
        })
    })
}

/// Serves the multiplexed subscription socket (#927): answers a WebSocket
/// upgrade of `request` with 101 and runs a [`MultiplexSession`] on the
/// upgraded connection, its configuration made by `configure` from the
/// upgrade request's parts (its headers and extensions, which a
/// subscription's run carries to its route). A request that is no
/// WebSocket upgrade is answered 400.
///
/// On the socket it reads the client's text frames, joined when
/// fragmented, as the session's commands, answers a ping with a pong and a
/// close with a close, and writes the session's frames. When the session
/// ends it sends a close frame with [`MultiplexSession::close_frame`]'s
/// code; when the client goes away it ends the session.
pub fn serve_multiplex_websocket(
    mut request: axum::extract::Request,
    configure: impl FnOnce(Arc<http::request::Parts>) -> MultiplexConfig,
) -> axum::response::Response {
    use http::header::{CONNECTION, SEC_WEBSOCKET_KEY, SEC_WEBSOCKET_VERSION, UPGRADE};

    let headers = request.headers();
    let key = headers
        .get(SEC_WEBSOCKET_KEY)
        .and_then(|value| value.to_str().ok())
        .map(str::to_owned);
    let is_upgrade = request.method() == http::Method::GET
        && header_has_token(headers, UPGRADE, "websocket")
        && header_has_token(headers, CONNECTION, "upgrade")
        && headers
            .get(SEC_WEBSOCKET_VERSION)
            .is_some_and(|version| version.as_bytes() == b"13");
    let Some(key) = key.filter(|_| is_upgrade) else {
        return crate::error_response(crate::ApiError::bad_request(
            "The subscription socket takes a WebSocket upgrade (version 13)",
        ));
    };
    let on_upgrade = hyper::upgrade::on(&mut request);
    let (parts, _body) = request.into_parts();
    let (session, rx) = MultiplexSession::new(configure(Arc::new(parts)));
    tokio::spawn(async move {
        match on_upgrade.await {
            Ok(upgraded) => {
                run_socket(hyper_util::rt::TokioIo::new(upgraded), session, rx).await;
            }
            Err(_) => session.socket_closed(),
        }
    });

    let mut response = axum::response::Response::new(axum::body::Body::empty());
    *response.status_mut() = http::StatusCode::SWITCHING_PROTOCOLS;
    let headers = response.headers_mut();
    headers.insert(UPGRADE, http::HeaderValue::from_static("websocket"));
    headers.insert(CONNECTION, http::HeaderValue::from_static("Upgrade"));
    if let Ok(accept) = http::HeaderValue::from_str(&ws_accept_key(&key)) {
        headers.insert(http::header::SEC_WEBSOCKET_ACCEPT, accept);
    }
    response
}

/// Runs `session` on the upgraded connection `io` until either side ends.
pub async fn run_socket<IO>(
    io: IO,
    session: Arc<MultiplexSession>,
    mut rx: OutboundReceiver<String>,
) where
    IO: tokio::io::AsyncRead + tokio::io::AsyncWrite + Send + 'static,
{
    use tokio::io::AsyncWriteExt;

    let (reader, mut writer) = tokio::io::split(io);
    // The reader's answers to the client's control frames: a pong, a close.
    let (control_tx, mut control_rx) = mpsc::channel::<Vec<u8>>(8);
    let read_session = Arc::clone(&session);
    let read_task = tokio::spawn(async move {
        read_socket(reader, &read_session, &control_tx).await;
        // The client went away or closed: the session's frames have no
        // one to go to.
        read_session.socket_closed();
    });

    loop {
        let (bytes, last) = tokio::select! {
            frame = rx.recv() => match frame {
                Some(text) => (encode_ws_text_frame(text.as_bytes()), false),
                None => {
                    let (code, reason) = session.close_frame();
                    (encode_ws_close_frame(code, &reason), true)
                }
            },
            Some(control) = control_rx.recv() => {
                let last = control.first().is_some_and(|byte| byte & 0x0F == 0x8);
                (control, last)
            }
        };
        if writer.write_all(&bytes).await.is_err() || writer.flush().await.is_err() || last {
            break;
        }
    }
    session.socket_closed();
    read_task.abort();
    let _ = writer.shutdown().await;
}

/// Reads the client's frames into `session` until the client closes the
/// socket or it ends.
async fn read_socket<R>(
    mut reader: R,
    session: &Arc<MultiplexSession>,
    control: &mpsc::Sender<Vec<u8>>,
) where
    R: tokio::io::AsyncRead + Unpin,
{
    use tokio::io::AsyncReadExt;

    let mut buffer: Vec<u8> = Vec::new();
    let mut chunk = vec![0u8; 16 * 1024];
    // A fragmented message's frames so far.
    let mut message: Option<Vec<u8>> = None;
    loop {
        while let Some((opcode, payload, used)) = decode_ws_frame(&buffer) {
            let fin = buffer[0] & 0x80 != 0;
            buffer.drain(..used);
            match opcode {
                0x1 | 0x2 if fin => deliver(session, payload).await,
                0x1 | 0x2 => message = Some(payload),
                0x0 => {
                    let Some(mut joined) = message.take() else {
                        continue;
                    };
                    joined.extend_from_slice(&payload);
                    if joined.len() > MAX_CLIENT_MESSAGE_BYTES {
                        let _ = control
                            .send(encode_ws_close_frame(1009, "message too big"))
                            .await;
                        return;
                    }
                    if fin {
                        deliver(session, joined).await;
                    } else {
                        message = Some(joined);
                    }
                }
                0x8 => {
                    let _ = control.send(encode_ws_close_frame(1000, "")).await;
                    return;
                }
                0x9 => {
                    let _ = control.send(encode_ws_frame(0xA, &payload)).await;
                }
                _ => {}
            }
        }
        if buffer.len() > MAX_CLIENT_MESSAGE_BYTES + 16 {
            let _ = control
                .send(encode_ws_close_frame(1009, "message too big"))
                .await;
            return;
        }
        match reader.read(&mut chunk).await {
            Ok(0) | Err(_) => return,
            Ok(read) => buffer.extend_from_slice(&chunk[..read]),
        }
    }
}

async fn deliver(session: &Arc<MultiplexSession>, payload: Vec<u8>) {
    match String::from_utf8(payload) {
        Ok(text) => session.handle_message(&text).await,
        Err(_) => session.handle_message("").await,
    }
}
