//! The calendar (D152, D188): the dates of many tables' rows, merged into
//! one read and one iCalendar feed, as the TypeScript runtime's
//! `calendar.ts` reads and serves them, with its entries, its feed's grant
//! and its refusals.
//!
//! A table's `@calendarSource` declarations are its definition's
//! [`Table::calendar`](super::Table::calendar) entries: a source dates each
//! row by a date or date-time field (to an end field when it spans), or
//! each occurrence of the table's Recurrence by its due time, and titles
//! each entry by a field of the row. [`read_calendar`] reads every source
//! in a window, each row through its table's repository opened for the
//! caller (`with_access`), so a row's audience and the caller's grants
//! hold as they hold on any read (D156); an occurrence is shown only when
//! its row is. A source the caller lacks the permission of is left out:
//! the schema's (`@calendarSource`'s permission, #601), or the one
//! [`CalendarOptions::permissions`] names for it, which wins.
//!
//! The feed is for a calendar client, which sends no Authorization header:
//! its URL holds a token. The token is a grant (D156) of the database's
//! `@accessGrants` table: its holder the user it reads as (holder kind
//! user), its role a row of the UserRole table whose permissions bound what
//! the feed may read, its target the feed itself (target type
//! `CalendarFeed;detail=...;sources=...`, target id the holder), its end a
//! year on unless set. `access::GrantAuthenticator` refuses such a grant on
//! every other route, so a leaked feed URL reads the feed and nothing else;
//! a revoked or expired one is refused at the next fetch, and rotating one
//! revokes it and issues another with the same scope. Its detail is full
//! (each entry's title) or busy ("Busy" and a reference number, a short
//! hash of the entry's source and key, which its owner looks up).
//!
//! Rust has no ambient caller (D181), so the read takes the caller's
//! principal and opens the repositories for it itself. On Postgres the
//! read runs on a pool's client (D188); on a SQLite file through the
//! SQLite repositories, the same read in SQLite's words ([`sqlite`],
//! #615).

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::Value;

#[cfg(feature = "server")]
use super::rfc3339_millis;
use super::{epoch_millis, Error};
use crate::civil::to_days;

/// The occurrences sub-table an occurrences source reads: the table,
/// unquoted, and its columns of the row's key, an occurrence's key, its
/// wall due, its due instant and its state.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct CalendarOccurrences {
    pub table: String,
    pub row: String,
    pub key: String,
    #[serde(default)]
    pub due: String,
    pub due_at: String,
    pub state: String,
}

/// One `@calendarSource` of a table, as its definition carries it (D152).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[allow(missing_docs)]
pub struct CalendarSource {
    pub name: String,
    pub kind: String,
    pub title: String,
    #[serde(default)]
    pub color: Option<String>,
    #[serde(default)]
    pub field: Option<String>,
    #[serde(default)]
    pub end: Option<String>,
    #[serde(default)]
    pub owner: Option<String>,
    /// The permission the schema's source needs (#601);
    /// [`CalendarOptions::permissions`] may name another, which wins.
    #[serde(default)]
    pub permission: Option<String>,
    #[serde(default)]
    pub occurrences: Option<CalendarOccurrences>,
}

impl CalendarSource {
    /// The permission a caller needs to read the source under `options`:
    /// the one they name for it, else the schema's (#601); `None` for none.
    pub fn permission_under<'a>(&'a self, options: &'a CalendarOptions) -> Option<&'a String> {
        options
            .permissions
            .get(&self.name)
            .or(self.permission.as_ref())
    }
}

/// An occurrence's key, its wall due and its state, on its entry.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[allow(missing_docs)]
pub struct CalendarOccurrence {
    pub key: String,
    pub due: String,
    pub state: String,
}

/// One entry of the calendar.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CalendarEntry {
    /// The source's name.
    pub source: String,
    /// The source's kind.
    pub kind: String,
    /// The source's color.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub color: Option<String>,
    /// The row's table type.
    #[serde(rename = "type")]
    pub table: String,
    /// The row's key, in its wire form.
    pub key: String,
    /// The row's title.
    pub title: String,
    /// When it starts: an instant in RFC 3339, or a date for an all-day
    /// entry.
    pub start: String,
    /// When it ends, in the start's form.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub end: Option<String>,
    /// An entry of a date, which has no time.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub all_day: bool,
    /// An occurrence's key, its wall due and its state.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub occurrence: Option<CalendarOccurrence>,
}

/// Which rows a read keeps to.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum CalendarScope {
    /// Every row the caller reads.
    #[default]
    All,
    /// Only rows whose source's owner field holds the caller.
    Mine,
}

/// What [`read_calendar`] reads: a window of instants or dates, and which
/// sources.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct CalendarRead {
    /// The earliest start, an RFC 3339 instant, a date, or epoch
    /// milliseconds.
    pub from: String,
    /// The start every entry falls before, in the same forms.
    pub to: String,
    /// Only these sources, by name; every one when absent.
    pub sources: Option<Vec<String>>,
    /// Which rows.
    pub scope: CalendarScope,
    /// At most this many entries per source; 500 unless set, at most 5000.
    pub limit: Option<u32>,
}

/// What the calendar takes beside the repositories.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct CalendarOptions {
    /// The permission each source needs, by its name: a caller without it
    /// reads none of its entries. A source not named needs the schema's
    /// ([`CalendarSource::permission`]), or none beyond its table's
    /// audience and grants.
    pub permissions: BTreeMap<String, String>,
}

/// A read of the calendar: its entries in start order, and whether a
/// source held more than the limit.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct Calendar {
    /// The entries, in start order, ties by source and key.
    pub entries: Vec<CalendarEntry>,
    /// A source held more than the limit.
    pub more: bool,
}

/// An instant's text as epoch milliseconds: RFC 3339, a date (its
/// midnight in UTC), or a whole number of milliseconds, as a JavaScript
/// `Date` reads one; [`Error::Invalid`] for any other.
pub fn instant(text: &str, what: &str) -> Result<i64, Error> {
    let text = text.trim();
    if let Some(at) = epoch_millis(text) {
        return Ok(at);
    }
    if let Some(days) = date_days(text) {
        return Ok(days * 86_400_000);
    }
    if !text.is_empty()
        && text
            .bytes()
            .enumerate()
            .all(|(i, c)| c.is_ascii_digit() || (i == 0 && c == b'-'))
    {
        if let Ok(at) = text.parse::<i64>() {
            return Ok(at);
        }
    }
    Err(Error::Invalid(format!(
        "read_calendar: {what} is no instant: {text}"
    )))
}

/// A `YYYY-MM-DD` date as days since the epoch.
fn date_days(text: &str) -> Option<i64> {
    let b = text.as_bytes();
    if b.len() != 10 || b[4] != b'-' || b[7] != b'-' {
        return None;
    }
    let number = |range: std::ops::Range<usize>| -> Option<i64> {
        let digits = text.get(range)?;
        digits
            .bytes()
            .all(|c| c.is_ascii_digit())
            .then(|| digits.parse().ok())?
    };
    let (year, month, day) = (number(0..4)?, number(5..7)?, number(8..10)?);
    if !(1..=12).contains(&month) || !(1..=31).contains(&day) {
        return None;
    }
    Some(to_days(year, month, day))
}

/// Epoch milliseconds in RFC 3339, in UTC, to the millisecond.
pub fn iso(millis: i64) -> String {
    crate::civil::format_rfc3339(millis.into(), crate::civil::Precision::Millis)
}

/// The date of epoch milliseconds, `YYYY-MM-DD`, in UTC.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn date_of(millis: i64) -> String {
    let (year, month, day) = crate::civil::from_days(millis.div_euclid(86_400_000));
    format!("{year:04}-{month:02}-{day:02}")
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn text(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        Value::Null => String::new(),
        other => other.to_string(),
    }
}

// ---- the iCalendar feed ----

/// What a feed shows of each entry: its title, or "Busy" and a reference
/// number.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum CalendarDetail {
    /// Each entry's title, kind and state.
    Full,
    /// "Busy" and a reference number alone.
    #[default]
    Busy,
}

impl CalendarDetail {
    fn as_str(self) -> &'static str {
        match self {
            CalendarDetail::Full => "full",
            CalendarDetail::Busy => "busy",
        }
    }
}

/// What a calendar feed's grant's target type begins with; its scope
/// follows, `;detail=busy;sources=a,b`.
pub const CALENDAR_FEED: &str = "CalendarFeed";

/// How long a feed's token lasts unless its issue says: a year, in days.
pub const CALENDAR_FEED_DAYS: u64 = 365;

/// Whether a grant's target type is a calendar feed's.
pub fn is_calendar_feed(target_type: &str) -> bool {
    target_type == CALENDAR_FEED
        || target_type
            .strip_prefix(CALENDAR_FEED)
            .is_some_and(|rest| rest.starts_with(';'))
}

/// What a feed reads, as its grant's target type holds it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct CalendarFeedScope {
    /// What it shows of each entry.
    pub detail: CalendarDetail,
    /// Only these sources; every one when absent.
    pub sources: Option<Vec<String>>,
}

/// A feed's scope as its grant's target type: `CalendarFeed;detail=...`
/// and its sources.
pub fn feed_target_type(scope: &CalendarFeedScope) -> String {
    let mut out = format!("{CALENDAR_FEED};detail={}", scope.detail.as_str());
    if let Some(sources) = scope.sources.as_ref().filter(|s| !s.is_empty()) {
        out.push_str(";sources=");
        out.push_str(&sources.join(","));
    }
    out
}

/// The scope a feed's grant's target type holds.
pub fn feed_scope_of(target_type: &str) -> CalendarFeedScope {
    let mut detail = CalendarDetail::Busy;
    let mut sources = None;
    for part in target_type.split(';').skip(1) {
        let (name, value) = part.split_once('=').unwrap_or((part, ""));
        match name {
            "detail" if value == "full" => detail = CalendarDetail::Full,
            "sources" => {
                let list: Vec<String> = value
                    .split(',')
                    .filter(|s| !s.is_empty())
                    .map(str::to_owned)
                    .collect();
                if !list.is_empty() {
                    sources = Some(list);
                }
            }
            _ => {}
        }
    }
    CalendarFeedScope { detail, sources }
}

/// A short reference to an entry, for a busy feed: eight characters of
/// base32 of the SHA-256 of its source, key and occurrence.
pub fn calendar_reference(entry: &CalendarEntry) -> String {
    const ALPHABET: &[u8] = b"ABCDEFGHJKLMNPQRSTUVWXYZ23456789";
    let occurrence = entry.occurrence.as_ref().map_or("", |o| o.key.as_str());
    let digest = aws_lc_rs::digest::digest(
        &aws_lc_rs::digest::SHA256,
        format!("{}\u{0}{}\u{0}{occurrence}", entry.source, entry.key).as_bytes(),
    );
    digest.as_ref()[..8]
        .iter()
        .map(|byte| char::from(ALPHABET[usize::from(*byte % 32)]))
        .collect()
}

fn ics_text(value: &str) -> String {
    value
        .replace('\\', "\\\\")
        .replace(';', "\\;")
        .replace(',', "\\,")
        .replace("\r\n", "\\n")
        .replace('\n', "\\n")
}

/// A content line folded at 75 octets, as RFC 5545 (3.1) has it.
fn fold(line: &str) -> String {
    if line.len() <= 75 {
        return line.to_owned();
    }
    let mut out: Vec<String> = Vec::new();
    let mut current = String::new();
    for c in line.chars() {
        let limit = if out.is_empty() { 75 } else { 74 };
        if current.len() + c.len_utf8() > limit {
            out.push(std::mem::take(&mut current));
        }
        current.push(c);
    }
    out.push(current);
    out.join("\r\n ")
}

/// An instant's text as iCalendar's UTC form, `YYYYMMDDTHHMMSSZ`.
fn ics_instant(value: &str) -> String {
    let millis = epoch_millis(value)
        .or_else(|| date_days(value).map(|days| days * 86_400_000))
        .unwrap_or_default();
    let iso = iso(millis);
    // 2026-01-02T03:04:05.678Z
    format!(
        "{}{}{}T{}{}{}Z",
        &iso[0..4],
        &iso[5..7],
        &iso[8..10],
        &iso[11..13],
        &iso[14..16],
        &iso[17..19]
    )
}

/// The entries as an iCalendar document (RFC 5545): one VEVENT each, an
/// all-day entry a date, its summary its title, or "Busy" and its
/// reference for a busy feed, which carries nothing else of the row.
/// `now_millis` stamps each event.
pub fn calendar_ics(
    entries: &[CalendarEntry],
    detail: CalendarDetail,
    now_millis: i64,
    name: &str,
) -> String {
    let mut lines = vec![
        "BEGIN:VCALENDAR".to_owned(),
        "VERSION:2.0".to_owned(),
        "PRODID:-//superschematic//calendar//EN".to_owned(),
        "CALSCALE:GREGORIAN".to_owned(),
        format!("X-WR-CALNAME:{}", ics_text(name)),
    ];
    let stamp = ics_instant(&iso(now_millis));
    for entry in entries {
        let reference = calendar_reference(entry);
        lines.push("BEGIN:VEVENT".to_owned());
        let uid = entry
            .occurrence
            .as_ref()
            .map_or(entry.start.as_str(), |o| o.key.as_str());
        lines.push(format!("UID:{reference}-{}@superschematic", ics_text(uid)));
        lines.push(format!("DTSTAMP:{stamp}"));
        if entry.all_day {
            lines.push(format!(
                "DTSTART;VALUE=DATE:{}",
                entry.start.replace('-', "")
            ));
            if let Some(end) = &entry.end {
                lines.push(format!("DTEND;VALUE=DATE:{}", end.replace('-', "")));
            }
        } else {
            lines.push(format!("DTSTART:{}", ics_instant(&entry.start)));
            if let Some(end) = &entry.end {
                lines.push(format!("DTEND:{}", ics_instant(end)));
            }
        }
        match detail {
            CalendarDetail::Full => {
                lines.push(format!("SUMMARY:{}", ics_text(&entry.title)));
                lines.push(format!("CATEGORIES:{}", ics_text(&entry.kind)));
                if let Some(occurrence) = &entry.occurrence {
                    lines.push(format!(
                        "STATUS:{}",
                        if occurrence.state == "skipped" {
                            "CANCELLED"
                        } else {
                            "CONFIRMED"
                        }
                    ));
                }
            }
            CalendarDetail::Busy => {
                lines.push(format!("SUMMARY:Busy ({reference})"));
                lines.push("TRANSP:OPAQUE".to_owned());
            }
        }
        lines.push("END:VEVENT".to_owned());
    }
    lines.push("END:VCALENDAR".to_owned());
    let mut out = lines
        .iter()
        .map(|line| fold(line))
        .collect::<Vec<_>>()
        .join("\r\n");
    out.push_str("\r\n");
    out
}

/// The calendar as an MCP tool (D152): what `tools/list` answers of it.
pub fn calendar_mcp_tool() -> Value {
    serde_json::json!({
        "name": "calendar",
        "title": "Calendar",
        "description": "Reads the dates of every calendar source, rows and recurrence occurrences, in a window, as the caller reads them.",
        "inputSchema": {
            "type": "object",
            "additionalProperties": false,
            "required": ["from", "to"],
            "properties": {
                "from": { "type": "string", "description": "The earliest start, an ISO 8601 date or instant." },
                "to": { "type": "string", "description": "The start every entry falls before." },
                "sources": { "type": "array", "items": { "type": "string" }, "description": "Only these sources, by name." },
                "scope": { "enum": ["all", "mine"], "description": "mine: only rows the caller owns." }
            }
        },
        "annotations": { "readOnlyHint": true, "idempotentHint": true }
    })
}

/// The read a call of [`calendar_mcp_tool`] asks for, or the refusal of
/// arguments it cannot read.
pub fn calendar_tool_read(args: &serde_json::Map<String, Value>) -> Result<CalendarRead, Error> {
    let (Some(Value::String(from)), Some(Value::String(to))) = (args.get("from"), args.get("to"))
    else {
        return Err(Error::Invalid("from and to are required".to_owned()));
    };
    let sources = match args.get("sources") {
        Some(Value::Array(items)) => Some(
            items
                .iter()
                .filter_map(Value::as_str)
                .map(str::to_owned)
                .collect(),
        ),
        _ => None,
    };
    Ok(CalendarRead {
        from: from.clone(),
        to: to.clone(),
        sources,
        scope: if args.get("scope").and_then(Value::as_str) == Some("mine") {
            CalendarScope::Mine
        } else {
            CalendarScope::All
        },
        limit: None,
    })
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod dispatch;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod shared;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use shared::{CalendarFeedOf, IssueCalendarFeed, IssuedCalendarFeed};

#[cfg(feature = "postgres")]
pub use pg::*;

/// The calendar on a SQLite file (D152, D186, #615): the Postgres read,
/// feed and routes over the SQLite repositories.
#[cfg(feature = "sqlite")]
pub mod sqlite;

#[cfg(feature = "postgres")]
mod pg {
    use std::time::SystemTime;

    use deadpool_postgres::GenericClient;
    use serde_json::{Map, Value};

    use super::shared::{self, CalendarHost};
    use super::*;
    use crate::access::{IssueGrant, IssuedGrant};
    use crate::auth::Principal;
    use crate::orm::postgres::{Repositories, Tables};
    use crate::orm::{Bound, Definition, Error, FindOptions, Session, Values};

    /// The Postgres repositories as the calendar's host.
    pub(super) struct PgHost<'a, C> {
        pub(super) repositories: Repositories<'a, C>,
    }

    impl<'a, C: GenericClient + Sync> PgHost<'a, C> {
        /// The host over `repositories`' client, definition and session.
        fn of(repositories: &Repositories<'a, C>) -> Result<Self, Error> {
            Ok(Self {
                repositories: Repositories::new(repositories.client(), repositories.definition())?
                    .with_session(repositories.session().clone()),
            })
        }
    }

    impl<C: GenericClient + Sync> CalendarHost for PgHost<'_, C> {
        fn definition(&self) -> &Definition {
            self.repositories.definition()
        }
        fn session(&self) -> &Session<'_> {
            self.repositories.session()
        }
        async fn query(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
            shared::query(self.repositories.sql_host(), self.definition(), sql, args).await
        }

        fn reopen(&self, edit: impl FnOnce(&mut Session<'_>)) -> Result<Self, Error> {
            let mut session = self.repositories.session().clone();
            edit(&mut session);
            Ok(Self {
                repositories: Repositories::new(
                    self.repositories.client(),
                    self.repositories.definition(),
                )?
                .with_session(session),
            })
        }

        async fn find_many(
            &self,
            table: &str,
            filter: &Values,
            options: &FindOptions,
        ) -> Result<Vec<Values>, Error> {
            Ok(self
                .repositories
                .table(table)?
                .find_many(Some(filter), options)
                .await?
                .rows)
        }

        async fn find_one(&self, table: &str, filter: &Values) -> Result<Option<Values>, Error> {
            self.repositories
                .table(table)?
                .find_one(Some(filter), &FindOptions::default())
                .await
        }

        async fn issue_grant(&self, input: &IssueGrant) -> Result<IssuedGrant, Error> {
            crate::access::issue_grant(&self.repositories, input).await
        }

        async fn revoke_grant(&self, id: &str, at: SystemTime) -> Result<(), Error> {
            crate::access::revoke_grant_as(&self.system()?.repositories, id, at).await
        }

        async fn grant_ended(
            &self,
            grant: &Values,
            now: SystemTime,
        ) -> Result<Option<&'static str>, Error> {
            crate::access::grant_ended_as(&self.system()?.repositories, grant, now).await
        }
    }

    /// Reads the calendar as `principal` (D152): every source's entries
    /// whose start lies in `[from, to)`, each source's rows through its
    /// table's repository kept to what `principal` sees, so a row's
    /// audience and the principal's grants hold; an occurrence only when
    /// its row is read. Entries come in start order, ties by source and
    /// key; `more` says a source held more than the limit. `repositories`
    /// lend their client, keys and clock; whom they keep to is replaced by
    /// the principal.
    pub async fn read_calendar<C: GenericClient + Sync>(
        repositories: &Repositories<'_, C>,
        principal: Option<&Principal>,
        read: &CalendarRead,
        options: &CalendarOptions,
    ) -> Result<Calendar, Error> {
        let host = PgHost::of(repositories)?.reading_as(principal)?;
        shared::read_in(&host, principal, read, options).await
    }

    /// Issues a calendar feed (D152): a grant of the database's
    /// `@accessGrants` table that reads the feed alone, as its holder, and
    /// the token its URL holds, which only the holder is given. It writes
    /// through `repositories` as they are, so the grant records who made
    /// it.
    pub async fn issue_calendar_feed<C: GenericClient + Sync>(
        repositories: &Repositories<'_, C>,
        input: &IssueCalendarFeed,
    ) -> Result<IssuedCalendarFeed, Error> {
        shared::issue_in(&PgHost::of(repositories)?, input).await
    }

    /// Revokes a feed at `at`: its URL is refused at the next fetch. Only
    /// its holder's own feed; false for none.
    pub async fn revoke_calendar_feed<C: GenericClient + Sync>(
        client: &C,
        definition: &Definition,
        holder: &str,
        id: &str,
        at: SystemTime,
    ) -> Result<bool, Error> {
        let host = PgHost {
            repositories: Repositories::new(client, definition)?.as_system(),
        };
        shared::revoke_in(&host, holder, id, at).await
    }

    /// Rotates a feed: revokes it and issues another of the same scope,
    /// role and expiry, through `repositories`. Only its holder's own; none
    /// for none.
    pub async fn rotate_calendar_feed<C: GenericClient + Sync>(
        repositories: &Repositories<'_, C>,
        holder: &str,
        id: &str,
    ) -> Result<Option<IssuedCalendarFeed>, Error> {
        shared::rotate_in(&PgHost::of(repositories)?, holder, id).await
    }

    /// The principal and scope a feed's token reads as (D152), or the
    /// reason it is refused: no such feed, or one that was revoked or has
    /// expired.
    pub async fn calendar_feed_of<C: GenericClient + Sync>(
        client: &C,
        definition: &Definition,
        token: &str,
        now: SystemTime,
    ) -> Result<Result<CalendarFeedOf, String>, Error> {
        let host = PgHost {
            repositories: Repositories::new(client, definition)?.as_system(),
        };
        shared::feed_of_in(&host, token, now).await
    }

    /// Runs a call of [`calendar_mcp_tool`] as `principal`: its result, or
    /// its refusal, an [`Error::Invalid`] for arguments it cannot read.
    pub async fn call_calendar_tool<C: GenericClient + Sync>(
        repositories: &Repositories<'_, C>,
        principal: Option<&Principal>,
        args: &Map<String, Value>,
        options: &CalendarOptions,
    ) -> Result<Calendar, Error> {
        let read = calendar_tool_read(args)?;
        read_calendar(repositories, principal, &read, options).await
    }

    /// Calendar reads and feeds on these tables.
    #[cfg(feature = "server")]
    pub type CalendarRoutes = super::dispatch::CalendarRoutes<Tables>;

    /// Serve the caller's calendar, token feeds and feed management.
    #[cfg(feature = "server")]
    pub fn calendar_routes(routes: CalendarRoutes) -> axum::Router {
        super::dispatch::router(routes)
    }

    /// Calendar reads through the generated MCP endpoint.
    pub type CalendarTool = super::dispatch::CalendarTool<Tables>;
}

#[cfg(test)]
mod tests {
    use super::*;

    fn entry() -> CalendarEntry {
        CalendarEntry {
            source: "document".to_owned(),
            kind: "document".to_owned(),
            color: None,
            table: "Document".to_owned(),
            key: "abc".to_owned(),
            title: "A plan; in brief, with\nlines".to_owned(),
            start: "2026-01-02T03:04:05.000Z".to_owned(),
            end: None,
            all_day: false,
            occurrence: None,
        }
    }

    #[test]
    fn a_sources_permission_is_the_schemas_unless_the_options_name_one() {
        let source: CalendarSource = serde_json::from_value(serde_json::json!({
            "name": "contract", "kind": "renewal", "title": "title", "field": "endsOn", "permission": "contracts.read"
        }))
        .unwrap();
        let none = CalendarOptions::default();
        assert_eq!(
            source.permission_under(&none).map(String::as_str),
            Some("contracts.read")
        );
        let named = CalendarOptions {
            permissions: [("contract".to_owned(), "calendar.all".to_owned())].into(),
        };
        assert_eq!(
            source.permission_under(&named).map(String::as_str),
            Some("calendar.all")
        );
        let open = CalendarSource {
            permission: None,
            ..source
        };
        assert_eq!(open.permission_under(&none), None);
    }

    #[test]
    fn an_instant_is_rfc_3339_a_date_or_milliseconds() {
        assert_eq!(instant("1970-01-02", "from").unwrap(), 86_400_000);
        assert_eq!(instant("1970-01-01T00:00:01.5Z", "from").unwrap(), 1500);
        assert_eq!(instant("1500", "from").unwrap(), 1500);
        assert!(instant("soon", "from").is_err());
        assert_eq!(iso(1500), "1970-01-01T00:00:01.500Z");
    }

    #[test]
    fn a_feed_scope_reads_back_from_its_target_type() {
        let scope = CalendarFeedScope {
            detail: CalendarDetail::Full,
            sources: Some(vec!["a".to_owned(), "b".to_owned()]),
        };
        let target = feed_target_type(&scope);
        assert_eq!(target, "CalendarFeed;detail=full;sources=a,b");
        assert_eq!(feed_scope_of(&target), scope);
        assert!(is_calendar_feed(&target));
        assert!(is_calendar_feed("CalendarFeed"));
        assert!(!is_calendar_feed("CalendarFeeds"));
        assert_eq!(feed_scope_of("CalendarFeed").detail, CalendarDetail::Busy);
    }

    #[test]
    fn a_busy_feed_shows_a_reference_and_no_title() {
        let entry = entry();
        let reference = calendar_reference(&entry);
        assert_eq!(reference.len(), 8);
        assert!(reference
            .chars()
            .all(|c| "ABCDEFGHJKLMNPQRSTUVWXYZ23456789".contains(c)));
        let busy = calendar_ics(
            std::slice::from_ref(&entry),
            CalendarDetail::Busy,
            0,
            "Calendar",
        );
        assert!(busy.contains(&format!("SUMMARY:Busy ({reference})")));
        assert!(!busy.contains("plan"));
        assert!(busy.contains("DTSTART:20260102T030405Z"));
        let full = calendar_ics(&[entry], CalendarDetail::Full, 0, "Calendar");
        assert!(full.contains("SUMMARY:A plan\\; in brief\\, with\\nlines"));
        assert!(full.ends_with("END:VCALENDAR\r\n"));
    }

    #[test]
    fn a_long_line_folds_at_75_octets() {
        let line = "X".repeat(200);
        let folded = fold(&line);
        let parts: Vec<&str> = folded.split("\r\n").collect();
        assert_eq!(parts[0].len(), 75);
        assert!(parts[1..]
            .iter()
            .all(|p| p.starts_with(' ') && p.len() <= 75));
        assert_eq!(folded.replace("\r\n ", ""), line);
    }
}
