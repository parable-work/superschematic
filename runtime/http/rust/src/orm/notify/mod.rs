//! The notifier (D153, D191): events raised on a table's rows, routed by
//! rows, held to each recipient's audience when sent, and delivered per
//! recipient through the channel adapters an environment configures
//! (D159), with replies that run as their sender. The TypeScript runtime's
//! `notify.ts`, with its tables, statements, states and refusals.
//!
//! Events. A table declares the events its rows raise with `@event` (its
//! kind, the fields its payload carries, the field a notice is titled by,
//! its default urgency), which the Postgres definition carries
//! ([`Table::events`](super::Table::events)). [`Notifier::raise`] writes an
//! event as a message of the notifier's dispatch queue, a D80 queue the
//! loader filled, in the caller's transaction: it commits with the change
//! that caused it or not at all. A behavior's event (D104), which the core
//! writes to its table's event queue in the command's transaction, reaches
//! the notifier from the behavior worker's Workers method
//! ([`Notifier::from_behavior_event`]), and a cleared reference (D154) from
//! its queue's worker ([`Notifier::cleared`]). The people a write added to
//! those a row's documents mention (#1348) reach it from the `@mentions`
//! queue's worker ([`Notifier::mentioned`]).
//!
//! Routing. The worker routes an event in one transaction: each enabled
//! route of its kind (or `*`) and table whose filter, in the repositories'
//! filter syntax, the record matches, names recipients by relation paths of
//! the record, principals, roles or parties. A recipient who cannot read
//! the record, through its table's repository as the recipient (D156:
//! audience and grants), is not notified, and nothing records that it was
//! skipped. A recipient who can gets one notice in the inbox, numbered
//! among its own (a reply names that number), and one delivery on the
//! first channel its preferences name, sent at once, after its quiet hours,
//! or in its next digest, by the urgency: urgent ignores quiet hours and
//! escalates through its route's steps unless acknowledged in time, each
//! step a delayed message of the same queue; normal waits out quiet hours;
//! digest joins the next digest; record sends nothing.
//!
//! Delivery. A delivery is queued, then sent, delivered and read, or ends
//! failed or acknowledged. Each is a message of the dispatch queue, due
//! when it should go (a delay on its enqueue, D80). An adapter whose health
//! check fails is skipped, and the notifier raises `channel.down`, routed
//! as any event. A failure, or no delivery report within the timeout from
//! an adapter that reports them, falls through to the recipient's next
//! channel.
//!
//! Replies. [`Notifier::reply`] is the entry point an inbound adapter's
//! route calls with a sender and the text, and [`Notifier::inbound`] reads
//! an adapter's `@webhook` request and calls it per message. A sender whose
//! channel identity is verified (or entered by hand) runs as its principal;
//! an unknown one reaches nothing and answers `unknown`, which D157's
//! triage takes. The channel kind's trust row caps the permissions a reply
//! may use, and an identity entered by hand reaches no operation past an
//! acknowledgement. A reply names its notice by its reference unless
//! exactly one notice waits on its sender on that channel. `ack`
//! acknowledges; any other verb is a reply action the app gives for the
//! notice's event kind ([`ReplyAction`]), which runs in a transaction as
//! the principal, held to the action's permission through the same
//! repository write as its route. An approval's `approve` and `deny`
//! ([`approval_replies`]) are two such actions. Every reply is a row of the
//! replies table, and every action is echoed back with its undo.
//!
//! The parts here are pure and shared with the TypeScript runtime through
//! `runtime/http/testdata/notify_parity.json`: an address normalised by its
//! kind, a reply's words read, quiet hours, a channel's trust over a
//! principal's permissions, and a code's hash. The notifier itself runs
//! over [`Store`](super::store::Store): a Postgres pool's repositories, or
//! a SQLite file's (#618), where a transaction is a held write of the file.
//! Both dialects use the runtime's bundled zone database for quiet hours
//! and digest dates. A caller's own rusqlite transaction raises through
//! [`Notifier::raise_sqlite`].

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod interpreter;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod mentions;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod notifier;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod push_devices;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod replies;
#[cfg(all(feature = "server", any(feature = "postgres", feature = "sqlite")))]
mod routes;
#[cfg(all(feature = "identity", any(feature = "postgres", feature = "sqlite")))]
mod verify;

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use mentions::MentionsQueue;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use notifier::{
    AddIdentity, ChannelHealthOf, Clock, Expand, NoticeWork, Notifier, NotifierError,
    NotifierQueue, PasswordReset, PermissionsOf, RaiseInput, RecipientRef, Render, ReplyInput,
    ReplyOutcome, ResetIdentity, RoutedEvent, RoutedEvents, RoutedHost, SendDirect,
};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use push_devices::{
    PullInboxSinceOptions, PullInboxSinceResult, PushDeviceRegistration, RegisterPushDevice,
    DEFAULT_PUSH_DEVICE_CAP, DEFAULT_PUSH_DEVICE_FAILURE_CAP,
};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use replies::{approval_replies, ReplyAction, ReplyContext};
#[cfg(all(feature = "server", any(feature = "postgres", feature = "sqlite")))]
pub use routes::NotifierRoutes;

use std::collections::BTreeMap;

use serde::Deserialize;
use serde_json::{Map, Value};

use crate::auth::covers;
use crate::uuid62::{parse_uuid, uuid_to_base62};

/// How long a delivery that ended is kept before a prune deletes it.
pub const DEFAULT_DELIVERY_RETENTION_DAYS: u64 = 90;

/// How long a delivery that an adapter reports on may go unreported before
/// it falls through to the next channel.
pub const DEFAULT_DELIVERY_TIMEOUT_SECONDS: u64 = 300;

/// How long an adapter's health check holds before it is asked again, in
/// milliseconds.
pub const HEALTH_TTL_MS: u64 = 60_000;

/// How long a code sent to an address answers.
pub const CODE_TTL_SECONDS: u64 = 1800;

/// How many wrong answers a code takes before it is spent.
pub const CODE_ATTEMPTS: i64 = 5;

/// The channel kind of the in-app inbox, which every notice reaches.
pub const INAPP: &str = "inapp";

/// The prefix of a subject that names a role's holders: a Comments mention
/// of role:<name> (#713), which a route's `{ payload }` recipient reaches.
pub const ROLE_SUBJECT: &str = "role:";

/// The urgencies of an event (D153), from the most pressing.
pub const URGENT: &str = "urgent";
/// Sent now, or at the end of the recipient's quiet hours.
pub const NORMAL: &str = "normal";
/// Batched into the recipient's next digest.
pub const DIGEST: &str = "digest";
/// History alone: a notice in the inbox, nothing sent.
pub const RECORD: &str = "record";

/// The verbs that acknowledge a notice.
pub const ACK_VERBS: &[&str] = &["ack", "ok", "acknowledge", "acknowledged"];

/// The verb that undoes the latest action on a notice.
pub const UNDO_VERB: &str = "undo";

/// The same id in one form, whatever form a UUID came in: a UUID's base62,
/// and any other text as it is.
pub fn same_id(id: &str) -> String {
    match parse_uuid(id) {
        Some(uuid) => uuid_to_base62(uuid),
        None => id.to_owned(),
    }
}

/// An address normalised as the kind of address it is: an email address in
/// lower case, a phone number as `+` and its digits, a handle trimmed (with
/// email handles lowercased and E.164 phone handles normalised).
pub fn normalise_address(kind: &str, address: &str) -> String {
    let text = address.trim();
    match kind {
        "email" => text.to_lowercase(),
        "phone" => {
            let digits: String = text.chars().filter(char::is_ascii_digit).collect();
            if text.starts_with('+') || text.starts_with("00") {
                format!("+{}", digits.strip_prefix("00").unwrap_or(&digits))
            } else {
                format!("+{digits}")
            }
        }
        "handle" => {
            if is_email_handle(text) {
                return text.to_lowercase();
            }
            if let Some(normalized) = normalise_phone_handle(text) {
                return normalized;
            }
            text.to_owned()
        }
        _ => text.to_owned(),
    }
}

fn is_email_handle(text: &str) -> bool {
    let Some((local, domain)) = text.split_once('@') else {
        return false;
    };
    if local.is_empty() || domain.contains('@') || text.chars().any(char::is_whitespace) {
        return false;
    }
    let mut chars = domain.chars();
    if chars.next().is_none() || chars.next_back().is_none() {
        return false;
    }
    chars.any(|c| c == '.')
}

fn normalise_phone_handle(text: &str) -> Option<String> {
    let rest = text.strip_prefix('+').or_else(|| text.strip_prefix("00"))?;
    if rest.is_empty() {
        return None;
    }
    let mut digits = String::with_capacity(rest.len());
    for c in rest.chars() {
        if c.is_ascii_digit() {
            digits.push(c);
        } else if matches!(c, '(' | ')' | '.' | '-') || c.is_whitespace() {
            continue;
        } else {
            return None;
        }
    }
    if (7..=15).contains(&digits.len()) {
        Some(format!("+{digits}"))
    } else {
        None
    }
}

/// The kind of address a channel kind sends to unless the notifier is told
/// otherwise: email to email, sms and voice to phone, any other to handle.
pub fn default_address_kind(channel: &str) -> &'static str {
    match channel {
        "email" => "email",
        "sms" | "voice" => "phone",
        _ => "handle",
    }
}

/// The SHA-256 of a code, in hex, as the channel identities hold it: the
/// code trimmed and in upper case.
pub fn code_hash(code: &str) -> String {
    let digest = aws_lc_rs::digest::digest(
        &aws_lc_rs::digest::SHA256,
        code.trim().to_uppercase().as_bytes(),
    );
    digest.as_ref().iter().map(|b| format!("{b:02x}")).collect()
}

/// A reply's words as the keyword interpreter reads them: its verb in
/// lower case, the reference it names after the verb (`done 142`, `ack
/// #7`), and the words after.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ReadReply {
    pub verb: String,
    pub reference: Option<i64>,
    pub args: Vec<String>,
}

impl ReadReply {
    /// Whether the verb acknowledges.
    pub fn acknowledges(&self) -> bool {
        ACK_VERBS.contains(&self.verb.as_str())
    }

    /// Whether the verb undoes.
    pub fn undoes(&self) -> bool {
        self.verb == UNDO_VERB
    }
}

/// Reads a reply's text: its first word is the verb, a second of digits
/// (with or without `#`) the reference, and the rest its words.
pub fn read_reply(text: &str) -> ReadReply {
    let mut words = text.split_whitespace();
    let verb = words.next().unwrap_or_default().to_lowercase();
    let mut args: Vec<String> = words.map(str::to_owned).collect();
    let mut reference = None;
    if let Some(first) = args.first() {
        let digits = first.strip_prefix('#').unwrap_or(first);
        if !digits.is_empty() && digits.chars().all(|c| c.is_ascii_digit()) {
            reference = digits.parse::<i64>().ok();
            if reference.is_some() {
                args.remove(0);
            }
        }
    }
    ReadReply {
        verb,
        reference,
        args,
    }
}

/// Whether a reply's text is shaped as a code an address answers its
/// verification with: four to twelve letters and digits.
pub fn looks_like_code(text: &str) -> bool {
    let text = text.trim();
    (4..=12).contains(&text.len()) && text.chars().all(|c| c.is_ascii_alphanumeric())
}

/// Whether `c` is whitespace as JavaScript's `\s` reads it: Unicode
/// whitespace and U+FEFF, excluding U+0085.
fn js_space(c: char) -> bool {
    c != '\u{85}' && (c.is_whitespace() || c == '\u{feff}')
}

/// The `#<digits>` reference a free-text reply names anywhere in its words,
/// at start or whitespace boundaries and followed by whitespace, punctuation
/// (`. , ; : ! ?`), or end of string (#602, #607).
pub fn reference_in_text(text: &str) -> Option<i64> {
    let mut prev_space = true;
    for (idx, ch) in text.char_indices() {
        if ch == '#' && prev_space {
            let after_hash = &text[idx + ch.len_utf8()..];
            let digit_len = after_hash.bytes().take_while(u8::is_ascii_digit).count();
            if digit_len > 0 {
                let tail = &after_hash[digit_len..];
                let ok_end = match tail.chars().next() {
                    None => true,
                    Some(next) => {
                        js_space(next) || matches!(next, '.' | ',' | ';' | ':' | '!' | '?')
                    }
                };
                if ok_end {
                    if let Ok(n) = after_hash[..digit_len].parse::<i64>() {
                        return Some(n);
                    }
                }
            }
        }
        prev_space = js_space(ch);
    }
    None
}

/// The minutes of the day of a time of day: `HH:MM`, or the `HH:MM:SS` a
/// `Temporal.Time` is stored as, its seconds dropped.
fn minutes_of(text: &str) -> Option<u32> {
    let (hour, rest) = text.split_once(':')?;
    let minute = match rest.split_once(':') {
        Some((minute, seconds)) => {
            let (whole, fraction) = seconds.split_once('.').unwrap_or((seconds, "0"));
            if whole.len() != 2
                || fraction.is_empty()
                || !whole
                    .chars()
                    .chain(fraction.chars())
                    .all(|c| c.is_ascii_digit())
            {
                return None;
            }
            minute
        }
        None => rest,
    };
    if hour.is_empty()
        || hour.len() > 2
        || minute.len() != 2
        || !hour
            .chars()
            .chain(minute.chars())
            .all(|c| c.is_ascii_digit())
    {
        return None;
    }
    Some(hour.parse::<u32>().ok()? * 60 + minute.parse::<u32>().ok()?)
}

/// How many seconds from a wall time (its minutes of the day and its
/// second) until the quiet hours `[start, end)` end, or 0 when it is
/// outside them. A window that crosses midnight (22:00 to 07:00) is read as
/// one. It counts wall minutes, which a night the clocks change inside the
/// window gets wrong by the change: the notifier holds a notice with
/// `quiet_delay_at` (#602), from the UTC instant in the zone.
pub fn quiet_delay_seconds(
    wall_minutes: u32,
    second: u32,
    start: Option<&str>,
    end: Option<&str>,
) -> u64 {
    let (Some(from), Some(to)) = (start.and_then(minutes_of), end.and_then(minutes_of)) else {
        return 0;
    };
    if from == to {
        return 0;
    }
    let now = wall_minutes;
    let inside = if from < to {
        now >= from && now < to
    } else {
        now >= from || now < to
    };
    if !inside {
        return 0;
    }
    let minutes = (u64::from(to) + 1440 - u64::from(now)) % 1440;
    (minutes * 60).saturating_sub(u64::from(second))
}

/// The first UTC instant whose wall time in `tz` reaches `date` at
/// `minutes` past midnight: the instant the clock shows it, the earlier of
/// two when the clocks go back over it, and the instant of the jump when
/// they go forward past it (D153, #602).
#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn instant_of_wall(
    date: jiff::civil::Date,
    minutes: u32,
    tz: &jiff::tz::TimeZone,
) -> Result<jiff::Timestamp, super::Error> {
    let extra_days = i64::from(minutes / 1440);
    let rem = minutes % 1440;
    let target_date = if extra_days == 0 {
        date
    } else {
        date.checked_add(jiff::Span::new().days(extra_days))
            .map_err(|err| super::Error::Invalid(format!("the quiet hours date: {err}")))?
    };
    let time = jiff::civil::Time::new((rem / 60) as i8, (rem % 60) as i8, 0, 0)
        .map_err(|err| super::Error::Invalid(format!("the quiet hours time: {err}")))?;
    let dt = target_date.to_datetime(time);
    let amb = tz.to_ambiguous_timestamp(dt);
    match amb.offset() {
        jiff::tz::AmbiguousOffset::Unambiguous { offset } => offset
            .to_timestamp(dt)
            .map_err(|err| super::Error::Invalid(format!("the quiet hours instant: {err}"))),
        jiff::tz::AmbiguousOffset::Fold { before, .. } => before
            .to_timestamp(dt)
            .map_err(|err| super::Error::Invalid(format!("the quiet hours instant: {err}"))),
        jiff::tz::AmbiguousOffset::Gap { before, after } => {
            // A wall time the clocks skip: the instant of the jump, the
            // first whose wall time passes dt.
            let probe = after
                .to_timestamp(dt)
                .map_err(|err| super::Error::Invalid(format!("the quiet hours instant: {err}")))?;
            if let Some(transition) = tz.following(probe).next() {
                Ok(transition.timestamp())
            } else {
                before
                    .to_timestamp(dt)
                    .map_err(|err| super::Error::Invalid(format!("the quiet hours instant: {err}")))
            }
        }
    }
}

/// How many seconds from `at` until the quiet hours `[start, end)` of
/// `zone` end, or 0 when `at` is outside them: the window of the day
/// before `at`'s and of `at`'s own day, each from the instant its start is
/// reached to the instant its end is (D153, #602).
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub fn quiet_delay_at(
    at: std::time::SystemTime,
    zone: &str,
    start: Option<&str>,
    end: Option<&str>,
) -> Result<u64, super::Error> {
    let (Some(from), Some(to)) = (start.and_then(minutes_of), end.and_then(minutes_of)) else {
        return Ok(0);
    };
    if from == to {
        return Ok(0);
    }
    let timestamp = jiff::Timestamp::try_from(at)
        .map_err(|err| super::Error::Invalid(format!("the time {at:?}: {err}")))?;
    let tz = jiff::tz::TimeZone::get(zone)
        .map_err(|err| super::Error::Invalid(format!("the time zone {zone}: {err}")))?;
    let ms = timestamp.as_nanosecond().div_euclid(1_000_000);
    let today = timestamp.to_zoned(tz.clone()).date();
    let yesterday = today
        .yesterday()
        .map_err(|err| super::Error::Invalid(format!("the quiet hours date: {err}")))?;
    let next_day = if from > to { 1440 } else { 0 };
    for day in [yesterday, today] {
        let opens = instant_of_wall(day, from, &tz)?
            .as_nanosecond()
            .div_euclid(1_000_000);
        let closes = instant_of_wall(day, next_day + to, &tz)?
            .as_nanosecond()
            .div_euclid(1_000_000);
        if ms >= opens && ms < closes {
            let remaining = u128::try_from(closes - ms).unwrap_or(0);
            return Ok(u64::try_from(remaining.div_ceil(1000)).unwrap_or(u64::MAX));
        }
    }
    Ok(0)
}

/// Whether `held`, a principal's permissions, may use `need` within `cap`,
/// the permissions its channel's trust leaves a reply (`None`: no cap).
pub fn reply_allows(held: &[String], cap: Option<&[String]>, need: &str) -> bool {
    if !held.iter().any(|h| covers(h, need)) {
        return false;
    }
    match cap {
        None => true,
        Some(cap) => cap.iter().any(|c| covers(c, need)),
    }
}

/// `held` narrowed to `cap`: each held permission `cap` covers, and each of
/// `cap`'s that a held one covers, each once in that order.
pub fn narrowed_permissions(held: &[String], cap: Option<&[String]>) -> Vec<String> {
    let Some(cap) = cap else {
        return held.to_vec();
    };
    let mut out: Vec<String> = Vec::new();
    for h in held {
        for c in cap {
            let next = if covers(c, h) {
                Some(h)
            } else if covers(h, c) {
                Some(c)
            } else {
                None
            };
            if let Some(next) = next {
                if !out.contains(next) {
                    out.push(next.clone());
                }
            }
        }
    }
    out
}

/// A to-one relation a recipient path steps through or ends at (#808).
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct PathRelation {
    /// The relation field name on the schema (`assignee`, `project`).
    pub field: String,
    /// The foreign-key member on the row (`assigneeId`, `projectId`).
    pub column: String,
    /// The target table type name.
    pub target: String,
}

/// A table's key and to-one relations as recipient path resolution reads them (#808).
#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
pub struct PathTable {
    pub key: String,
    #[serde(default)]
    pub relations: Vec<PathRelation>,
}

/// Splits a recipient path on `.`, refusing an empty path or empty segment.
pub(crate) fn split_recipient_path(path: &str) -> Option<Vec<&str>> {
    if path.is_empty() {
        return None;
    }
    let steps: Vec<&str> = path.split('.').collect();
    if steps.iter().any(|s| s.is_empty()) {
        return None;
    }
    Some(steps)
}

fn scalar_text(value: &Value) -> Option<String> {
    let text = match value {
        Value::Null | Value::Array(_) | Value::Object(_) => return None,
        Value::String(s) => s.clone(),
        other => other.to_string(),
    };
    if text.is_empty() {
        None
    } else {
        Some(text)
    }
}

fn extract_key(value: Option<&Value>, target_key: &str) -> Option<String> {
    match value? {
        Value::Null | Value::Array(_) => None,
        Value::Object(map) => scalar_text(map.get(target_key)?),
        other => scalar_text(other),
    }
}

fn relation_key_of(
    row: &Map<String, Value>,
    relation: &PathRelation,
    target_key: &str,
) -> Option<String> {
    extract_key(row.get(&relation.column), target_key)
        .or_else(|| extract_key(row.get(&relation.field), target_key))
}

/// Advances one middle step of a recipient path through a to-one relation.
pub(crate) fn step_path_relation<F>(
    table: &PathTable,
    row: &Map<String, Value>,
    step: &str,
    target_key_of: F,
) -> Option<(String, String)>
where
    F: Fn(&str) -> String,
{
    let relation = table.relations.iter().find(|r| r.field == step)?;
    let target_key = target_key_of(&relation.target);
    let key = relation_key_of(row, relation, &target_key)?;
    Some((relation.target.clone(), key))
}

/// Reads recipient ids at the final step of a recipient path: an own field
/// or a to-one relation named by either its field name (`assignee`) or its
/// key member (`assigneeId`).
pub(crate) fn read_path_recipients<F>(
    table: &PathTable,
    row: &Map<String, Value>,
    step: &str,
    target_key_of: F,
) -> Vec<String>
where
    F: Fn(&str) -> String,
{
    if let Some(relation) = table
        .relations
        .iter()
        .find(|r| r.field == step || r.column == step)
    {
        let target_key = target_key_of(&relation.target);
        return relation_key_of(row, relation, &target_key)
            .into_iter()
            .collect();
    }
    match row.get(step) {
        None | Some(Value::Null) | Some(Value::Object(_)) => Vec::new(),
        Some(Value::Array(items)) => items.iter().filter_map(scalar_text).collect(),
        Some(other) => scalar_text(other).into_iter().collect(),
    }
}

/// Resolves `path` over in-memory tables and rows (#808): each middle step
/// follows a to-one relation by its field name, and the last step reads an
/// own scalar/list field or a to-one relation named by either its field
/// name (`assignee`) or its key member (`assigneeId`). Shared with
/// TypeScript's `resolveRecipientPath` and Go's `ResolveRecipientPath`
/// through `notify_parity.json`.
pub fn resolve_recipient_path(
    tables: &BTreeMap<String, PathTable>,
    rows: &BTreeMap<String, BTreeMap<String, Map<String, Value>>>,
    table: &str,
    key: &str,
    path: &str,
) -> Vec<String> {
    let Some(steps) = split_recipient_path(path) else {
        return Vec::new();
    };
    let Some(mut def) = tables.get(table) else {
        return Vec::new();
    };
    let Some(mut row) = rows.get(table).and_then(|t| t.get(key)) else {
        return Vec::new();
    };
    let target_key_of = |target: &str| {
        tables
            .get(target)
            .map(|t| t.key.as_str())
            .filter(|k| !k.is_empty())
            .unwrap_or("id")
            .to_owned()
    };
    for (i, step) in steps.iter().enumerate() {
        if i == steps.len() - 1 {
            return read_path_recipients(def, row, step, target_key_of);
        }
        let Some((next_table, next_key)) = step_path_relation(def, row, step, target_key_of) else {
            return Vec::new();
        };
        let Some(next_def) = tables.get(&next_table) else {
            return Vec::new();
        };
        let Some(next_row) = rows.get(&next_table).and_then(|t| t.get(&next_key)) else {
            return Vec::new();
        };
        def = next_def;
        row = next_row;
    }
    Vec::new()
}

#[cfg(test)]
mod tests {
    use super::*;

    use crate::orm::values::string_list as strings;

    /// The vectors the TypeScript runtime's notify-parity test writes
    /// (`NOTIFY_PARITY_WRITE=1 bun test src/notify-parity.test.ts`).
    #[test]
    fn the_parity_vectors_hold() {
        let text = include_str!("../../../../testdata/notify_parity.json");
        let vectors: Value = serde_json::from_str(text).unwrap();
        for case in vectors["addresses"].as_array().unwrap() {
            let got = normalise_address(
                case["kind"].as_str().unwrap(),
                case["address"].as_str().unwrap(),
            );
            assert_eq!(got, case["want"].as_str().unwrap(), "address {case}");
        }
        for case in vectors["replies"].as_array().unwrap() {
            let text = case["text"].as_str().unwrap();
            let read = read_reply(text);
            let want = &case["want"];
            assert_eq!(read.verb, want["verb"].as_str().unwrap(), "reply {case}");
            assert_eq!(read.reference, want["reference"].as_i64(), "reply {case}");
            assert_eq!(read.args, strings(&want["args"]), "reply {case}");
            assert_eq!(
                read.acknowledges(),
                want["ack"].as_bool().unwrap(),
                "reply {case}"
            );
            assert_eq!(
                read.undoes(),
                want["undo"].as_bool().unwrap(),
                "reply {case}"
            );
            assert_eq!(
                looks_like_code(text),
                want["code"].as_bool().unwrap(),
                "reply {case}"
            );
        }
        for case in vectors["referenceInText"].as_array().unwrap() {
            let text = case["text"].as_str().unwrap();
            assert_eq!(
                reference_in_text(text),
                case["want"].as_i64(),
                "referenceInText {case}"
            );
        }
        for case in vectors["quietHours"].as_array().unwrap() {
            let wall = case["wall"].as_str().unwrap();
            let parts: Vec<u32> = wall.split(':').map(|p| p.parse().unwrap()).collect();
            let got = quiet_delay_seconds(
                parts[0] * 60 + parts[1],
                parts[2],
                case["start"].as_str(),
                case["end"].as_str(),
            );
            assert_eq!(got, case["want"].as_u64().unwrap(), "quiet hours {case}");
            #[cfg(any(feature = "postgres", feature = "sqlite"))]
            {
                let at: std::time::SystemTime = case["at"]
                    .as_str()
                    .unwrap()
                    .parse::<jiff::Timestamp>()
                    .unwrap()
                    .into();
                let (minutes, second, _) =
                    super::super::store::wall_in_zone(at, case["zone"].as_str().unwrap()).unwrap();
                assert_eq!(
                    (minutes, second),
                    (parts[0] * 60 + parts[1], parts[2]),
                    "wall time {case}"
                );
                let got_at = quiet_delay_at(
                    at,
                    case["zone"].as_str().unwrap(),
                    case["start"].as_str(),
                    case["end"].as_str(),
                )
                .unwrap();
                assert_eq!(
                    got_at,
                    case["want"].as_u64().unwrap(),
                    "quiet hours at {case}"
                );
            }
        }
        #[cfg(any(feature = "postgres", feature = "sqlite"))]
        for case in vectors["quietHoursAcrossChanges"].as_array().unwrap() {
            let at: std::time::SystemTime = case["at"]
                .as_str()
                .unwrap()
                .parse::<jiff::Timestamp>()
                .unwrap()
                .into();
            let got = quiet_delay_at(
                at,
                case["zone"].as_str().unwrap(),
                case["start"].as_str(),
                case["end"].as_str(),
            )
            .unwrap();
            assert_eq!(
                got,
                case["want"].as_u64().unwrap(),
                "quiet hours across changes {case}"
            );
        }
        for case in vectors["trust"].as_array().unwrap() {
            let held = strings(&case["held"]);
            let cap = case["cap"].as_array().map(|_| strings(&case["cap"]));
            let need = case["need"].as_str().unwrap();
            assert_eq!(
                reply_allows(&held, cap.as_deref(), need),
                case["allows"].as_bool().unwrap(),
                "trust {case}"
            );
            assert_eq!(
                narrowed_permissions(&held, cap.as_deref()),
                strings(&case["narrowed"]),
                "trust {case}"
            );
        }
        for case in vectors["codeHashes"].as_array().unwrap() {
            assert_eq!(
                code_hash(case["code"].as_str().unwrap()),
                case["want"].as_str().unwrap(),
                "code {case}"
            );
        }
        for case in vectors["sameIds"].as_array().unwrap() {
            assert_eq!(
                same_id(case["id"].as_str().unwrap()),
                case["want"].as_str().unwrap(),
                "id {case}"
            );
        }
        assert_path_vectors(&vectors["paths"]);
    }

    fn assert_path_vectors(paths: &Value) {
        let tables: BTreeMap<String, PathTable> =
            serde_json::from_value(paths["tables"].clone()).unwrap();
        let rows: BTreeMap<String, BTreeMap<String, Map<String, Value>>> =
            serde_json::from_value(paths["rows"].clone()).unwrap();
        let path_cases = paths["cases"].as_array().unwrap();
        assert!(!path_cases.is_empty(), "paths section is empty");
        for case in path_cases {
            let got = resolve_recipient_path(
                &tables,
                &rows,
                case["table"].as_str().unwrap(),
                case["key"].as_str().unwrap(),
                case["path"].as_str().unwrap(),
            );
            assert_eq!(got, strings(&case["want"]), "path {case}");
        }
    }

    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    #[test]
    fn quiet_delay_at_rounds_subsecond_up_and_validates_zone() {
        // Spring-forward night 2027-03-14: 01:00 to 02:30 ends at jump 07:00:00Z.
        let at_exact: std::time::SystemTime = "2027-03-14T06:59:59Z"
            .parse::<jiff::Timestamp>()
            .unwrap()
            .into();
        let at_frac: std::time::SystemTime = "2027-03-14T06:59:59.500Z"
            .parse::<jiff::Timestamp>()
            .unwrap()
            .into();
        let at_jump: std::time::SystemTime = "2027-03-14T07:00:00Z"
            .parse::<jiff::Timestamp>()
            .unwrap()
            .into();
        assert_eq!(
            quiet_delay_at(at_exact, "America/New_York", Some("01:00"), Some("02:30")).unwrap(),
            1
        );
        assert_eq!(
            quiet_delay_at(at_frac, "America/New_York", Some("01:00"), Some("02:30")).unwrap(),
            1
        );
        assert_eq!(
            quiet_delay_at(at_jump, "America/New_York", Some("01:00"), Some("02:30")).unwrap(),
            0
        );
        assert_eq!(
            quiet_delay_at(at_exact, "Nowhere/Else", None, None).unwrap(),
            0
        );
        assert!(quiet_delay_at(at_exact, "Nowhere/Else", Some("22:00"), Some("07:00")).is_err());
    }
}
