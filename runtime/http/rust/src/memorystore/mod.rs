//! The memory store (D75): a Redis or Valkey server that the replicas of a
//! stack's servers, jobs and workers share, and whose loss costs a sample,
//! never a record. The twin of the Go runtime's `memorystore` package and
//! of the TypeScript runtime's `MemoryStore`.
//!
//! An API lists the stores it uses in its config's `memoryStores`, and the
//! generated `Deps` holds an `Arc<dyn MemoryStore>` per listed store. The
//! generated entrypoint opens each store once: the `memorystore-redis`
//! feature's [`redis`] client when the store's field is set, else a
//! [`DisabledMemoryStore`]. Nothing in this module needs a feature, so an
//! API crate that names it builds without a Redis client.
//!
//! A caller never builds a name. The store's schema declares each channel
//! and key, and its generated definitions crate gives one value per
//! declaration whose `for_` takes the parts in order and returns the
//! typed [`Channel`], [`Key`] or, for a set whose members each expire,
//! [`MemberSet`] here:
//!
//! ```ignore
//! let changed = shop_cache::STOCK_CHANGED.for_(&product_id)?;
//! changed.publish(&*deps.shop_cache, &Signal).await?;
//! ```
//!
//! Three rules hold:
//! - The store holds no fact. A channel carries a wake-up or a sample a
//!   replica can lose, and every key expires.
//! - A disabled or unreachable store refuses every call at once with
//!   [`MemoryStoreError::Unavailable`], and the caller takes the path it had
//!   before the store existed.
//! - No log line holds the server's URL, a token, a part's value or a
//!   set's member.
//!
//! A full name is `<prefix>:<name>`: the prefix is the store's name, or
//! `<store>@<member>` in a member of a parameterized environment, and a
//! [`Ref`]'s name is the declaration then `:<part>` for each part. Every
//! segment is checked ([`check_segment`]) and refused, never escaped.

use std::collections::HashMap;
use std::fmt;
use std::marker::PhantomData;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Deserializer, Serialize, Serializer};

use crate::tenancy::TenantContext;

mod metrics;
#[cfg(feature = "memorystore-redis")]
pub mod redis;
#[cfg(test)]
mod tests;

pub use metrics::{
    ATTR_DECLARATION, ATTR_OP, ATTR_OUTCOME, ATTR_STORE, METRIC_CONNECTION_UP,
    METRIC_DECODE_FAILURE, METRIC_KEY, METRIC_PUBLISH, METRIC_RECEIVE, OP_ADD, OP_CLAIM, OP_COUNT,
    OP_DELETE, OP_INCREMENT, OP_MEMBERS, OP_REMOVE, OUTCOME_CANCELED, OUTCOME_ERROR, OUTCOME_OK,
    OUTCOME_TOO_LARGE, OUTCOME_UNAVAILABLE,
};

/// The most bytes one segment holds: a store's name, a member's, a
/// declaration's and each part's value.
pub const SEGMENT_MAX_BYTES: usize = 128;

/// The most bytes one encoded message holds: 64 KiB. A larger message is
/// refused before it is sent.
pub const MAX_MESSAGE_BYTES: usize = 64 * 1024;

/// The longest TTL a key may have: seven days.
pub const MAX_TTL: Duration = Duration::from_secs(7 * 24 * 60 * 60);

/// The most members a set may declare.
pub const MAX_SET_MEMBERS: usize = 1024;

/// The reserved declaration the core makes in every MemoryStore schema:
/// the counters of the shared rate limit of each API whose
/// `rateLimitStore` the store is.
pub const RATE_LIMIT_DECLARATION: &str = "rate-limit";

/// The reserved declaration the core makes in every MemoryStore schema:
/// the single-use claims of MCP confirmation tokens shared across replicas (#668).
pub const MCP_CONFIRMATION_DECLARATION: &str = "mcp-confirmation";

/// The reserved declaration the core makes in every MemoryStore schema:
/// the channel on which the subscription hubs of the replicas of every
/// server over one database share the notices of its writes (#696), one
/// channel per database.
pub const SUBSCRIPTION_CHANGES_DECLARATION: &str = "subscription-changes";

/// What [`RATE_LIMIT_DECLARATION`]'s counter TTL adds to two windows.
pub const RATE_LIMIT_SLACK: Duration = Duration::from_secs(5);

/// Why a memory store refused a call.
#[derive(Clone, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub enum MemoryStoreError {
    /// The store is disabled, closed or not connected, or the call failed
    /// on the connection. It is returned at once while the store is
    /// unavailable; the caller takes its fallback path.
    Unavailable,
    /// A segment of a name is refused: empty, too long, or holding a
    /// separator, a glob character, `@`, `\` or a control byte. The
    /// message names the declaration and the part's position, never its
    /// value.
    Name(String),
    /// A key's TTL is under one millisecond or over its maximum.
    Ttl(String),
    /// A set's `maxMembers` is under one or over [`MAX_SET_MEMBERS`].
    Members(String),
    /// A message is over [`MAX_MESSAGE_BYTES`] encoded: its size.
    TooLarge(usize),
    /// A message could not be encoded.
    Encode(String),
    /// The server refused the command with a reply, such as an
    /// out-of-memory refusal. The store stays available.
    Failed(String),
    /// A connection the store cannot use: opening refuses it, and the
    /// entrypoint runs the store disabled. The message holds no URL.
    Config(String),
}

impl fmt::Display for MemoryStoreError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Unavailable => f.write_str("memory store unavailable"),
            Self::Name(message) => write!(f, "memory store name: {message}"),
            Self::Ttl(message) => write!(f, "memory store TTL: {message}"),
            Self::Members(message) => write!(f, "memory store set: {message}"),
            Self::TooLarge(bytes) => write!(
                f,
                "memory store message is {bytes} bytes, over the {MAX_MESSAGE_BYTES} byte limit"
            ),
            Self::Encode(message) => write!(f, "memory store message: {message}"),
            Self::Failed(message) => write!(f, "memory store: {message}"),
            Self::Config(message) => write!(f, "memory store connection: {message}"),
        }
    }
}

impl std::error::Error for MemoryStoreError {}

impl MemoryStoreError {
    /// Whether the error is [`MemoryStoreError::Unavailable`].
    pub fn is_unavailable(&self) -> bool {
        matches!(self, Self::Unavailable)
    }
}

/// A channel or a key in a store: its declaration's name, which metrics
/// and logs carry, and its name without the store's prefix
/// (`stock-changed:<part>`), which the store prepends `<prefix>:` to.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct Ref {
    pub declaration: String,
    pub name: String,
}

impl Ref {
    pub fn new(declaration: impl Into<String>, name: impl Into<String>) -> Self {
        Self {
            declaration: declaration.into(),
            name: name.into(),
        }
    }
}

/// What a subscription calls with each message's bytes. It runs on the
/// store's one receiving task, in order: it returns quickly, and hands
/// slow work to a task of its own.
pub type Handler = Arc<dyn Fn(&[u8]) + Send + Sync>;

/// Hook that records a typed channel's decode failure by declaration name.
#[doc(hidden)]
pub type DecodeFailureRecorder = Arc<dyn Fn(&str) + Send + Sync>;

/// A subscription to a channel. Dropping it, or [`Subscription::unsubscribe`],
/// stops its handler; the store unsubscribes from the channel when its last
/// subscription stops.
#[must_use = "a subscription stops when it is dropped"]
pub struct Subscription {
    cancel: Option<Box<dyn FnOnce() + Send + Sync>>,
}

impl Subscription {
    /// A subscription that runs `cancel` once, when it stops.
    pub fn new(cancel: impl FnOnce() + Send + Sync + 'static) -> Self {
        Self {
            cancel: Some(Box::new(cancel)),
        }
    }

    /// Stops the handler.
    pub fn unsubscribe(mut self) {
        self.stop();
    }

    fn stop(&mut self) {
        if let Some(cancel) = self.cancel.take() {
            cancel();
        }
    }
}

impl Drop for Subscription {
    fn drop(&mut self) {
        self.stop();
    }
}

impl fmt::Debug for Subscription {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Subscription")
            .field("active", &self.cancel.is_some())
            .finish()
    }
}

/// One memory store. Every call returns [`MemoryStoreError::Unavailable`]
/// at once while the store is disabled, closed or not connected.
#[async_trait]
pub trait MemoryStore: Send + Sync {
    /// The store's prefix: its name, or `<store>@<member>`.
    fn name(&self) -> &str;

    /// Whether the store is connected. False for a disabled or closed
    /// store.
    fn available(&self) -> bool;

    /// Publishes `data` on the channel `channel`. A message over
    /// [`MAX_MESSAGE_BYTES`] is refused before it is sent.
    async fn publish(&self, channel: &Ref, data: &[u8]) -> Result<(), MemoryStoreError>;

    /// Calls `handler` with each message published on `channel` until the
    /// subscription stops. While the server is down the store holds the
    /// subscription and subscribes again when it reconnects; a message
    /// published meanwhile is lost.
    async fn subscribe(
        &self,
        channel: &Ref,
        handler: Handler,
    ) -> Result<Subscription, MemoryStoreError>;

    /// Adds one to the counter `key` and returns its new count. The
    /// increment that creates the key gives it `ttl`; later ones keep it.
    async fn increment(&self, key: &Ref, ttl: Duration) -> Result<i64, MemoryStoreError>;

    /// The counter `key`'s count, 0 when it is absent.
    async fn count(&self, key: &Ref) -> Result<i64, MemoryStoreError>;

    /// Sets `key` with `ttl` if it is absent, and reports whether this call
    /// set it: of the calls that claim one key before it expires, one gets
    /// true.
    async fn claim(&self, key: &Ref, ttl: Duration) -> Result<bool, MemoryStoreError>;

    /// Removes `key`: a count starts again from zero, the next claim gets
    /// true, and a set loses every member. Removing an absent key is no
    /// error.
    async fn delete(&self, key: &Ref) -> Result<(), MemoryStoreError>;

    /// Adds `member` to the set `set`, expiring `ttl` after this call, or
    /// renews it when the set holds it. It first drops every member whose
    /// expiry has passed, and a set it leaves with more than `max_members`
    /// drops the member that expires soonest, of those the lowest in byte
    /// order. A member's expiry is read by the caller's clock. A member
    /// that is no segment is refused.
    async fn add(
        &self,
        set: &Ref,
        member: &str,
        ttl: Duration,
        max_members: usize,
    ) -> Result<(), MemoryStoreError>;

    /// Takes `member` out of the set `set`. Removing an absent member is
    /// no error.
    async fn remove(&self, set: &Ref, member: &str) -> Result<(), MemoryStoreError>;

    /// The live members of the set `set`, those whose expiry is after now,
    /// in byte order: at most `max_members`, the ones that expire last
    /// when the set holds more.
    async fn members(&self, set: &Ref, max_members: usize)
        -> Result<Vec<String>, MemoryStoreError>;

    /// Stops the store: every later call is unavailable. Calling it again
    /// does nothing.
    async fn close(&self);

    /// Counts a received message of `declaration` that a typed channel could
    /// not decode. A disabled store leaves this a no-op.
    fn record_decode_failure(&self, _declaration: &str) {}

    /// Returns a `'static` hook that counts decode failures for subscription
    /// handlers. Built-in stores override this; disabled and custom stores
    /// leave it `None`.
    #[doc(hidden)]
    fn decode_failure_recorder(&self) -> Option<DecodeFailureRecorder> {
        None
    }

    /// Returns a shared handle to the same backing store using `prefix` as its
    /// key and channel prefix (`<prefix>:<ref.name>`). Built-in stores
    /// override this so [`TenantMemoryStore`] namespaces keys as
    /// `{store}@{tenant}:<ref.name>` without duplicating connections or state.
    #[doc(hidden)]
    fn with_name_prefix(&self, _prefix: String) -> Option<Arc<dyn MemoryStore>> {
        None
    }
}

#[async_trait]
impl<S: MemoryStore + ?Sized> MemoryStore for Arc<S> {
    fn name(&self) -> &str {
        (**self).name()
    }

    fn available(&self) -> bool {
        (**self).available()
    }

    async fn publish(&self, channel: &Ref, data: &[u8]) -> Result<(), MemoryStoreError> {
        (**self).publish(channel, data).await
    }

    async fn subscribe(
        &self,
        channel: &Ref,
        handler: Handler,
    ) -> Result<Subscription, MemoryStoreError> {
        (**self).subscribe(channel, handler).await
    }

    async fn increment(&self, key: &Ref, ttl: Duration) -> Result<i64, MemoryStoreError> {
        (**self).increment(key, ttl).await
    }

    async fn count(&self, key: &Ref) -> Result<i64, MemoryStoreError> {
        (**self).count(key).await
    }

    async fn claim(&self, key: &Ref, ttl: Duration) -> Result<bool, MemoryStoreError> {
        (**self).claim(key, ttl).await
    }

    async fn delete(&self, key: &Ref) -> Result<(), MemoryStoreError> {
        (**self).delete(key).await
    }

    async fn add(
        &self,
        set: &Ref,
        member: &str,
        ttl: Duration,
        max_members: usize,
    ) -> Result<(), MemoryStoreError> {
        (**self).add(set, member, ttl, max_members).await
    }

    async fn remove(&self, set: &Ref, member: &str) -> Result<(), MemoryStoreError> {
        (**self).remove(set, member).await
    }

    async fn members(
        &self,
        set: &Ref,
        max_members: usize,
    ) -> Result<Vec<String>, MemoryStoreError> {
        (**self).members(set, max_members).await
    }

    async fn close(&self) {
        (**self).close().await;
    }

    fn record_decode_failure(&self, declaration: &str) {
        (**self).record_decode_failure(declaration);
    }

    fn decode_failure_recorder(&self) -> Option<DecodeFailureRecorder> {
        (**self).decode_failure_recorder()
    }

    fn with_name_prefix(&self, prefix: String) -> Option<Arc<dyn MemoryStore>> {
        (**self).with_name_prefix(prefix)
    }
}

/// Checks one segment of a full name: 1 to [`SEGMENT_MAX_BYTES`] bytes,
/// with no `:`, glob character (`*`, `?`, `[`, `]`), `@`, `\` or control
/// byte (below 0x20, or 0x7f). The message never holds the segment.
pub fn check_segment(segment: &str) -> Result<(), String> {
    if segment.is_empty() {
        return Err(format!(
            "a segment is empty; it holds 1 to {SEGMENT_MAX_BYTES} bytes"
        ));
    }
    if segment.len() > SEGMENT_MAX_BYTES {
        return Err(format!(
            "a segment is {} bytes; it holds at most {SEGMENT_MAX_BYTES}",
            segment.len()
        ));
    }
    for (i, byte) in segment.bytes().enumerate() {
        if byte < 0x20 || byte == 0x7f {
            return Err(format!(
                "a segment holds the control byte 0x{byte:02x} at {i}"
            ));
        }
        if b":*?[]@\\".contains(&byte) {
            return Err(format!(
                "a segment holds {:?} at {i}; a segment has no ':', '*', '?', '[', ']', '@' or '\\'",
                char::from(byte)
            ));
        }
    }
    Ok(())
}

/// Joins a declaration's name and its parts' wire strings into a name
/// without the store's prefix (`stock-changed:<part>`), checking each as a
/// segment.
///
/// # Errors
///
/// [`MemoryStoreError::Name`] for a segment [`check_segment`] refuses.
pub fn name(declaration: &str, parts: &[&str]) -> Result<String, MemoryStoreError> {
    check_segment(declaration)
        .map_err(|err| MemoryStoreError::Name(format!("declaration {declaration:?}: {err}")))?;
    let mut out = String::with_capacity(
        declaration.len() + parts.iter().map(|part| part.len() + 1).sum::<usize>(),
    );
    out.push_str(declaration);
    for (i, part) in parts.iter().enumerate() {
        check_segment(part).map_err(|err| {
            MemoryStoreError::Name(format!("declaration {declaration} part {i}: {err}"))
        })?;
        out.push(':');
        out.push_str(part);
    }
    Ok(out)
}

/// A store's prefix: its name, then `@` and the member's name in a member
/// of a parameterized environment.
///
/// # Errors
///
/// [`MemoryStoreError::Name`] for a store or a member that is no segment.
pub fn prefix(store: &str, member: Option<&str>) -> Result<String, MemoryStoreError> {
    check_segment(store).map_err(|err| MemoryStoreError::Name(format!("store: {err}")))?;
    match member.filter(|member| !member.is_empty()) {
        None => Ok(store.to_string()),
        Some(member) => {
            check_segment(member)
                .map_err(|err| MemoryStoreError::Name(format!("member: {err}")))?;
            Ok(format!("{store}@{member}"))
        }
    }
}

/// The name a store keys or publishes `reference` under: its prefix, `:`,
/// and the reference's name. A reference scoped to a tenant has a name that
/// opens with `@<tenant>:` ([`TenantMemoryStore`] over a store that takes no
/// prefix), and its full name is `<prefix>@<tenant>:<name>`: the name a
/// tenant's view of a built-in store gives the same reference, as the Go
/// and TypeScript runtimes write it.
#[must_use]
pub fn full_name(prefix: &str, reference: &Ref) -> String {
    if reference.name.starts_with('@') {
        format!("{prefix}{}", reference.name)
    } else {
        format!("{prefix}:{}", reference.name)
    }
}

/// A part's wire string: the value as its JSON encoding writes it, a
/// string as it is, an integer in base 10 and a boolean `true` or `false`.
/// A scalar is written in its canonical form (a UUID in its wire form), an
/// enum as its member's wire value.
///
/// # Errors
///
/// [`MemoryStoreError::Name`] for a value whose encoding is no string,
/// integer or boolean.
pub fn part<T: Serialize + ?Sized>(value: &T) -> Result<String, MemoryStoreError> {
    match serde_json::to_value(value) {
        Ok(serde_json::Value::String(text)) => Ok(text),
        Ok(serde_json::Value::Bool(flag)) => Ok(flag.to_string()),
        Ok(serde_json::Value::Number(number)) if number.is_i64() || number.is_u64() => {
            Ok(number.to_string())
        }
        Ok(_) => Err(MemoryStoreError::Name(
            "a part's value encodes as no string, integer or boolean".to_string(),
        )),
        Err(err) => Err(MemoryStoreError::Name(format!(
            "a part's value does not encode: {err}"
        ))),
    }
}

/// The TTL a caller gives one key of a declaration with `maxTtlSeconds`,
/// checked: at least one millisecond and at most `max`, in whole
/// milliseconds.
///
/// # Errors
///
/// [`MemoryStoreError::Ttl`] for a TTL out of range.
pub fn key_ttl(
    declaration: &str,
    ttl: Duration,
    max: Duration,
) -> Result<Duration, MemoryStoreError> {
    if ttl < Duration::from_millis(1) || ttl > max {
        return Err(MemoryStoreError::Ttl(format!(
            "key {declaration}: the TTL {ttl:?} is not between 1ms and the declared maximum {max:?}"
        )));
    }
    Ok(Duration::from_millis(
        u64::try_from(ttl.as_millis()).unwrap_or(u64::MAX),
    ))
}

/// A TTL in whole milliseconds, refused under one millisecond or over
/// [`MAX_TTL`]: what every store checks before it writes a key.
pub(crate) fn ttl_millis(ttl: Duration) -> Result<u64, MemoryStoreError> {
    if ttl < Duration::from_millis(1) || ttl > MAX_TTL {
        return Err(MemoryStoreError::Ttl(format!(
            "the TTL {ttl:?} is not between 1ms and {MAX_TTL:?}"
        )));
    }
    Ok(u64::try_from(ttl.as_millis()).unwrap_or(u64::MAX))
}

/// Refuses a set's member that is no segment. The message names the
/// set's declaration, never the member.
///
/// # Errors
///
/// [`MemoryStoreError::Name`] for a member [`check_segment`] refuses.
pub fn check_member(declaration: &str, member: &str) -> Result<(), MemoryStoreError> {
    check_segment(member)
        .map_err(|err| MemoryStoreError::Name(format!("set {declaration} member: {err}")))
}

/// Refuses a set's `maxMembers` under one or over [`MAX_SET_MEMBERS`].
pub(crate) fn check_max_members(max_members: usize) -> Result<(), MemoryStoreError> {
    if !(1..=MAX_SET_MEMBERS).contains(&max_members) {
        return Err(MemoryStoreError::Members(format!(
            "a set holds from 1 to {MAX_SET_MEMBERS} members, not {max_members}"
        )));
    }
    Ok(())
}

/// A clock's time in Unix milliseconds, in which a set member's expiry is
/// kept; a time before the epoch is 0.
pub(crate) fn unix_millis(now: SystemTime) -> i64 {
    now.duration_since(SystemTime::UNIX_EPOCH)
        .map_or(0, |since| {
            i64::try_from(since.as_millis()).unwrap_or(i64::MAX)
        })
}

/// Refuses a message over [`MAX_MESSAGE_BYTES`].
pub(crate) fn check_message(data: &[u8]) -> Result<(), MemoryStoreError> {
    if data.len() > MAX_MESSAGE_BYTES {
        return Err(MemoryStoreError::TooLarge(data.len()));
    }
    Ok(())
}

// --- The rate limit's rule (D75) ---------------------------------------

/// What the shared rate limit decides for one request: httprate's sliding
/// window, over the counts of the window the request falls in and the one
/// before it.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct WindowDecision {
    /// Whether the request is allowed.
    pub allowed: bool,
    /// The estimate of the requests in the sliding window.
    pub estimate: f64,
    /// The start of the request's window, and of the one before it, in
    /// Unix seconds.
    pub curr_window_start: i64,
    pub prev_window_start: i64,
    /// The TTL the increment of the current window's counter gives it:
    /// two windows and [`RATE_LIMIT_SLACK`], `None` when refused.
    pub increment_ttl: Option<Duration>,
    /// Retry-After of a refusal: the window's length in whole seconds, at
    /// least 1; `None` when allowed.
    pub retry_after_seconds: Option<u64>,
}

/// httprate's rule for a request at `now_ms` (Unix milliseconds), with
/// windows of `window_ms` and `limit` requests: `curr = floor(now / W) * W`,
/// `prev = curr - W`, `elapsed = now - curr`, and
/// `estimate = prev_count * (W - elapsed) / W + curr_count` in doubles.
/// The request is allowed when `round(estimate) + 1 <= limit`, rounding
/// half away from zero.
pub fn window_decision(
    limit: i64,
    window_ms: i64,
    now_ms: i64,
    prev_count: i64,
    curr_count: i64,
) -> WindowDecision {
    let window = window_ms.max(1);
    let curr = now_ms.div_euclid(window) * window;
    let prev = curr - window;
    let elapsed = now_ms - curr;
    #[allow(clippy::cast_precision_loss)]
    let estimate =
        prev_count as f64 * (window - elapsed) as f64 / window as f64 + curr_count as f64;
    #[allow(clippy::cast_precision_loss)]
    let allowed = estimate.round() + 1.0 <= limit as f64;
    let window_ttl = Duration::from_millis(u64::try_from(window).unwrap_or(0));
    WindowDecision {
        allowed,
        estimate,
        curr_window_start: curr.div_euclid(1000),
        prev_window_start: prev.div_euclid(1000),
        increment_ttl: allowed.then(|| window_ttl * 2 + RATE_LIMIT_SLACK),
        retry_after_seconds: (!allowed).then(|| u64::try_from(window / 1000).unwrap_or(0).max(1)),
    }
}

/// The name, without the store's prefix, of the reserved rate-limit
/// counter of `service`'s `operation` for the window that starts at
/// `window_start` (Unix seconds) and the client `client_key`:
/// `rate-limit:<service>:<operation>:<window_start>:<hex SHA-256 of the key>`,
/// so the client's address is no part of a name.
///
/// # Errors
///
/// [`MemoryStoreError::Name`] for a service or an operation that is no
/// segment.
pub fn rate_limit_name(
    service: &str,
    operation: &str,
    window_start: i64,
    client_key: &str,
) -> Result<String, MemoryStoreError> {
    let digest = aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, client_key.as_bytes());
    let mut client = String::with_capacity(64);
    for byte in digest.as_ref() {
        use std::fmt::Write as _;
        let _ = write!(client, "{byte:02x}");
    }
    name(
        RATE_LIMIT_DECLARATION,
        &[service, operation, &window_start.to_string(), &client],
    )
}

// --- The typed layer ---------------------------------------------------

/// The message of a channel declared without a payload: the channel's
/// name is the whole message. It encodes as `{}`, and any message decodes
/// to it.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Hash)]
pub struct Signal;

impl Serialize for Signal {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        use serde::ser::SerializeMap as _;
        serializer.serialize_map(Some(0))?.end()
    }
}

impl<'de> Deserialize<'de> for Signal {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        serde::de::IgnoredAny::deserialize(deserializer).map(|_| Signal)
    }
}

/// How a channel's messages decode: from their bytes, or why not.
pub type Decoder<T> = fn(&[u8]) -> Result<T, String>;

/// A message's JSON decoded as a `T`. A generated type ignores keys it
/// does not declare unless the schema says otherwise; the generated
/// definitions decode such a payload with a decoder of their own.
pub fn decode_json<T: DeserializeOwned>(data: &[u8]) -> Result<T, String> {
    serde_json::from_slice(data).map_err(|err| err.to_string())
}

/// Calls `keep` on each value that `value` holds: in each of its values
/// when `map` is set, then `depth` lists down, then on the value itself.
/// What a generated decoder walks a payload's JSON with, to remove the keys
/// a type with `@denyUnknownFields` does not declare before it decodes.
pub fn each_value(
    value: &mut serde_json::Value,
    depth: usize,
    map: bool,
    keep: fn(&mut serde_json::Value),
) {
    if map {
        if let Some(object) = value.as_object_mut() {
            for item in object.values_mut() {
                each_value(item, depth, false, keep);
            }
        }
        return;
    }
    if depth > 0 {
        if let Some(items) = value.as_array_mut() {
            for item in items {
                each_value(item, depth - 1, false, keep);
            }
        }
        return;
    }
    keep(value);
}

fn decode_signal(_: &[u8]) -> Result<Signal, String> {
    Ok(Signal)
}

/// One channel, whose messages are `T`s encoded as JSON. Get one from a
/// generated definition's `for_`.
pub struct Channel<T> {
    reference: Ref,
    decode: Decoder<T>,
    _message: PhantomData<fn() -> T>,
}

impl<T> Clone for Channel<T> {
    fn clone(&self) -> Self {
        Self {
            reference: self.reference.clone(),
            decode: self.decode,
            _message: PhantomData,
        }
    }
}

impl<T> fmt::Debug for Channel<T> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Channel")
            .field("declaration", &self.reference.declaration)
            .finish_non_exhaustive()
    }
}

impl<T: DeserializeOwned> Channel<T> {
    /// The channel `name` (without the store's prefix) of `declaration`,
    /// whose messages decode as JSON.
    pub fn new(declaration: impl Into<String>, name: impl Into<String>) -> Self {
        Self::with_decoder(declaration, name, decode_json::<T>)
    }
}

impl Channel<Signal> {
    /// The signal channel `name` of `declaration`: every message is a
    /// [`Signal`], whatever its bytes.
    pub fn signal(declaration: impl Into<String>, name: impl Into<String>) -> Self {
        Self::with_decoder(declaration, name, decode_signal)
    }
}

impl<T> Channel<T> {
    /// The channel `name` of `declaration`, whose messages `decode` reads.
    pub fn with_decoder(
        declaration: impl Into<String>,
        name: impl Into<String>,
        decode: Decoder<T>,
    ) -> Self {
        Self {
            reference: Ref::new(declaration, name),
            decode,
            _message: PhantomData,
        }
    }

    /// The channel in its store.
    pub fn reference(&self) -> &Ref {
        &self.reference
    }

    /// Its name without the store's prefix. It holds the parts' values:
    /// no log or metric carries it.
    pub fn name(&self) -> &str {
        &self.reference.name
    }

    /// Its declaration's name.
    pub fn declaration(&self) -> &str {
        &self.reference.declaration
    }
}

impl<T: Serialize + 'static> Channel<T> {
    /// Encodes `message` as JSON and publishes it on the channel in
    /// `store`.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is, and
    /// [`MemoryStoreError::TooLarge`] for a message over 64 KiB encoded.
    pub async fn publish(
        &self,
        store: &dyn MemoryStore,
        message: &T,
    ) -> Result<(), MemoryStoreError> {
        if !store.available() {
            return store.publish(&self.reference, &[]).await;
        }
        let data = serde_json::to_vec(message).map_err(|err| {
            MemoryStoreError::Encode(format!("a {} message: {err}", self.declaration()))
        })?;
        store.publish(&self.reference, &data).await
    }

    /// Calls `handler` with each message of the channel in `store` until
    /// the subscription stops. A message that does not decode is dropped
    /// and logged at debug, by its declaration alone.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] for a disabled or closed store.
    pub async fn subscribe(
        &self,
        store: &dyn MemoryStore,
        handler: impl Fn(T) + Send + Sync + 'static,
    ) -> Result<Subscription, MemoryStoreError> {
        let decode = self.decode;
        let declaration = self.reference.declaration.clone();
        let on_decode_failure = store.decode_failure_recorder();
        let deliver: Handler = Arc::new(move |data: &[u8]| match decode(data) {
            Ok(message) => handler(message),
            Err(err) => {
                if let Some(record) = &on_decode_failure {
                    record(&declaration);
                }
                tracing::debug!(
                    declaration = %declaration,
                    error = %err,
                    "memory store message did not decode; dropped"
                );
            }
        });
        store.subscribe(&self.reference, deliver).await
    }
}

/// One key, a counter or a claim, with the TTL its writes give it. Get one
/// from a generated definition's `for_` or `for_ttl`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Key {
    reference: Ref,
    ttl: Duration,
}

impl Key {
    /// The key `name` (without the store's prefix) of `declaration`, which
    /// lives `ttl` after the write that creates it.
    pub fn new(declaration: impl Into<String>, name: impl Into<String>, ttl: Duration) -> Self {
        Self {
            reference: Ref::new(declaration, name),
            ttl,
        }
    }

    /// The key in its store.
    pub fn reference(&self) -> &Ref {
        &self.reference
    }

    /// Its name without the store's prefix. It holds the parts' values:
    /// no log or metric carries it.
    pub fn name(&self) -> &str {
        &self.reference.name
    }

    /// Its declaration's name.
    pub fn declaration(&self) -> &str {
        &self.reference.declaration
    }

    /// How long the key lives after the write that creates it.
    pub fn ttl(&self) -> Duration {
        self.ttl
    }

    /// Adds one to the count and returns the new count; the increment that
    /// creates the key gives it the key's TTL.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn increment(&self, store: &dyn MemoryStore) -> Result<i64, MemoryStoreError> {
        store.increment(&self.reference, self.ttl).await
    }

    /// The count, 0 when the key is absent.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn count(&self, store: &dyn MemoryStore) -> Result<i64, MemoryStoreError> {
        store.count(&self.reference).await
    }

    /// Claims the key for its TTL: true when this call set it.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn claim(&self, store: &dyn MemoryStore) -> Result<bool, MemoryStoreError> {
        store.claim(&self.reference, self.ttl).await
    }

    /// Removes the key. Only the caller that holds a claim gives it back.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn delete(&self, store: &dyn MemoryStore) -> Result<(), MemoryStoreError> {
        store.delete(&self.reference).await
    }
}

/// One set, with the TTL each member gets and the most members it holds.
/// Get one from a generated definition's `for_`. It is for presence, such
/// as who has a page open: a caller adds its member on a heartbeat shorter
/// than the TTL, removes it when it leaves, and a member whose caller
/// stops expires on its own. The set holds no fact, and a member the store
/// loses is added again by its next heartbeat.
///
/// A member is one segment, as a part is, refused, never escaped. A
/// member's expiry is read by the clock of the caller that adds or reads
/// it, so replicas' clocks agree to well within the TTL.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct MemberSet {
    reference: Ref,
    ttl: Duration,
    max_members: usize,
}

impl MemberSet {
    /// The set `name` (without the store's prefix) of `declaration`, whose
    /// members each live `ttl` after the add that wrote them, at most
    /// `max_members` of them.
    pub fn new(
        declaration: impl Into<String>,
        name: impl Into<String>,
        ttl: Duration,
        max_members: usize,
    ) -> Self {
        Self {
            reference: Ref::new(declaration, name),
            ttl,
            max_members,
        }
    }

    /// The set in its store.
    pub fn reference(&self) -> &Ref {
        &self.reference
    }

    /// Its name without the store's prefix. It holds the parts' values:
    /// no log or metric carries it.
    pub fn name(&self) -> &str {
        &self.reference.name
    }

    /// Its declaration's name.
    pub fn declaration(&self) -> &str {
        &self.reference.declaration
    }

    /// How long a member lives after the add that wrote it.
    pub fn ttl(&self) -> Duration {
        self.ttl
    }

    /// The most members the set holds.
    pub fn max_members(&self) -> usize {
        self.max_members
    }

    /// Adds `member` for the TTL, or renews it. Adding a new member to a
    /// full set drops the member that expires soonest, of those the lowest
    /// in byte order.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Name`] for a member that is no segment, and
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn add(&self, store: &dyn MemoryStore, member: &str) -> Result<(), MemoryStoreError> {
        check_member(&self.reference.declaration, member)?;
        store
            .add(&self.reference, member, self.ttl, self.max_members)
            .await
    }

    /// Takes `member` out; an absent one is no error.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Name`] for a member that is no segment, and
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn remove(
        &self,
        store: &dyn MemoryStore,
        member: &str,
    ) -> Result<(), MemoryStoreError> {
        check_member(&self.reference.declaration, member)?;
        store.remove(&self.reference, member).await
    }

    /// The live members, in byte order: at most [`Self::max_members`].
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn members(&self, store: &dyn MemoryStore) -> Result<Vec<String>, MemoryStoreError> {
        store.members(&self.reference, self.max_members).await
    }

    /// Removes the set, every member with it.
    ///
    /// # Errors
    ///
    /// [`MemoryStoreError::Unavailable`] at once while the store is.
    pub async fn delete(&self, store: &dyn MemoryStore) -> Result<(), MemoryStoreError> {
        store.delete(&self.reference).await
    }
}

// --- A disabled store --------------------------------------------------

/// A store that is off: every call is [`MemoryStoreError::Unavailable`],
/// and it is never available. A workload whose store field is unset, or
/// whose store's config is refused, runs with one.
#[derive(Clone, Debug)]
pub struct DisabledMemoryStore {
    name: String,
}

impl DisabledMemoryStore {
    pub fn new(name: impl Into<String>) -> Self {
        Self { name: name.into() }
    }
}

#[async_trait]
impl MemoryStore for DisabledMemoryStore {
    fn name(&self) -> &str {
        &self.name
    }

    fn available(&self) -> bool {
        false
    }

    async fn publish(&self, _: &Ref, _: &[u8]) -> Result<(), MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn subscribe(&self, _: &Ref, _: Handler) -> Result<Subscription, MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn increment(&self, _: &Ref, _: Duration) -> Result<i64, MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn count(&self, _: &Ref) -> Result<i64, MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn claim(&self, _: &Ref, _: Duration) -> Result<bool, MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn delete(&self, _: &Ref) -> Result<(), MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn add(&self, _: &Ref, _: &str, _: Duration, _: usize) -> Result<(), MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn remove(&self, _: &Ref, _: &str) -> Result<(), MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn members(&self, _: &Ref, _: usize) -> Result<Vec<String>, MemoryStoreError> {
        Err(MemoryStoreError::Unavailable)
    }

    async fn close(&self) {}

    fn with_name_prefix(&self, prefix: String) -> Option<Arc<dyn MemoryStore>> {
        Some(Arc::new(DisabledMemoryStore::new(prefix)))
    }
}

// --- An in-process store -------------------------------------------------

/// The clock an in-process store reads a key's expiry with.
pub type Clock = Arc<dyn Fn() -> SystemTime + Send + Sync>;

/// A store in the process's memory, for tests and for a process that is
/// its own only replica: keys expire against its clock, and a message
/// reaches the subscriptions of this store alone, at once, on the
/// publishing task.
pub struct InProcessMemoryStore {
    name: String,
    clock: Clock,
    status: Arc<InProcessStatus>,
    next_id: Arc<AtomicU64>,
    state: Arc<Mutex<InProcessState>>,
    metrics: Arc<metrics::Metrics>,
}

struct InProcessStatus {
    available: AtomicBool,
    closed: AtomicBool,
}

impl InProcessStatus {
    fn new() -> Self {
        Self {
            available: AtomicBool::new(true),
            closed: AtomicBool::new(false),
        }
    }

    fn is_available(&self) -> bool {
        !self.closed.load(Ordering::Acquire) && self.available.load(Ordering::Acquire)
    }
}

#[derive(Default)]
struct InProcessState {
    /// Each key's value and when it expires, by full name.
    keys: HashMap<String, (i64, SystemTime)>,
    /// Each set's members with their expiry in Unix milliseconds, by full
    /// name.
    sets: HashMap<String, HashMap<String, i64>>,
    /// Each channel's handlers, by full name.
    channels: HashMap<String, Vec<(u64, Handler)>>,
}

impl InProcessMemoryStore {
    /// A store whose prefix is `name`, on the system clock.
    pub fn new(name: impl Into<String>) -> Self {
        Self::with_clock(name, SystemTime::now)
    }

    /// A store whose keys expire against `clock`.
    pub fn with_clock(
        name: impl Into<String>,
        clock: impl Fn() -> SystemTime + Send + Sync + 'static,
    ) -> Self {
        let name = name.into();
        let status = Arc::new(InProcessStatus::new());
        let up_status = Arc::clone(&status);
        let metrics = Arc::new(metrics::Metrics::new(&name, move || {
            up_status.is_available()
        }));
        Self {
            name,
            clock: Arc::new(clock),
            status,
            next_id: Arc::new(AtomicU64::new(1)),
            state: Arc::new(Mutex::new(InProcessState::default())),
            metrics,
        }
    }

    /// Records the store's metrics on `provider` in place of OpenTelemetry's
    /// global meter provider.
    #[cfg(feature = "otel")]
    #[must_use]
    pub fn with_meter_provider<P>(mut self, provider: &P) -> Self
    where
        P: opentelemetry::metrics::MeterProvider + ?Sized,
    {
        self.metrics.close();
        let up_status = Arc::clone(&self.status);
        self.metrics = Arc::new(metrics::Metrics::with_meter_provider(
            provider,
            &self.name,
            move || up_status.is_available(),
        ));
        self
    }

    /// Stands for the store going down (`false`) or coming back (`true`).
    /// While down, calls fail with [`MemoryStoreError::Unavailable`] while
    /// subscriptions and keys remain intact.
    pub fn set_available(&self, up: bool) {
        self.status.available.store(up, Ordering::Release);
    }

    fn full_name(&self, reference: &Ref) -> String {
        full_name(&self.name, reference)
    }

    fn state(&self) -> std::sync::MutexGuard<'_, InProcessState> {
        self.state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
    }

    fn ready_key(&self, declaration: &str, op: &'static str) -> Result<(), MemoryStoreError> {
        if !self.status.is_available() {
            self.metrics.key(declaration, op, OUTCOME_UNAVAILABLE);
            return Err(MemoryStoreError::Unavailable);
        }
        Ok(())
    }

    /// The live value of `name`, dropping it when it has expired.
    fn live(state: &mut InProcessState, name: &str, now: SystemTime) -> Option<i64> {
        match state.keys.get(name) {
            Some((value, expires)) if now < *expires => Some(*value),
            Some(_) => {
                state.keys.remove(name);
                None
            }
            None => None,
        }
    }
}

/// Adds `member` to `set`, as every store does: it drops every member
/// whose expiry is at or before `now`, sets the member's expiry to `now +
/// ttl`, and then, while the set holds more than `max_members`, drops the
/// member that expires soonest, of those the lowest in byte order.
fn set_add(set: &mut HashMap<String, i64>, now: i64, ttl: i64, max_members: usize, member: &str) {
    set.retain(|_, expiry| *expiry > now);
    set.insert(member.to_string(), now.saturating_add(ttl));
    while set.len() > max_members {
        let soonest = set
            .iter()
            .min_by(|a, b| a.1.cmp(b.1).then_with(|| a.0.cmp(b.0)))
            .map(|(member, _)| member.clone());
        let Some(soonest) = soonest else { break };
        set.remove(&soonest);
    }
}

/// The members of `set` whose expiry is after `now`, in byte order: at
/// most `max_members`, the ones that expire last when it holds more. It
/// drops the others.
fn set_members(set: &mut HashMap<String, i64>, now: i64, max_members: usize) -> Vec<String> {
    set.retain(|_, expiry| *expiry > now);
    let mut live: Vec<(&String, i64)> = set.iter().map(|(member, at)| (member, *at)).collect();
    if live.len() > max_members {
        live.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| b.0.cmp(a.0)));
        live.truncate(max_members);
    }
    let mut members: Vec<String> = live.into_iter().map(|(member, _)| member.clone()).collect();
    members.sort();
    members
}

impl fmt::Debug for InProcessMemoryStore {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("InProcessMemoryStore")
            .field("name", &self.name)
            .field("available", &self.status.is_available())
            .field("closed", &self.status.closed.load(Ordering::Relaxed))
            .finish_non_exhaustive()
    }
}

#[async_trait]
impl MemoryStore for InProcessMemoryStore {
    fn name(&self) -> &str {
        &self.name
    }

    fn available(&self) -> bool {
        self.status.is_available()
    }

    async fn publish(&self, channel: &Ref, data: &[u8]) -> Result<(), MemoryStoreError> {
        if !self.status.is_available() {
            self.metrics
                .publish(&channel.declaration, OUTCOME_UNAVAILABLE);
            return Err(MemoryStoreError::Unavailable);
        }
        if let Err(err) = check_message(data) {
            self.metrics
                .publish(&channel.declaration, OUTCOME_TOO_LARGE);
            return Err(err);
        }
        self.metrics.publish(&channel.declaration, OUTCOME_OK);
        let handlers: Vec<Handler> = self
            .state()
            .channels
            .get(&self.full_name(channel))
            .map(|handlers| handlers.iter().map(|(_, h)| Arc::clone(h)).collect())
            .unwrap_or_default();
        if !handlers.is_empty() {
            for handler in handlers {
                handler(data);
            }
            self.metrics.receive(&channel.declaration);
        }
        Ok(())
    }

    async fn subscribe(
        &self,
        channel: &Ref,
        handler: Handler,
    ) -> Result<Subscription, MemoryStoreError> {
        if self.status.closed.load(Ordering::Acquire) {
            return Err(MemoryStoreError::Unavailable);
        }
        let id = self.next_id.fetch_add(1, Ordering::Relaxed);
        let full = self.full_name(channel);
        self.state()
            .channels
            .entry(full.clone())
            .or_default()
            .push((id, handler));
        // The subscription holds the channels weakly, so a dropped store
        // frees its handlers.
        let state = Arc::downgrade(&self.state);
        Ok(Subscription::new(move || {
            let Some(state) = state.upgrade() else {
                return;
            };
            let mut state = state
                .lock()
                .unwrap_or_else(|poisoned| poisoned.into_inner());
            if let Some(handlers) = state.channels.get_mut(&full) {
                handlers.retain(|(other, _)| *other != id);
                if handlers.is_empty() {
                    state.channels.remove(&full);
                }
            }
        }))
    }

    async fn increment(&self, key: &Ref, ttl: Duration) -> Result<i64, MemoryStoreError> {
        let ttl = Duration::from_millis(ttl_millis(ttl)?);
        self.ready_key(&key.declaration, OP_INCREMENT)?;
        let now = (self.clock)();
        let full = self.full_name(key);
        let mut state = self.state();
        let next = match Self::live(&mut state, &full, now) {
            Some(value) => {
                let next = value.saturating_add(1);
                if let Some(entry) = state.keys.get_mut(&full) {
                    entry.0 = next;
                }
                next
            }
            None => {
                state.keys.insert(full, (1, now + ttl));
                1
            }
        };
        self.metrics.key(&key.declaration, OP_INCREMENT, OUTCOME_OK);
        Ok(next)
    }

    async fn count(&self, key: &Ref) -> Result<i64, MemoryStoreError> {
        self.ready_key(&key.declaration, OP_COUNT)?;
        let now = (self.clock)();
        let full = self.full_name(key);
        let value = Self::live(&mut self.state(), &full, now).unwrap_or(0);
        self.metrics.key(&key.declaration, OP_COUNT, OUTCOME_OK);
        Ok(value)
    }

    async fn claim(&self, key: &Ref, ttl: Duration) -> Result<bool, MemoryStoreError> {
        let ttl = Duration::from_millis(ttl_millis(ttl)?);
        self.ready_key(&key.declaration, OP_CLAIM)?;
        let now = (self.clock)();
        let full = self.full_name(key);
        let mut state = self.state();
        let won = if Self::live(&mut state, &full, now).is_some() {
            false
        } else {
            state.keys.insert(full, (1, now + ttl));
            true
        };
        self.metrics.key(&key.declaration, OP_CLAIM, OUTCOME_OK);
        Ok(won)
    }

    async fn delete(&self, key: &Ref) -> Result<(), MemoryStoreError> {
        self.ready_key(&key.declaration, OP_DELETE)?;
        let full = self.full_name(key);
        {
            let mut state = self.state();
            state.keys.remove(&full);
            state.sets.remove(&full);
        }
        self.metrics.key(&key.declaration, OP_DELETE, OUTCOME_OK);
        Ok(())
    }

    async fn add(
        &self,
        set: &Ref,
        member: &str,
        ttl: Duration,
        max_members: usize,
    ) -> Result<(), MemoryStoreError> {
        check_member(&set.declaration, member)?;
        let ttl = i64::try_from(ttl_millis(ttl)?).unwrap_or(i64::MAX);
        check_max_members(max_members)?;
        self.ready_key(&set.declaration, OP_ADD)?;
        let now = unix_millis((self.clock)());
        let full = self.full_name(set);
        set_add(
            self.state().sets.entry(full).or_default(),
            now,
            ttl,
            max_members,
            member,
        );
        self.metrics.key(&set.declaration, OP_ADD, OUTCOME_OK);
        Ok(())
    }

    async fn remove(&self, set: &Ref, member: &str) -> Result<(), MemoryStoreError> {
        check_member(&set.declaration, member)?;
        self.ready_key(&set.declaration, OP_REMOVE)?;
        let full = self.full_name(set);
        {
            let mut state = self.state();
            if let Some(members) = state.sets.get_mut(&full) {
                members.remove(member);
                if members.is_empty() {
                    state.sets.remove(&full);
                }
            }
        }
        self.metrics.key(&set.declaration, OP_REMOVE, OUTCOME_OK);
        Ok(())
    }

    async fn members(
        &self,
        set: &Ref,
        max_members: usize,
    ) -> Result<Vec<String>, MemoryStoreError> {
        check_max_members(max_members)?;
        self.ready_key(&set.declaration, OP_MEMBERS)?;
        let now = unix_millis((self.clock)());
        let full = self.full_name(set);
        let live = {
            let mut state = self.state();
            let live = state
                .sets
                .get_mut(&full)
                .map(|members| set_members(members, now, max_members))
                .unwrap_or_default();
            if state.sets.get(&full).is_some_and(HashMap::is_empty) {
                state.sets.remove(&full);
            }
            live
        };
        self.metrics.key(&set.declaration, OP_MEMBERS, OUTCOME_OK);
        Ok(live)
    }

    async fn close(&self) {
        self.status.closed.store(true, Ordering::Release);
        self.metrics.close();
        let mut state = self.state();
        state.keys.clear();
        state.sets.clear();
        state.channels.clear();
    }

    fn record_decode_failure(&self, declaration: &str) {
        self.metrics.decode_failure(declaration);
    }

    #[cfg(feature = "otel")]
    fn decode_failure_recorder(&self) -> Option<DecodeFailureRecorder> {
        let metrics = Arc::clone(&self.metrics);
        Some(Arc::new(move |declaration: &str| {
            metrics.decode_failure(declaration);
        }))
    }

    fn with_name_prefix(&self, prefix: String) -> Option<Arc<dyn MemoryStore>> {
        Some(Arc::new(Self {
            name: prefix,
            clock: Arc::clone(&self.clock),
            status: Arc::clone(&self.status),
            next_id: Arc::clone(&self.next_id),
            state: Arc::clone(&self.state),
            metrics: Arc::clone(&self.metrics),
        }))
    }
}

// --- Tenant-scoped memory store ------------------------------------------

/// A [`MemoryStore`] view scoped to a single [`TenantContext`].
///
/// Every key and pub/sub channel is namespaced as
/// `{store}@{tenant}:<ref.name>` on built-in stores ([`InProcessMemoryStore`],
/// [`DisabledMemoryStore`], and Redis/Valkey stores). Custom stores that do
/// not override prefix scoping receive a tenant-scoped [`Ref::name`],
/// `@<tenant>:<ref.name>`, as the Go and TypeScript runtimes write it. No
/// segment holds `@`, so no declaration's name opens with it, and such a
/// name is never a name outside every tenant.
pub struct TenantMemoryStore<S: MemoryStore> {
    inner: S,
    scoped: Option<Arc<dyn MemoryStore>>,
    tenant: TenantContext,
    prefixed_name: String,
}

impl<S: MemoryStore> TenantMemoryStore<S> {
    /// Wraps `store` so every key and channel is scoped to `tenant`.
    ///
    /// # Errors
    ///
    /// Returns [`MemoryStoreError::Name`] if `tenant.tenant_id()` fails
    /// [`check_segment`].
    pub fn new(store: S, tenant: TenantContext) -> Result<Self, MemoryStoreError> {
        check_segment(tenant.tenant_id())
            .map_err(|err| MemoryStoreError::Name(format!("tenant id: {err}")))?;
        let prefixed_name = format!("{}@{}", store.name(), tenant.tenant_id());
        let scoped = store.with_name_prefix(prefixed_name.clone());
        Ok(Self {
            inner: store,
            scoped,
            tenant,
            prefixed_name,
        })
    }

    /// Returns the tenant context this store is scoped to.
    pub fn tenant(&self) -> &TenantContext {
        &self.tenant
    }

    /// Returns a reference to the underlying store.
    pub fn inner(&self) -> &S {
        &self.inner
    }

    /// Returns the full namespaced key or channel (`{store}@{tenant}:<ref.name>`)
    /// for `reference`.
    pub fn full_key(&self, reference: &Ref) -> String {
        format!("{}:{}", self.prefixed_name, reference.name)
    }

    fn fallback_ref(&self, reference: &Ref) -> Ref {
        Ref {
            declaration: reference.declaration.clone(),
            name: format!("@{}:{}", self.tenant.tenant_id(), reference.name),
        }
    }
}

/// Returns a tenant-scoped [`TenantMemoryStore`] view over `store`.
///
/// # Errors
///
/// Returns [`MemoryStoreError::Name`] if `tenant.tenant_id()` fails
/// [`check_segment`].
pub fn for_tenant<S: MemoryStore>(
    store: S,
    tenant: TenantContext,
) -> Result<TenantMemoryStore<S>, MemoryStoreError> {
    TenantMemoryStore::new(store, tenant)
}

impl<S: MemoryStore> fmt::Debug for TenantMemoryStore<S> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("TenantMemoryStore")
            .field("name", &self.prefixed_name)
            .field("tenant_id", &self.tenant.tenant_id())
            .field("available", &self.available())
            .finish_non_exhaustive()
    }
}

#[async_trait]
impl<S: MemoryStore> MemoryStore for TenantMemoryStore<S> {
    fn name(&self) -> &str {
        &self.prefixed_name
    }

    fn available(&self) -> bool {
        match &self.scoped {
            Some(store) => store.available(),
            None => self.inner.available(),
        }
    }

    async fn publish(&self, channel: &Ref, data: &[u8]) -> Result<(), MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.publish(channel, data).await,
            None => self.inner.publish(&self.fallback_ref(channel), data).await,
        }
    }

    async fn subscribe(
        &self,
        channel: &Ref,
        handler: Handler,
    ) -> Result<Subscription, MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.subscribe(channel, handler).await,
            None => {
                self.inner
                    .subscribe(&self.fallback_ref(channel), handler)
                    .await
            }
        }
    }

    async fn increment(&self, key: &Ref, ttl: Duration) -> Result<i64, MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.increment(key, ttl).await,
            None => self.inner.increment(&self.fallback_ref(key), ttl).await,
        }
    }

    async fn count(&self, key: &Ref) -> Result<i64, MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.count(key).await,
            None => self.inner.count(&self.fallback_ref(key)).await,
        }
    }

    async fn claim(&self, key: &Ref, ttl: Duration) -> Result<bool, MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.claim(key, ttl).await,
            None => self.inner.claim(&self.fallback_ref(key), ttl).await,
        }
    }

    async fn delete(&self, key: &Ref) -> Result<(), MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.delete(key).await,
            None => self.inner.delete(&self.fallback_ref(key)).await,
        }
    }

    async fn add(
        &self,
        set: &Ref,
        member: &str,
        ttl: Duration,
        max_members: usize,
    ) -> Result<(), MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.add(set, member, ttl, max_members).await,
            None => {
                let scoped = self.fallback_ref(set);
                self.inner.add(&scoped, member, ttl, max_members).await
            }
        }
    }

    async fn remove(&self, set: &Ref, member: &str) -> Result<(), MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.remove(set, member).await,
            None => self.inner.remove(&self.fallback_ref(set), member).await,
        }
    }

    async fn members(
        &self,
        set: &Ref,
        max_members: usize,
    ) -> Result<Vec<String>, MemoryStoreError> {
        match &self.scoped {
            Some(store) => store.members(set, max_members).await,
            None => {
                self.inner
                    .members(&self.fallback_ref(set), max_members)
                    .await
            }
        }
    }

    async fn close(&self) {
        self.inner.close().await;
    }

    fn record_decode_failure(&self, declaration: &str) {
        self.inner.record_decode_failure(declaration);
    }

    fn decode_failure_recorder(&self) -> Option<DecodeFailureRecorder> {
        self.inner.decode_failure_recorder()
    }

    fn with_name_prefix(&self, prefix: String) -> Option<Arc<dyn MemoryStore>> {
        self.inner.with_name_prefix(prefix)
    }
}
