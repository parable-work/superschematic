//! MCP Events extension (`io.modelcontextprotocol/events`, SEP-3415).
//!
//! Matches the TypeScript (`mcp-events.ts`) and Go (`events.go`) runtimes:
//! `events/list`, `events/poll`, `events/stream`, `events/subscribe`,
//! `events/unsubscribe`, Standard Webhooks signing/verification, and SSRF
//! validation on outbound webhook callback URLs.

use super::tasks::{rfc3339_ms, system_now_ms};
use super::webhook_policy::WebhookPolicy;
use async_trait::async_trait;
use aws_lc_rs::hmac;
use base64::engine::general_purpose::STANDARD;
use base64::Engine as _;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use std::collections::{HashMap, HashSet};
use std::fmt;
use std::sync::{Arc, Mutex, PoisonError};

/// The SEP-3415 MCP Events extension identifier.
pub const MCP_EVENTS_EXTENSION: &str = "io.modelcontextprotocol/events";

pub const EVENT_DELIVERY_POLL: &str = "poll";
pub const EVENT_DELIVERY_PUSH: &str = "push";
pub const EVENT_DELIVERY_WEBHOOK: &str = "webhook";

/// Default maximum TTL for webhook subscriptions (24 hours).
pub const DEFAULT_EVENT_WEBHOOK_MAX_TTL_SECONDS: u64 = 86_400;

/// Default replay tolerance window for Standard Webhooks verification (5 min).
pub const DEFAULT_STANDARD_WEBHOOK_TOLERANCE_SECONDS: u64 = 300;

const INVALID_PARAMS: i64 = -32602;

/// One event descriptor returned by `events/list` (SEP-3415).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EventDefinition {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    pub input_schema: Value,
    pub payload_schema: Value,
    pub delivery_modes: Vec<String>,
    /// The permissions a caller needs to see the event, any one of them
    /// as a route's are checked; empty for any caller. Never sent.
    #[serde(default, skip_serializing)]
    pub required_permissions: Vec<String>,
    /// How long the event's occurrences stay in a durable log, in seconds;
    /// the log's default when `None`. Never sent.
    #[serde(default, skip_serializing)]
    pub retention_seconds: Option<u64>,
}

/// One event occurrence returned by `events/poll`, `events/stream`, or
/// delivered via Standard Webhooks.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EventOccurrence {
    pub event_id: String,
    pub name: String,
    pub timestamp: String,
    pub data: Value,
    pub cursor: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub truncated: bool,
}

fn is_false(flag: &bool) -> bool {
    !*flag
}

/// Parameters for `events/poll`.
#[derive(Clone, Debug)]
pub struct EventPollRequest {
    pub name: String,
    pub arguments: Map<String, Value>,
    pub cursor: Option<String>,
    pub limit: Option<usize>,
}

/// Result of `events/poll`.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EventPollResult {
    pub events: Vec<EventOccurrence>,
    pub cursor: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub truncated: bool,
}

/// Parameters for `events/stream`.
#[derive(Clone, Debug)]
pub struct EventStreamRequest {
    pub name: String,
    pub arguments: Map<String, Value>,
    pub cursor: Option<String>,
}

/// Result of `events/stream` collection for SSE framing.
#[derive(Clone, Debug, PartialEq)]
pub struct EventStreamResult {
    pub events: Vec<EventOccurrence>,
    pub cursor: String,
}

/// Parameters for `events/subscribe`.
#[derive(Clone, Debug)]
pub struct EventSubscribeRequest {
    pub name: String,
    pub arguments: Map<String, Value>,
    pub callback_url: String,
    pub secret: String,
    pub ttl_seconds: Option<u64>,
}

/// Result of `events/subscribe`.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EventSubscribeResult {
    pub subscription_id: String,
    pub expires_at: String,
    pub cursor: String,
}

/// Result of `events/unsubscribe`.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EventUnsubscribeResult {
    pub unsubscribed: bool,
}

/// Error returned by an [`EventSet`] that maps directly to a JSON-RPC error.
#[derive(Clone, Debug)]
pub struct EventError {
    pub code: i64,
    pub message: String,
    pub data: Option<Value>,
}

impl EventError {
    pub fn invalid_params(message: impl Into<String>) -> Self {
        Self {
            code: INVALID_PARAMS,
            message: message.into(),
            data: None,
        }
    }
}

impl fmt::Display for EventError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for EventError {}

/// Backend wired into [`super::Options::events`] and
/// [`super::EndpointOptions::events`] for SEP-3415.
#[async_trait]
pub trait EventSet: Send + Sync {
    fn delivery_modes(&self) -> Vec<String>;
    async fn list(&self, caller: &str) -> Result<Vec<EventDefinition>, EventError>;
    async fn poll(
        &self,
        caller: &str,
        req: EventPollRequest,
    ) -> Result<EventPollResult, EventError>;
    async fn stream(
        &self,
        caller: &str,
        req: EventStreamRequest,
    ) -> Result<EventStreamResult, EventError>;
    async fn subscribe(
        &self,
        caller: &str,
        req: EventSubscribeRequest,
    ) -> Result<EventSubscribeResult, EventError>;
    async fn unsubscribe(
        &self,
        caller: &str,
        subscription_id: &str,
    ) -> Result<EventUnsubscribeResult, EventError>;

    /// `events/poll` from `reader`, whose principal a set that checks an
    /// occurrence's row reads it as; [`EventSet::poll`] as its caller unless
    /// the set says otherwise.
    async fn poll_as(
        &self,
        reader: &EventSubscriber,
        req: EventPollRequest,
    ) -> Result<EventPollResult, EventError> {
        self.poll(&reader.caller, req).await
    }

    /// `events/stream` from `reader`; [`EventSet::stream`] as its caller
    /// unless the set says otherwise.
    async fn stream_as(
        &self,
        reader: &EventSubscriber,
        req: EventStreamRequest,
    ) -> Result<EventStreamResult, EventError> {
        self.stream(&reader.caller, req).await
    }

    /// `events/subscribe` from `subscriber`, whom a set that keeps its
    /// subscriptions records (#1106); [`EventSet::subscribe`] as its caller
    /// unless the set says otherwise.
    async fn subscribe_as(
        &self,
        subscriber: &EventSubscriber,
        req: EventSubscribeRequest,
    ) -> Result<EventSubscribeResult, EventError> {
        self.subscribe(&subscriber.caller, req).await
    }
}

/// Who subscribes to an event or reads it (#1106), which a webhook
/// subscription's `callerSubject` holds as JSON, as Go's `EventSubscriber`
/// and TypeScript's `McpEventSubscriber` do: the caller as the endpoint
/// names it, which `events/unsubscribe` matches; the principal's subject
/// and kind (`user`, `party`, `agent`); and the permissions its roles gave
/// it, an API key's narrowing kept. A bridged occurrence is delivered to a
/// subscriber whose permissions, narrowed to the roles a user holds now,
/// pass the event's check, and who reads the occurrence's row.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EventSubscriber {
    pub caller: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub subject: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub kind: String,
    #[serde(default)]
    pub permissions: Vec<String>,
}

impl EventSubscriber {
    /// The caller alone, with no principal and no permissions.
    pub fn caller_only(caller: impl Into<String>) -> Self {
        Self {
            caller: caller.into(),
            ..Self::default()
        }
    }

    /// The subscriber of a request from `caller`, whose principal is
    /// `principal`.
    pub fn of(caller: impl Into<String>, principal: Option<&crate::auth::Principal>) -> Self {
        let mut subscriber = Self::caller_only(caller);
        // A subscription outlives its request, and a share link may end
        // before it (#1360): a link alone subscribes as nobody.
        if let Some(principal) = principal.filter(|principal| !principal.is_link()) {
            subscriber.subject.clone_from(&principal.subject);
            if !principal.subject.is_empty() {
                subscriber.kind = principal.kind.as_str().to_owned();
            }
            subscriber.permissions.clone_from(&principal.permissions);
        }
        subscriber
    }

    /// A subscription's recorded `callerSubject`: the JSON of a subscriber,
    /// or, for a row written before it was, the caller alone.
    pub fn parse(recorded: &str) -> Self {
        if recorded.trim_start().starts_with('{') {
            if let Ok(subscriber) = serde_json::from_str::<Self>(recorded) {
                if !subscriber.caller.is_empty() {
                    return subscriber;
                }
            }
        }
        Self::caller_only(recorded)
    }

    /// The subscriber as its row's `callerSubject` holds it.
    pub fn recorded(&self) -> String {
        serde_json::to_string(self).unwrap_or_default()
    }
}

/// What a webhook delivery POSTs (#1106): the occurrence, as `events/poll`
/// answers one, and the subscription it is delivered to, as Go's
/// `WebhookBody` and TypeScript's `McpWebhookBody` are.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WebhookBody {
    pub subscription_id: String,
    #[serde(flatten)]
    pub occurrence: EventOccurrence,
}

/// The namespace an event id that is no UUID is named in, Go's and
/// TypeScript's, so the same id names the same row's `eventId` every time.
pub const EVENT_ID_NAMESPACE: uuid::Uuid = uuid::uuid!("6f0f6f4e-7a52-5d0b-9a39-2f1c4c5e8d10");

/// The UUID an event id is kept as (#1106), Go's `EventRowID`: the id
/// itself when it is a UUID, hyphenated or base62, and otherwise its
/// name-based (version 5) UUID in [`EVENT_ID_NAMESPACE`], so an id that is
/// no UUID deduplicates as itself; a fresh random one for an empty id.
pub fn event_row_id(event_id: &str) -> String {
    if event_id.is_empty() {
        return uuid::Uuid::new_v4().to_string();
    }
    // Go's forms of a UUID: hyphenated, or base62 of up to 22 characters.
    if event_id.len() == 36 || event_id.len() <= 22 {
        if let Some(id) = crate::uuid62::parse_uuid(event_id) {
            return id.to_string();
        }
    }
    let mut hashed = aws_lc_rs::digest::Context::new(&aws_lc_rs::digest::SHA1_FOR_LEGACY_USE_ONLY);
    hashed.update(EVENT_ID_NAMESPACE.as_bytes());
    hashed.update(event_id.as_bytes());
    let digest = hashed.finish();
    let mut bytes = [0u8; 16];
    bytes.copy_from_slice(&digest.as_ref()[..16]);
    uuid::Builder::from_sha1_bytes(bytes)
        .into_uuid()
        .to_string()
}

/// The three Standard Webhooks headers.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StandardWebhookHeaders {
    pub webhook_id: String,
    pub webhook_timestamp: String,
    pub webhook_signature: String,
}

pub(super) fn decode_standard_webhook_secret(secret: &str) -> Result<Vec<u8>, EventError> {
    if let Some(encoded) = secret.strip_prefix("whsec_") {
        STANDARD
            .decode(encoded)
            .map_err(|e| EventError::invalid_params(format!("Invalid whsec_ secret: {e}")))
    } else {
        Ok(secret.as_bytes().to_vec())
    }
}

/// Signs `raw_body` per the Standard Webhooks specification:
///
/// `webhook-signature = v1,<base64(HMAC-SHA256(key, webhookId + "." + timestamp + "." + rawBody))>`
pub fn sign_standard_webhook(
    secret: &str,
    webhook_id: &str,
    timestamp_seconds: i64,
    raw_body: &[u8],
) -> Result<StandardWebhookHeaders, EventError> {
    sign_standard_webhook_with(&[secret], webhook_id, timestamp_seconds, raw_body)
}

/// Signs `raw_body` as [`sign_standard_webhook`] does with each of
/// `secrets`, in their order: `webhook-signature` holds the signatures
/// separated by a space, which is how Standard Webhooks sends those of two
/// secrets while one takes the other's place (#821).
/// [`verify_standard_webhook`] takes the header with any one of them.
pub fn sign_standard_webhook_with(
    secrets: &[&str],
    webhook_id: &str,
    timestamp_seconds: i64,
    raw_body: &[u8],
) -> Result<StandardWebhookHeaders, EventError> {
    let ts_str = timestamp_seconds.to_string();
    let mut signatures = Vec::with_capacity(secrets.len());
    for secret in secrets {
        let key_bytes = decode_standard_webhook_secret(secret)?;
        let key = hmac::Key::new(hmac::HMAC_SHA256, &key_bytes);
        let mut ctx = hmac::Context::with_key(&key);
        ctx.update(webhook_id.as_bytes());
        ctx.update(b".");
        ctx.update(ts_str.as_bytes());
        ctx.update(b".");
        ctx.update(raw_body);
        signatures.push(format!("v1,{}", STANDARD.encode(ctx.sign().as_ref())));
    }
    Ok(StandardWebhookHeaders {
        webhook_id: webhook_id.to_owned(),
        webhook_timestamp: ts_str,
        webhook_signature: signatures.join(" "),
    })
}

/// Verifies Standard Webhooks headers against `raw_body` and a replay window
/// around `now_seconds`.
pub fn verify_standard_webhook(
    secret: &str,
    headers: &HashMap<String, String>,
    raw_body: &[u8],
    now_seconds: i64,
    tolerance_seconds: u64,
) -> bool {
    let Some(id) = headers.get("webhook-id").filter(|s| !s.is_empty()) else {
        return false;
    };
    let Some(ts_raw) = headers.get("webhook-timestamp").filter(|s| !s.is_empty()) else {
        return false;
    };
    let Some(sig_header) = headers.get("webhook-signature").filter(|s| !s.is_empty()) else {
        return false;
    };
    let Ok(ts) = ts_raw.parse::<i64>() else {
        return false;
    };
    let tol = if tolerance_seconds == 0 {
        DEFAULT_STANDARD_WEBHOOK_TOLERANCE_SECONDS
    } else {
        tolerance_seconds
    };
    if now_seconds.abs_diff(ts) > tol {
        return false;
    }
    let Ok(key_bytes) = decode_standard_webhook_secret(secret) else {
        return false;
    };
    let key = hmac::Key::new(hmac::HMAC_SHA256, &key_bytes);
    let mut payload = Vec::with_capacity(id.len() + ts_raw.len() + 2 + raw_body.len());
    payload.extend_from_slice(id.as_bytes());
    payload.push(b'.');
    payload.extend_from_slice(ts_raw.as_bytes());
    payload.push(b'.');
    payload.extend_from_slice(raw_body);
    for part in sig_header.split_whitespace() {
        if let Some(b64) = part.strip_prefix("v1,") {
            if let Ok(sig_bytes) = STANDARD.decode(b64) {
                if hmac::verify(&key, &payload, &sig_bytes).is_ok() {
                    return true;
                }
            }
        }
    }
    false
}

/// Validates an outbound webhook callback URL against SSRF rules:
/// HTTPS required (unless `allow_insecure_localhost`), no embedded credentials,
/// and no localhost, private, link-local, CGNAT, multicast, or cloud metadata
/// hosts/IPs: [`WebhookPolicy`]'s default, with http and https to
/// localhost, 127.0.0.1 and ::1 when `allow_insecure_localhost`.
pub fn validate_webhook_callback_url(
    raw_url: &str,
    allow_insecure_localhost: bool,
) -> Result<(), EventError> {
    validate_webhook_callback_url_with_policy(
        raw_url,
        &WebhookPolicy {
            allow_insecure_localhost,
            ..WebhookPolicy::default()
        },
    )
}

/// Validates a callback URL against a policy, refusing it as invalid
/// params whose data names the refusal's reason.
pub fn validate_webhook_callback_url_with_policy(
    raw_url: &str,
    policy: &WebhookPolicy,
) -> Result<(), EventError> {
    policy.check_url(raw_url).map_err(|refusal| EventError {
        code: INVALID_PARAMS,
        message: format!("callbackUrl refused: {refusal}"),
        data: Some(serde_json::json!({ "reason": refusal.reason.as_str() })),
    })
}

/// Clock returning Unix milliseconds.
pub type EventClock = Arc<dyn Fn() -> u64 + Send + Sync>;

/// Caller authorization predicate for event definitions.
pub type EventAuthorizer = Arc<dyn Fn(&str, &EventDefinition) -> bool + Send + Sync>;

/// Filter matching predicate for event occurrences.
pub type EventFilterMatcher = Arc<dyn Fn(&Map<String, Value>, &Value) -> bool + Send + Sync>;

#[derive(Clone)]
struct StoredEvent {
    seq: u64,
    event_id: String,
    name: String,
    timestamp: String,
    data: Value,
    allowed_callers: Vec<String>,
}

struct StoredSubscription {
    _subscription_id: String,
    caller: String,
    _name: String,
    _args: Map<String, Value>,
    _callback_url: String,
    _secret: String,
    _expires_at_ms: u64,
}

struct EventStoreState {
    log: Vec<StoredEvent>,
    subscriptions: HashMap<String, StoredSubscription>,
    next_seq: u64,
    min_seq: u64,
}

/// In-memory [`EventSet`] supporting `events/list`, `events/poll`,
/// `events/stream`, `events/subscribe`, and `events/unsubscribe`.
pub struct MemoryEventStore {
    order: Vec<String>,
    defs: HashMap<String, EventDefinition>,
    max_retained: usize,
    webhook_max_ttl_seconds: u64,
    webhook_policy: WebhookPolicy,
    clock: EventClock,
    authorize: EventAuthorizer,
    match_filter: EventFilterMatcher,
    state: Mutex<EventStoreState>,
}

impl MemoryEventStore {
    pub fn new(definitions: Vec<EventDefinition>) -> Self {
        let mut order = Vec::with_capacity(definitions.len());
        let mut defs = HashMap::with_capacity(definitions.len());
        for def in definitions {
            order.push(def.name.clone());
            defs.insert(def.name.clone(), def);
        }
        Self {
            order,
            defs,
            max_retained: 1000,
            webhook_max_ttl_seconds: DEFAULT_EVENT_WEBHOOK_MAX_TTL_SECONDS,
            webhook_policy: WebhookPolicy::default(),
            clock: Arc::new(system_now_ms),
            authorize: Arc::new(|_, _| true),
            match_filter: Arc::new(default_event_filter_match),
            state: Mutex::new(EventStoreState {
                log: Vec::new(),
                subscriptions: HashMap::new(),
                next_seq: 1,
                min_seq: 1,
            }),
        }
    }

    #[must_use]
    pub fn with_max_retained(mut self, max_retained: usize) -> Self {
        if max_retained > 0 {
            self.max_retained = max_retained;
        }
        self
    }

    #[must_use]
    pub fn with_webhook_max_ttl_seconds(mut self, seconds: u64) -> Self {
        if seconds > 0 {
            self.webhook_max_ttl_seconds = seconds;
        }
        self
    }

    #[must_use]
    pub fn with_allow_insecure_localhost(mut self, allow: bool) -> Self {
        self.webhook_policy.allow_insecure_localhost = allow;
        self
    }

    /// Checks callback URLs against `policy` (the default policy unless
    /// set); [`Self::with_allow_insecure_localhost`] adds to it.
    #[must_use]
    pub fn with_webhook_policy(mut self, policy: WebhookPolicy) -> Self {
        let localhost = self.webhook_policy.allow_insecure_localhost;
        self.webhook_policy = policy;
        self.webhook_policy.allow_insecure_localhost |= localhost;
        self
    }

    #[must_use]
    pub fn with_clock(mut self, clock: EventClock) -> Self {
        self.clock = clock;
        self
    }

    #[must_use]
    pub fn with_authorizer(mut self, authorize: EventAuthorizer) -> Self {
        self.authorize = authorize;
        self
    }

    #[must_use]
    pub fn with_filter_matcher(mut self, matcher: EventFilterMatcher) -> Self {
        self.match_filter = matcher;
        self
    }

    /// Publishes an event occurrence into the retained log.
    pub fn publish(
        &self,
        name: impl Into<String>,
        data: Value,
        event_id: Option<String>,
        timestamp: Option<String>,
        allowed_callers: Vec<String>,
    ) -> EventOccurrence {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let seq = state.next_seq;
        state.next_seq += 1;
        let name = name.into();
        let event_id = event_id.unwrap_or_else(|| format!("evt_{seq}"));
        let timestamp = timestamp.unwrap_or_else(|| rfc3339_ms((self.clock)()));
        let stored = StoredEvent {
            seq,
            event_id: event_id.clone(),
            name: name.clone(),
            timestamp: timestamp.clone(),
            data: data.clone(),
            allowed_callers,
        };
        state.log.push(stored);
        while state.log.len() > self.max_retained {
            state.log.remove(0);
            state.min_seq = state.log.first().map_or(state.next_seq, |e| e.seq);
        }
        EventOccurrence {
            event_id,
            name,
            timestamp,
            data,
            cursor: seq.to_string(),
            truncated: false,
        }
    }

    fn require_event(
        &self,
        caller: &str,
        name: &str,
        mode: &str,
    ) -> Result<&EventDefinition, EventError> {
        let Some(def) = self.defs.get(name) else {
            return Err(EventError::invalid_params(format!(
                "Unknown event: {name:?}"
            )));
        };
        if !(self.authorize)(caller, def) {
            return Err(EventError::invalid_params(format!(
                "Unknown event: {name:?}"
            )));
        }
        if !def.delivery_modes.iter().any(|m| m == mode) {
            return Err(EventError::invalid_params(format!(
                "Event {name:?} does not support delivery mode {mode:?}"
            )));
        }
        Ok(def)
    }
}

#[async_trait]
impl EventSet for MemoryEventStore {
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
        let state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let watermark = state.next_seq.saturating_sub(1);
        let Some(cursor) = req.cursor else {
            return Ok(EventPollResult {
                events: Vec::new(),
                cursor: watermark.to_string(),
                truncated: false,
            });
        };
        let after_seq = parse_event_cursor(&cursor)?;
        let truncated =
            !state.log.is_empty() && after_seq > 0 && after_seq < state.min_seq.saturating_sub(1);
        let limit = req.limit.filter(|l| *l > 0).unwrap_or(100);
        let mut matched = Vec::new();
        for entry in &state.log {
            if entry.seq <= after_seq {
                continue;
            }
            if entry.name != req.name {
                continue;
            }
            if !entry.allowed_callers.is_empty()
                && !entry.allowed_callers.iter().any(|c| c == caller)
            {
                continue;
            }
            if !(self.match_filter)(&req.arguments, &entry.data) {
                continue;
            }
            matched.push(EventOccurrence {
                event_id: entry.event_id.clone(),
                name: entry.name.clone(),
                timestamp: entry.timestamp.clone(),
                data: entry.data.clone(),
                cursor: entry.seq.to_string(),
                truncated: truncated && matched.is_empty(),
            });
            if matched.len() >= limit {
                break;
            }
        }
        let out_cursor = matched.last().map_or_else(
            || after_seq.max(watermark).to_string(),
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
        let state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let mut last_seq = state.next_seq.saturating_sub(1);
        if let Some(ref cursor) = req.cursor {
            last_seq = parse_event_cursor(cursor)?;
        }
        let mut matched = Vec::new();
        for entry in &state.log {
            if entry.seq <= last_seq {
                continue;
            }
            last_seq = entry.seq;
            if entry.name != req.name {
                continue;
            }
            if !entry.allowed_callers.is_empty()
                && !entry.allowed_callers.iter().any(|c| c == caller)
            {
                continue;
            }
            if !(self.match_filter)(&req.arguments, &entry.data) {
                continue;
            }
            matched.push(EventOccurrence {
                event_id: entry.event_id.clone(),
                name: entry.name.clone(),
                timestamp: entry.timestamp.clone(),
                data: entry.data.clone(),
                cursor: entry.seq.to_string(),
                truncated: false,
            });
        }
        Ok(EventStreamResult {
            events: matched,
            cursor: last_seq.to_string(),
        })
    }

    async fn subscribe(
        &self,
        caller: &str,
        req: EventSubscribeRequest,
    ) -> Result<EventSubscribeResult, EventError> {
        self.require_event(caller, &req.name, EVENT_DELIVERY_WEBHOOK)?;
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
        let now_ms = (self.clock)();
        let expires_at_ms = now_ms.saturating_add(ttl_sec.saturating_mul(1000));
        let sub_id = format!("sub_{}", uuid::Uuid::new_v4().simple());
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let cursor = state.next_seq.saturating_sub(1).to_string();
        state.subscriptions.insert(
            sub_id.clone(),
            StoredSubscription {
                _subscription_id: sub_id.clone(),
                caller: caller.to_owned(),
                _name: req.name,
                _args: req.arguments,
                _callback_url: req.callback_url,
                _secret: req.secret,
                _expires_at_ms: expires_at_ms,
            },
        );
        Ok(EventSubscribeResult {
            subscription_id: sub_id,
            expires_at: rfc3339_ms(expires_at_ms),
            cursor,
        })
    }

    async fn unsubscribe(
        &self,
        caller: &str,
        subscription_id: &str,
    ) -> Result<EventUnsubscribeResult, EventError> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let matches = state
            .subscriptions
            .get(subscription_id)
            .is_some_and(|s| s.caller == caller);
        if !matches {
            return Ok(EventUnsubscribeResult {
                unsubscribed: false,
            });
        }
        state.subscriptions.remove(subscription_id);
        Ok(EventUnsubscribeResult { unsubscribed: true })
    }
}

pub(super) fn parse_event_cursor(cursor: &str) -> Result<u64, EventError> {
    if cursor.is_empty() || !cursor.bytes().all(|b| b.is_ascii_digit()) {
        return Err(EventError::invalid_params(format!(
            "Invalid event cursor: {cursor:?}"
        )));
    }
    cursor
        .parse::<u64>()
        .map_err(|_| EventError::invalid_params(format!("Invalid event cursor: {cursor:?}")))
}

/// The default match of a poll's or a stream's arguments against an
/// occurrence's payload: each non-null argument equals the payload's member
/// of its name, as JSON or as text.
pub fn default_event_filter_match(args: &Map<String, Value>, data: &Value) -> bool {
    if args.is_empty() {
        return true;
    }
    let Some(obj) = data.as_object() else {
        return false;
    };
    for (k, v) in args {
        if v.is_null() {
            continue;
        }
        let Some(actual) = obj.get(k) else {
            return false;
        };
        if actual != v && value_to_string(actual) != value_to_string(v) {
            return false;
        }
    }
    true
}

fn value_to_string(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

#[cfg(test)]
mod event_id_tests {
    use super::{event_row_id, EventSubscriber};

    #[test]
    fn event_row_id_names_an_id_as_go_does() {
        // uuid.NewSHA1(eventIDNamespace, id) in Go.
        assert_eq!(
            event_row_id("evt-7/ticket.changed"),
            "f4b5521f-771b-59f6-98c5-b61924d0aa15"
        );
        assert_eq!(
            event_row_id("0b9f6f0e-1d2a-4b8e-9c3a-5e6f7a8b9c0d/ticket.changed"),
            "3283527f-17bc-5f2d-ae0a-e16e1663ca76"
        );
        // A UUID is itself.
        assert_eq!(
            event_row_id("0b9f6f0e-1d2a-4b8e-9c3a-5e6f7a8b9c0d"),
            "0b9f6f0e-1d2a-4b8e-9c3a-5e6f7a8b9c0d"
        );
        assert_ne!(event_row_id(""), event_row_id(""));
    }

    #[test]
    fn subscriber_round_trips_and_reads_a_legacy_caller() {
        let subscriber = EventSubscriber {
            caller: "user:dana".to_owned(),
            subject: "dana".to_owned(),
            kind: "user".to_owned(),
            permissions: vec!["tickets.read".to_owned()],
        };
        assert_eq!(EventSubscriber::parse(&subscriber.recorded()), subscriber);
        assert_eq!(
            EventSubscriber::parse("user:dana"),
            EventSubscriber::caller_only("user:dana")
        );
        assert_eq!(EventSubscriber::parse("").caller, "");
    }
}
