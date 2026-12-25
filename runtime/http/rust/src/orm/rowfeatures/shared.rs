//! References and attachments over a dialect's host (D154, D185, #611):
//! the statements, locks and refusals of `orm::rowfeatures`, written once
//! in Postgres's words and parameters and run in the host's. The Postgres
//! host runs them as written; the SQLite host's [`Sql`] writes a parameter
//! `?n`, a cast `CAST(... AS TEXT)`, the clock as RFC 3339 text to the
//! millisecond, a ref block found through `json_each`, and no row or
//! advisory lock, since a SQLite transaction holds the database's one
//! write lock from its `BEGIN IMMEDIATE`, as the TypeScript runtime's
//! `rowfeatures.ts` and the Go runtime's `rowrefs` do.

use std::collections::{BTreeMap, BTreeSet, HashSet};
use std::future::Future;
use std::time::{Duration, SystemTime};

use serde_json::{json, Value};

use super::media_sniff::{
    has_svg_active_content, is_sniffed_media_type_compatible, read_image_dimensions,
    sniff_media_type, DEFAULT_MAX_IMAGE_PIXELS, SNIFF_HEADER_BYTES,
};
use super::*;
use crate::bucket::{content_name, Body, Bucket, ContentBucket, PutOptions, SignedUrlOptions};
use crate::orm::{epoch_millis, rfc3339_millis, AccessCaller, Definition, Error, Values};
use crate::providers::{
    reads_media_type, FileInput, FileProcessor, InspectOptions, PreviewOptions, SanitizeOptions,
};
use crate::uuid62::{parse_uuid, uuid_to_base62};

const DEFAULT_LIMIT: u32 = 100;
const MAX_LIMIT: u32 = 1000;
/// The most holders `referenced_by` reads of a row before it reads which
/// the reader sees.
const MAX_SCAN: u32 = 10_000;
/// The most keys one read of a repository asks for.
pub(super) const BATCH: usize = 500;
/// How long an upload's URL lives unless `begin` is told, and the longest
/// it may.
const DEFAULT_UPLOAD_SECONDS: u64 = 60 * 60;
const MAX_UPLOAD_SECONDS: u64 = 7 * 24 * 60 * 60;
/// How long after an upload's URL expires its never-completed file is
/// released.
const RELEASE_GRACE_SECONDS: u64 = 60 * 60;
/// Default maximum byte size eligible for synchronous inline sanitization (#933): 10 MiB.
const DEFAULT_INLINE_SANITIZE_MAX_BYTES: u64 = 10 * 1024 * 1024;

/// The words of a statement that differ between Postgres and SQLite: a
/// feature's statements are written once in Postgres's words and
/// parameters, and run in the database's.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Sql {
    sqlite: bool,
}

impl Sql {
    /// Postgres's words.
    pub const POSTGRES: Sql = Sql { sqlite: false };
    /// SQLite's words.
    pub const SQLITE: Sql = Sql { sqlite: true };

    /// `text` with each `$n` a parameter of the dialect: `?n` on SQLite.
    /// A `$` that no digit follows, a JSON path's, is left as it is.
    pub fn statement(self, text: &str) -> String {
        if !self.sqlite {
            return text.to_owned();
        }
        let mut out = String::with_capacity(text.len());
        let mut chars = text.chars().peekable();
        while let Some(c) = chars.next() {
            if c == '$' && chars.peek().is_some_and(char::is_ascii_digit) {
                out.push('?');
            } else {
                out.push(c);
            }
        }
        out
    }

    /// `expr` as text, as a key or an id compares.
    pub fn text(self, expr: &str) -> String {
        if self.sqlite {
            format!("CAST({expr} AS TEXT)")
        } else {
            format!("{expr}::text")
        }
    }

    /// `expr` as an integer, as a count reads.
    pub fn int(self, expr: &str) -> String {
        if self.sqlite {
            format!("CAST({expr} AS INTEGER)")
        } else {
            format!("{expr}::int")
        }
    }

    /// The database's clock: on SQLite the RFC 3339 text to the
    /// millisecond its schema's defaults write, which orders as text.
    pub fn now(self) -> &'static str {
        if self.sqlite {
            "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
        } else {
            "now()"
        }
    }

    /// A share lock of the rows a read reads, none on SQLite.
    pub fn for_share(self) -> &'static str {
        if self.sqlite {
            ""
        } else {
            " FOR SHARE"
        }
    }

    /// Whether a statement may take an advisory lock: on SQLite the
    /// transaction holds the database's write lock already.
    pub fn locks(self) -> bool {
        !self.sqlite
    }
}

/// What the members run their statements through: a dialect's
/// repositories, or the store of a runtime environment, with their client,
/// their session and the readers of each table.
pub trait RowHost {
    /// The words the host's statements are written in.
    fn sql(&self) -> Sql;
    /// Whether the table type `table` keeps its rows by tenant (#923).
    fn tenant_scoped(&self, table: &str) -> bool;
    /// The database's references, when it keeps any.
    fn references(&self) -> Option<&RowReferencesDefinition>;
    /// Runs a statement written in the host's words, and reads each row's
    /// cells in order as JSON: text a string, a number a number, a
    /// Postgres boolean a boolean and SQLite's 1 or 0, NULL null.
    fn query(
        &self,
        sql: &str,
        args: &[Value],
    ) -> impl Future<Output = Result<Vec<Vec<Value>>, Error>>;
    /// Runs a statement that changes rows, and answers how many.
    fn execute(&self, sql: &str, args: &[Value]) -> impl Future<Output = Result<u64, Error>>;
    /// Whether the host's statements run in a transaction.
    fn in_transaction(&self) -> bool;
    /// The keys of `keys` of the table type `table` whose rows are live and
    /// the reader sees, each in its wire form, as `keys` holds them.
    fn visible_keys(
        &self,
        table: &str,
        keys: &[String],
    ) -> impl Future<Output = Result<HashSet<String>, Error>>;
    /// Whether the row of the table type `table` whose key, in its wire
    /// form, is `key` is live and the reader sees it.
    fn sees(&self, table: &str, key: &str) -> impl Future<Output = Result<bool, Error>>;
    /// Refuses a write of the row of the table type `table` whose key, in
    /// its wire form, is `key`, a row the reader sees, when the reader may
    /// not write it, as an update of the row is refused.
    fn require_write(&self, table: &str, key: &str) -> impl Future<Output = Result<(), Error>>;
    /// Told that the ready files of the table type `table` changed.
    fn files_changed(&self, _table: &str) {}
    /// The acting user the writes record.
    fn user(&self) -> Option<&str>;
    /// The subject of the caller the reads keep to, when they keep to one.
    fn subject(&self) -> Option<&str>;
    /// The caller the reads keep to, when they keep to one: whether it is a
    /// member, whose everyone's rows are, and whether it is a share link
    /// with nobody signed in, which changes nothing (#1360).
    fn caller(&self) -> Option<&AccessCaller>;
    /// The active tenant id for `@tenantScoped` sub-tables (#923).
    fn tenant(&self) -> Option<&str> {
        None
    }
    /// Whether `system_bypass` is active on the session (#923).
    fn system_bypass(&self) -> bool {
        false
    }
}

/// The filter of the rows of a table whose key is one of a batch of `keys`,
/// and the most it finds, for each batch.
pub(super) fn key_batches<'k>(
    key: &'k str,
    keys: &'k [String],
) -> impl Iterator<Item = (Values, u32)> + 'k {
    keys.chunks(BATCH).map(move |batch| {
        (
            Values::from_iter([(key.to_owned(), json!({ "in": batch }))]),
            u32::try_from(batch.len()).unwrap_or(u32::MAX),
        )
    })
}

/// The keys of rows a repository found, in their wire form.
pub(super) fn keys_of<'r>(key: &'r str, rows: &'r [Values]) -> impl Iterator<Item = String> + 'r {
    rows.iter().filter_map(move |row| row.get(key).map(text))
}

/// The column of the key of the table type `table`.
pub(super) fn key_field<'d>(definition: &'d Definition, table: &str) -> Result<&'d str, Error> {
    Ok(&definition.table(table)?.key_column().name)
}

/// The definition's table type `table` keeps its rows by tenant.
pub(super) fn scoped_by_tenant(definition: &Definition, table: &str) -> bool {
    definition.table(table).is_ok_and(|t| t.tenant_scoped)
}

/// Wakes the worker of the search queue of `table`, when its files are
/// searched with it.
pub(super) fn wake_files_search(definition: &Definition, table: &str) {
    let queue = definition
        .table(table)
        .ok()
        .and_then(|table| table.searchable.as_ref())
        .filter(|searchable| searchable.files.is_some())
        .and_then(|searchable| searchable.queue.as_deref())
        .filter(|queue| !queue.is_empty());
    if queue.is_some() {
        crate::orm::wake_search_queue(definition, queue);
    }
}

/// A refusal of the declaration's rules: its code names which.
fn refused(code: &str, message: impl Into<String>, details: Value) -> Error {
    refused_status(code, ROW_FEATURE_STATUS, message, details)
}

fn refused_status(code: &str, status: u16, message: impl Into<String>, details: Value) -> Error {
    let details = match details {
        Value::Object(map) => Some(map),
        _ => None,
    };
    Error::refused(code, status, message, details)
}

fn invalid(message: impl Into<String>) -> Error {
    refused("invalid", message, Value::Null)
}

/// Refuses the role of the references the database keeps itself (#1348).
fn app_role(role: &str) -> Result<(), Error> {
    if role == DOCUMENT_ROLE {
        return Err(invalid(format!(
            "the role {DOCUMENT_ROLE} is of the references a row's documents hold, which change with the document"
        )));
    }
    Ok(())
}

/// A row's key as the database holds it: a UUID hyphenated.
pub(super) fn db_key(uuid: bool, key: &str) -> Result<String, Error> {
    if key.is_empty() {
        return Err(invalid(format!(
            "a row's key is a non-empty string, not {key:?}"
        )));
    }
    if !uuid {
        return Ok(key.to_owned());
    }
    parse_uuid(key)
        .map(|u| u.hyphenated().to_string())
        .ok_or_else(|| invalid(format!("{key:?} is no UUID")))
}

/// A row's key in its wire form: a UUID in base62.
fn wire_key(uuid: bool, text: &str) -> String {
    if uuid {
        parse_uuid(text).map_or_else(|| text.to_owned(), uuid_to_base62)
    } else {
        text.to_owned()
    }
}

pub(super) fn base62(text: &str) -> String {
    wire_key(true, text)
}

fn same_subject(a: &str, b: &str) -> bool {
    match (parse_uuid(a), parse_uuid(b)) {
        (Some(x), Some(y)) => x == y,
        _ => a == b,
    }
}

fn limit_of(limit: Option<u32>) -> Result<u32, Error> {
    match limit {
        None => Ok(DEFAULT_LIMIT),
        Some(limit) if (1..=MAX_LIMIT).contains(&limit) => Ok(limit),
        Some(limit) => Err(invalid(format!(
            "a limit is a whole number from 1 to {MAX_LIMIT}, not {limit}"
        ))),
    }
}

fn text(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        Value::Null => String::new(),
        other => other.to_string(),
    }
}

fn optional(value: &Value) -> Option<String> {
    (!value.is_null()).then(|| text(value))
}

fn number(value: &Value) -> u64 {
    match value {
        Value::Number(n) => n.as_u64().unwrap_or(0),
        Value::String(s) => s.parse().unwrap_or(0),
        _ => 0,
    }
}

/// A boolean a row read holds: true on Postgres, 1 on SQLite.
fn truth(value: &Value) -> bool {
    value == &Value::Bool(true) || value.as_i64() == Some(1)
}

/// The host and what the members read through it, in its words.
pub(super) struct Host<H> {
    pub(super) inner: H,
}

impl<H: RowHost> Host<H> {
    fn sql(&self) -> Sql {
        self.inner.sql()
    }

    fn tenant_scoped(&self, table: &str, holder_flag: bool) -> bool {
        holder_flag || self.inner.tenant_scoped(table)
    }

    fn require_tenant(
        &self,
        table: &str,
        holder_flag: bool,
        for_insert: bool,
    ) -> Result<Option<&str>, Error> {
        if !self.tenant_scoped(table, holder_flag) {
            return Ok(None);
        }
        if let Some(tid) = self.inner.tenant() {
            return Ok(Some(tid));
        }
        if !for_insert && self.inner.system_bypass() {
            return Ok(None);
        }
        Err(Error::NoTenant(format!(
            "tenant context is required for {table}"
        )))
    }

    /// Refuses a statement that changes rows for a share link with nobody
    /// signed in (#1360). Every statement of the members passes here, so a
    /// hand-written operation behind `@linkAccess()` changes nothing by one
    /// either.
    fn may_run(&self, sql: &str) -> Result<(), Error> {
        let link = self.inner.caller().is_some_and(AccessCaller::is_link);
        if !link || sql.trim_start().starts_with("SELECT") {
            return Ok(());
        }
        Err(Error::AccessRefused {
            message: "a share link changes no reference and no file; sign in to".to_owned(),
            needs: None,
        })
    }

    async fn rows(&self, sql: &str, args: &[Value]) -> Result<Vec<Vec<Value>>, Error> {
        self.may_run(sql)?;
        self.inner
            .query(&self.inner.sql().statement(sql), args)
            .await
    }

    async fn row(&self, sql: &str, args: &[Value]) -> Result<Option<Vec<Value>>, Error> {
        Ok(self.rows(sql, args).await?.into_iter().next())
    }

    async fn execute(&self, sql: &str, args: &[Value]) -> Result<u64, Error> {
        self.may_run(sql)?;
        self.inner
            .execute(&self.inner.sql().statement(sql), args)
            .await
    }

    /// The transaction a write that locks runs in, or the refusal of a
    /// connection outside one.
    fn transaction(&self, what: &str) -> Result<(), Error> {
        if self.inner.in_transaction() {
            Ok(())
        } else {
            Err(Error::Invalid(format!(
                "{what} takes a lock and writes more than one row (D154), so it runs in a transaction: open the repositories over one"
            )))
        }
    }

    /// Holds `name`'s advisory lock to the end of the transaction on
    /// Postgres; on SQLite the transaction holds the write lock.
    async fn lock(&self, name: &str) -> Result<(), Error> {
        if !self.sql().locks() {
            return Ok(());
        }
        self.execute(
            "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
            &[Value::from(name)],
        )
        .await
        .map(|_| ())
    }

    /// Not found unless the reader sees the row, as a read of a row it
    /// does not see answers.
    async fn must_see(&self, row: &RowRef, uuid: bool) -> Result<(), Error> {
        let key = wire_key(uuid, &db_key(uuid, &row.key)?);
        if self.inner.sees(&row.table, &key).await? {
            return Ok(());
        }
        Err(Error::NotFound(format!(
            "{} {} is not there",
            row.table, row.key
        )))
    }

    /// [`Self::must_see`], and the refusal of an update of the row unless
    /// the reader may write it: a row's references and its files are the
    /// row's own, so a change of them is a write of the row.
    async fn must_write(&self, row: &RowRef, uuid: bool) -> Result<(), Error> {
        self.must_see(row, uuid).await?;
        let key = wire_key(uuid, &db_key(uuid, &row.key)?);
        self.inner.require_write(&row.table, &key).await
    }

    /// The acting user the writes record, hyphenated, or null.
    fn user(&self) -> Value {
        self.inner
            .user()
            .and_then(parse_uuid)
            .map_or(Value::Null, |u| Value::from(u.hyphenated().to_string()))
    }
}

// ---- references ----

/// The reference operations over a host: what `References` of each
/// dialect runs.
pub struct ReferencesIn<'d, H> {
    host: Host<H>,
    definition: &'d RowReferencesDefinition,
}

impl<'d, H: RowHost> ReferencesIn<'d, H> {
    /// The operations over a host whose database keeps `definition`'s
    /// references, or the refusal of one that keeps none.
    pub fn new(inner: H, definition: Option<&'d RowReferencesDefinition>) -> Result<Self, Error> {
        let definition = definition.ok_or_else(|| {
            Error::Invalid("the database keeps no references: no table declares @references or Comments (D154)".into())
        })?;
        Ok(Self {
            host: Host { inner },
            definition,
        })
    }

    /// Whether `row` is there for the reader: one of a table a reference
    /// may point at, live and seen by them.
    pub async fn sees(&self, row: &RowRef) -> Result<bool, Error> {
        let target = self.target(&row.table)?;
        let key = wire_key(target.uuid, &db_key(target.uuid, &row.key)?);
        self.host.inner.sees(&row.table, &key).await
    }

    fn columns(&self) -> String {
        let sql = self.host.sql();
        format!(
            r#"{} AS id, "target_table", "target_key", "role", {} AS added_by, "added_at""#,
            sql.text("id"),
            sql.text("added_by")
        )
    }

    fn holder(&self, table: &str) -> Result<&'d ReferencesHolder, Error> {
        self.definition.holders.get(table).ok_or_else(|| {
            refused(
                "not_a_holder",
                format!("{table} keeps no references: it is no @references table"),
                json!({ "table": table }),
            )
        })
    }

    fn target(&self, table: &str) -> Result<&'d ReferenceTarget, Error> {
        self.definition.targets.get(table).ok_or_else(|| {
            refused(
                "not_a_target",
                format!("{table} is no table a reference may point at"),
                json!({ "table": table }),
            )
        })
    }

    fn reference(&self, from: &RowRef, row: &[Value]) -> Reference {
        let table = text(&row[1]);
        let uuid = self.definition.targets.get(&table).is_some_and(|t| t.uuid);
        Reference {
            id: base62(&text(&row[0])),
            from: from.clone(),
            to: RowRef::new(table, wire_key(uuid, &text(&row[2]))),
            role: text(&row[3]),
            added_by: optional(&row[4]).map(|u| base62(&u)),
            added_at: text(&row[5]),
        }
    }

    async fn target_key(
        &self,
        target: &ReferenceTarget,
        key: &str,
    ) -> Result<Option<String>, Error> {
        let sql = format!(
            "SELECT {} AS key FROM {table} WHERE {key} = $1",
            self.host.sql().text(&target.key),
            key = target.key,
            table = target.table
        );
        Ok(self
            .host
            .row(&sql, &[Value::from(key)])
            .await?
            .map(|row| text(&row[0])))
    }

    fn wire(&self, row: &RowRef, uuid: bool) -> RowRef {
        RowRef::new(row.table.clone(), wire_key(uuid, &row.key))
    }

    /// Makes `from` point at `to` with `role`, once per target and role.
    pub async fn add(&self, from: &RowRef, to: &RowRef, role: &str) -> Result<Reference, Error> {
        let holder = self.holder(&from.table)?;
        let target = self.target(&to.table)?;
        if let Some(tables) = &holder.tables {
            if !tables.contains(&to.table) {
                return Err(refused(
                    "table_not_allowed",
                    format!(
                        "{} points only at {}, and not at {}",
                        from.table,
                        tables.join(", "),
                        to.table
                    ),
                    json!({ "table": to.table, "allowed": tables }),
                ));
            }
        }
        if role.chars().count() > 128 {
            return Err(invalid(
                "a reference's role is a string of at most 128 characters",
            ));
        }
        app_role(role)?;
        let from_key = db_key(holder.uuid, &from.key)?;
        let to_key = db_key(target.uuid, &to.key)?;
        self.host.transaction("references().add")?;
        let h = &self.host;
        let columns = self.columns();
        h.must_write(from, holder.uuid).await?;
        h.must_see(to, target.uuid).await?;
        h.lock(&format!("references:{}:{from_key}", holder.table))
            .await?;
        let Some(key_text) = self.target_key(target, &to_key).await? else {
            return Err(Error::NotFound(format!(
                "{} {} is not there",
                to.table, to.key
            )));
        };
        let tenant_id = h.require_tenant(&from.table, holder.tenant_scoped, true)?;
        let mut held_args = vec![
            Value::from(from_key.clone()),
            Value::from(to.table.clone()),
            Value::from(key_text.clone()),
            Value::from(role),
        ];
        let held_tenant = if let Some(tid) = tenant_id {
            held_args.push(Value::from(tid));
            r#" AND "tenant_id" = $5"#
        } else {
            ""
        };
        let held = h
            .row(
                &format!(
                    r#"SELECT {columns} FROM {} WHERE {} = $1 AND "target_table" = $2 AND "target_key" = $3 AND "role" = $4{held_tenant}"#,
                    holder.table, holder.row
                ),
                &held_args,
            )
            .await?;
        if let Some(held) = held {
            return Ok(self.reference(&self.wire(from, holder.uuid), &held));
        }
        let mut count_args = vec![Value::from(from_key.clone())];
        let count_tenant = if let Some(tid) = tenant_id {
            count_args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let count = h
            .row(
                &format!(
                    r#"SELECT {} AS n FROM {} WHERE {} = $1 AND "role" <> '{DOCUMENT_ROLE}'{count_tenant}"#,
                    h.sql().int("count(*)"),
                    holder.table,
                    holder.row
                ),
                &count_args,
            )
            .await?
            .map_or(0, |row| number(&row[0]));
        if count >= holder.max_per_row {
            return Err(refused(
                "too_many",
                format!(
                    "{} {} holds {count} references, the most it may",
                    from.table, from.key
                ),
                json!({ "max": holder.max_per_row }),
            ));
        }
        let inserted = if let Some(tid) = tenant_id {
            h.row(
                &format!(
                    r#"INSERT INTO {} ("tenant_id", {}, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5, $6) RETURNING {columns}"#,
                    holder.table, holder.row
                ),
                &[
                    Value::from(tid),
                    Value::from(from_key),
                    Value::from(to.table.clone()),
                    Value::from(key_text),
                    Value::from(role),
                    h.user(),
                ],
            )
            .await?
        } else {
            h.row(
                &format!(
                    r#"INSERT INTO {} ({}, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5) RETURNING {columns}"#,
                    holder.table, holder.row
                ),
                &[
                    Value::from(from_key),
                    Value::from(to.table.clone()),
                    Value::from(key_text),
                    Value::from(role),
                    h.user(),
                ],
            )
            .await?
        }
        .ok_or_else(|| Error::Database("the reference's insert returned no row".into()))?;
        Ok(self.reference(&self.wire(from, holder.uuid), &inserted))
    }

    /// Stops `from` pointing at `to`: how many references went.
    pub async fn remove(
        &self,
        from: &RowRef,
        to: &RowRef,
        role: Option<&str>,
    ) -> Result<u64, Error> {
        let holder = self.holder(&from.table)?;
        let target = self.target(&to.table)?;
        let from_key = db_key(holder.uuid, &from.key)?;
        let to_key = db_key(target.uuid, &to.key)?;
        self.host.must_write(from, holder.uuid).await?;
        let tenant_id = self
            .host
            .require_tenant(&from.table, holder.tenant_scoped, false)?;
        let mut args = vec![
            Value::from(from_key),
            Value::from(to.table.clone()),
            Value::from(to_key),
        ];
        let mut role_condition = format!(r#" AND "role" <> '{DOCUMENT_ROLE}'"#);
        if let Some(role) = role {
            app_role(role)?;
            args.push(Value::from(role));
            role_condition = format!(r#" AND "role" = ${}"#, args.len());
        }
        let mut tenant_condition = String::new();
        if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            tenant_condition = format!(r#" AND "tenant_id" = ${}"#, args.len());
        }
        self.host
            .execute(
                &format!(
                    r#"DELETE FROM {} WHERE {} = $1 AND "target_table" = $2 AND "target_key" = {}{role_condition}{tenant_condition}"#,
                    holder.table,
                    holder.row,
                    self.host.sql().text("$3")
                ),
                &args,
            )
            .await
    }

    /// The references `row` holds, oldest first, each to a row the reader
    /// sees.
    pub async fn of(&self, row: &RowRef) -> Result<Vec<Reference>, Error> {
        let holder = self.holder(&row.table)?;
        let from_key = db_key(holder.uuid, &row.key)?;
        self.host.must_see(row, holder.uuid).await?;
        let tenant_id = self
            .host
            .require_tenant(&row.table, holder.tenant_scoped, false)?;
        let from = self.wire(row, holder.uuid);
        let mut args = vec![Value::from(from_key)];
        let tenant_cond = if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let rows = self
            .host
            .rows(
                &format!(
                    r#"SELECT {} FROM {} WHERE {} = $1{tenant_cond} ORDER BY "added_at", id"#,
                    self.columns(),
                    holder.table,
                    holder.row
                ),
                &args,
            )
            .await?;
        let references: Vec<Reference> = rows.iter().map(|r| self.reference(&from, r)).collect();
        let mut by_table: BTreeMap<&str, Vec<String>> = BTreeMap::new();
        for r in &references {
            by_table
                .entry(&r.to.table)
                .or_default()
                .push(r.to.key.clone());
        }
        let mut seen: BTreeMap<String, HashSet<String>> = BTreeMap::new();
        for (table, keys) in by_table {
            let keep = if self.definition.targets.contains_key(table) {
                self.host.inner.visible_keys(table, &keys).await?
            } else {
                HashSet::new()
            };
            seen.insert(table.to_owned(), keep);
        }
        Ok(references
            .into_iter()
            .filter(|r| {
                seen.get(&r.to.table)
                    .is_some_and(|keys| keys.contains(&r.to.key))
            })
            .collect())
    }

    /// The rows that point at `row`, each one the reader sees, most recent
    /// first.
    pub async fn referenced_by(
        &self,
        row: &RowRef,
        limit: Option<u32>,
    ) -> Result<Backlinks, Error> {
        let limit = limit_of(limit)? as usize;
        let target = self.target(&row.table)?;
        let key = db_key(target.uuid, &row.key)?;
        let h = &self.host;
        let sql = h.sql();
        h.must_see(row, target.uuid).await?;
        let Some(key_text) = self.target_key(target, &key).await? else {
            return Err(Error::NotFound(format!(
                "{} {} is not there",
                row.table, row.key
            )));
        };
        struct Found {
            table: String,
            key: String,
            via: BacklinkVia,
            role: Option<String>,
            message: Option<i64>,
            at: i64,
        }
        let mut found = Vec::new();
        for (table, holder) in &self.definition.holders {
            if holder
                .tables
                .as_ref()
                .is_some_and(|t| !t.contains(&row.table))
            {
                continue;
            }
            let tenant_id = h.require_tenant(table, holder.tenant_scoped, false)?;
            let mut args = vec![
                Value::from(row.table.clone()),
                Value::from(key_text.clone()),
            ];
            let tenant_cond = if let Some(tid) = tenant_id {
                args.push(Value::from(tid));
                r#" AND "tenant_id" = $3"#
            } else {
                ""
            };
            let rows = h
                .rows(
                    &format!(
                        r#"SELECT {} AS holder, "role", "added_at" FROM {} WHERE "target_table" = $1 AND "target_key" = $2{tenant_cond} ORDER BY "added_at" DESC LIMIT {MAX_SCAN}"#,
                        sql.text(&holder.row),
                        holder.table
                    ),
                    &args,
                )
                .await?;
            for r in rows {
                found.push(Found {
                    table: table.clone(),
                    key: wire_key(holder.uuid, &text(&r[0])),
                    via: BacklinkVia::Reference,
                    role: Some(text(&r[1])),
                    message: None,
                    at: epoch_millis(&text(&r[2])).unwrap_or(0),
                });
            }
        }
        let ids = if target.uuid {
            vec![base62(&key_text), key_text.clone()]
        } else {
            vec![key_text.clone()]
        };
        for (table, source) in &self.definition.comments {
            // A ref block of a message names the row: on Postgres a block
            // the blocks contain, on SQLite one json_each finds.
            let (condition, probes): (String, Vec<Value>) = if sql.sqlite {
                let ids_in = (0..ids.len())
                    .map(|i| format!("${}", i + 2))
                    .collect::<Vec<_>>()
                    .join(", ");
                let mut probes = vec![Value::from(row.table.clone())];
                probes.extend(ids.iter().map(|id| Value::from(id.clone())));
                (
                    format!(
                        "EXISTS (SELECT 1 FROM json_each({}) AS block WHERE json_extract(block.value, '$.kind') = 'ref' AND json_extract(block.value, '$.schema') = $1 AND json_extract(block.value, '$.id') IN ({ids_in}))",
                        source.blocks
                    ),
                    probes,
                )
            } else {
                let probes: Vec<Value> = ids
                    .iter()
                    .map(|id| json!([{ "kind": "ref", "schema": row.table, "id": id }]))
                    .collect();
                let conditions = (1..=probes.len())
                    .map(|i| format!("{} @> ${i}::jsonb", source.blocks))
                    .collect::<Vec<_>>()
                    .join(" OR ");
                (format!("({conditions})"), probes)
            };
            let rows = h
                .rows(
                    &format!(
                        "SELECT {} AS holder, {} AS message FROM {} WHERE {condition} AND {} IN ('posted', 'interrupted') ORDER BY {} DESC LIMIT {MAX_SCAN}",
                        sql.text(&source.row),
                        source.id,
                        source.table,
                        source.state,
                        source.id
                    ),
                    &probes,
                )
                .await?;
            for r in rows {
                let message = match &r[1] {
                    Value::Number(n) => n.as_i64().unwrap_or(0),
                    other => text(other).parse().unwrap_or(0),
                };
                found.push(Found {
                    table: table.clone(),
                    key: wire_key(source.uuid, &text(&r[0])),
                    via: BacklinkVia::Comment,
                    role: None,
                    message: Some(message),
                    at: message,
                });
            }
        }
        // Which of them the reader sees, through each holder's repository.
        let mut by_table: BTreeMap<String, BTreeSet<String>> = BTreeMap::new();
        for f in &found {
            by_table
                .entry(f.table.clone())
                .or_default()
                .insert(f.key.clone());
        }
        let mut seen: BTreeMap<String, HashSet<String>> = BTreeMap::new();
        let (mut holders, mut visible) = (0u64, 0u64);
        for (table, keys) in by_table {
            let keys: Vec<String> = keys.into_iter().collect();
            let keep = h.inner.visible_keys(&table, &keys).await?;
            holders += keys.len() as u64;
            visible += keys.iter().filter(|k| keep.contains(*k)).count() as u64;
            seen.insert(table, keep);
        }
        found.sort_by_key(|a| std::cmp::Reverse(a.at));
        let mut items = Vec::new();
        for f in found {
            if items.len() >= limit {
                break;
            }
            if !seen.get(&f.table).is_some_and(|keys| keys.contains(&f.key)) {
                continue;
            }
            items.push(Backlink {
                table: f.table,
                key: f.key,
                via: f.via,
                role: f.role,
                message: f.message,
            });
        }
        if let (Some(subject), Some(owner), Some(restricted)) =
            (h.inner.subject(), &target.owner, &target.restricted)
        {
            if holders > visible {
                // Where everyone is the id of every member, a row that holds
                // it is shared with everyone for a member, and is restricted
                // for a guest (#1360).
                let mut hides = format!("{restricted} IS NOT NULL");
                if target.members && h.inner.caller().is_some_and(AccessCaller::has_members) {
                    let everyone = crate::share::MEMBERS_PRINCIPAL;
                    hides = if sql.sqlite {
                        format!("({hides} AND NOT EXISTS (SELECT 1 FROM json_each({restricted}) WHERE json_each.value = '{everyone}'))")
                    } else {
                        format!("({hides} AND NOT {restricted} && ARRAY['{everyone}']::uuid[])")
                    };
                }
                let own = h
                    .row(
                        &format!(
                            "SELECT {} AS owner, {hides} AS restricted FROM {} WHERE {} = $1",
                            sql.text(owner),
                            target.table,
                            target.key
                        ),
                        &[Value::from(key)],
                    )
                    .await?;
                if let Some(own) = own {
                    if truth(&own[1]) && same_subject(&text(&own[0]), subject) {
                        return Ok(Backlinks {
                            items,
                            hidden: Some(holders - visible),
                        });
                    }
                }
            }
        }
        Ok(Backlinks {
            items,
            hidden: None,
        })
    }
}

// ---- attachments ----

const ATTACHMENT_COLUMNS: [&str; 17] = [
    "id",
    "row_key",
    r#""name""#,
    r#""media_type""#,
    r#""size""#,
    r#""content_hash""#,
    r#""object_key""#,
    r#""caption""#,
    r#""state""#,
    r#""uploaded_by""#,
    r#""uploaded_at""#,
    r#""expires_at""#,
    r#""filed_from""#,
    r#""extraction""#,
    r#""extracted_text""#,
    r#""preview""#,
    r#""preview_object""#,
];

const ATTACHMENT_MEDIA_COLUMNS: [&str; 6] = [
    r#""sniffed_media_type""#,
    r#""width""#,
    r#""height""#,
    r#""blurhash""#,
    r#""sanitized""#,
    r#""derivatives""#,
];

/// The columns a file's read reads, in order: its id, its row's key, its
/// size and its uploader as text, plus the 6 media columns when enabled.
fn attachment_columns(sql: Sql, holder: &AttachmentsHolder) -> String {
    let mut cols: Vec<&str> = ATTACHMENT_COLUMNS.to_vec();
    if holder.media_columns {
        cols.extend_from_slice(&ATTACHMENT_MEDIA_COLUMNS);
    }
    cols.iter()
        .map(|c| match *c {
            "id" => format!("{} AS id", sql.text("id")),
            "row_key" => format!("{} AS row_key", sql.text(&holder.row)),
            r#""size""# => format!("{} AS size", sql.text(c)),
            r#""uploaded_by""# => format!("{} AS uploaded_by", sql.text(c)),
            r#""width""# => format!("{} AS width", sql.text(c)),
            r#""height""# => format!("{} AS height", sql.text(c)),
            _ => (*c).to_owned(),
        })
        .collect::<Vec<_>>()
        .join(", ")
}

fn media_type_allowed(allowed: Option<&Vec<String>>, media_type: &str) -> bool {
    let Some(allowed) = allowed.filter(|a| !a.is_empty()) else {
        return true;
    };
    let family = media_type.split('/').next().unwrap_or("");
    allowed.iter().any(|one| {
        one == media_type || one == "*/*" || one.strip_suffix("/*").is_some_and(|f| f == family)
    })
}

fn check_name(name: &str) -> Result<(), Error> {
    let length = name.chars().count();
    if !(1..=255).contains(&length)
        || name
            .chars()
            .any(|c| c == '/' || c == '\\' || c.is_control())
        || name.trim().is_empty()
    {
        return Err(invalid(format!(
            "a file's name is 1 to 255 characters with no /, \\ or control character, not {name:?}"
        )));
    }
    Ok(())
}

fn media_type_ok(media_type: &str) -> bool {
    let part = |s: &str| {
        let b = s.as_bytes();
        !b.is_empty()
            && b.len() <= 127
            && (b[0].is_ascii_lowercase() || b[0].is_ascii_digit())
            && b.iter()
                .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || b"!#$&^_.+-".contains(c))
    };
    media_type
        .split_once('/')
        .is_some_and(|(a, b)| part(a) && part(b))
}

/// What `begin` takes: the row the file goes to, its name, media type,
/// size and SHA-256, and its caption.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct BeginFile {
    pub to: RowRef,
    pub name: String,
    pub media_type: String,
    pub size: u64,
    pub sha256: String,
    pub caption: Option<String>,
}

/// What `file` takes: the file, the row it goes to, whether it moves, and
/// the role of the reference its row makes (`filed` unless set).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FileOnto {
    pub file: FileRef,
    pub to: RowRef,
    pub r#move: bool,
    pub role: Option<String>,
}

fn hyphenated(id: &str) -> String {
    parse_uuid(id)
        .map(|u| u.hyphenated().to_string())
        .unwrap_or_default()
}

/// The attachment operations over a host: what `Attachments` of each
/// dialect runs.
pub struct AttachmentsIn<'d, H> {
    host: Host<H>,
    definition: &'d AttachmentsDefinition,
}

/// The validated inputs and locks of an upload's `begin`, ready to insert
/// either an immediately ready row (on a content-addressed dedup hit) or a
/// pending row.
pub(super) struct PreparedBegin<'d> {
    pub(super) holder: &'d AttachmentsHolder,
    pub(super) row_key: String,
    pub(super) object_key: String,
    pub(super) seconds: u64,
    pub(super) expires_at: SystemTime,
}

impl<'d, H: RowHost> AttachmentsIn<'d, H> {
    /// The members over a host whose database keeps files.
    pub fn new(inner: H, definition: Option<&'d AttachmentsDefinition>) -> Result<Self, Error> {
        let definition = definition.ok_or_else(|| {
            Error::Invalid(
                "the database holds no files: no table declares @attachments (D154)".into(),
            )
        })?;
        Ok(Self {
            host: Host { inner },
            definition,
        })
    }

    fn holder(&self, table: &str) -> Result<&'d AttachmentsHolder, Error> {
        self.definition.holders.get(table).ok_or_else(|| {
            refused(
                "not_a_holder",
                format!("{table} holds no files: it is no @attachments table"),
                json!({ "table": table }),
            )
        })
    }

    fn columns(&self, holder: &AttachmentsHolder) -> String {
        attachment_columns(self.host.sql(), holder)
    }

    pub(super) fn holder_for(&self, table: &str) -> Option<&'d AttachmentsHolder> {
        self.definition.holders.get(table)
    }

    /// The objects kept for a file's: its own, its preview and what a
    /// processor derives of it.
    pub fn objects_of(&self, object_key: &str) -> Vec<String> {
        let mut keys = BTreeSet::new();
        keys.insert(object_key.to_owned());
        keys.insert(preview_object_of(object_key));
        for holder in self.definition.holders.values() {
            if let Some(derivs) = &holder.derivatives {
                for thumb in &derivs.thumbnails {
                    keys.insert(derivative_object_of(object_key, &thumb.name, &thumb.format));
                }
            }
        }
        keys.into_iter().collect()
    }

    fn attachment(table: &str, holder: &AttachmentsHolder, row: &[Value]) -> Attachment {
        let state = match text(&row[8]).as_str() {
            "ready" => FileState::Ready,
            "processing" => FileState::Processing,
            "failed" => FileState::Failed,
            _ => FileState::Pending,
        };
        let (sniffed_media_type, width, height, blurhash, sanitized, derivatives) =
            if holder.media_columns && row.len() >= 23 {
                let sniffed = optional(&row[17]);
                let width = (!row[18].is_null()).then(|| number(&row[18]));
                let height = (!row[19].is_null()).then(|| number(&row[19]));
                let blurhash = optional(&row[20]);
                let sanitized = (!row[21].is_null()).then(|| truth(&row[21]));
                let derivatives = parse_derivatives(&row[22]);
                (sniffed, width, height, blurhash, sanitized, derivatives)
            } else {
                (None, None, None, None, None, None)
            };
        Attachment {
            id: base62(&text(&row[0])),
            table: table.to_owned(),
            key: wire_key(holder.uuid, &text(&row[1])),
            name: text(&row[2]),
            media_type: text(&row[3]),
            size: number(&row[4]),
            content_hash: text(&row[5]),
            object_key: text(&row[6]),
            caption: optional(&row[7]),
            state,
            uploaded_by: optional(&row[9]).map(|u| base62(&u)),
            uploaded_at: text(&row[10]),
            expires_at: optional(&row[11]),
            filed_from: optional(&row[12]),
            extraction: ProcessingState::of(&text(&row[13])),
            extracted_text: optional(&row[14]),
            preview: ProcessingState::of(&text(&row[15])),
            preview_object: optional(&row[16]),
            sniffed_media_type,
            width,
            height,
            blurhash,
            sanitized,
            derivatives,
        }
    }

    /// The file, read as the system, once the reader sees its row; not
    /// found for either.
    async fn read(
        &self,
        file: &FileRef,
        lock_row: &str,
    ) -> Result<(&'d AttachmentsHolder, Attachment), Error> {
        let holder = self.holder(&file.table)?;
        let tenant_id = self
            .host
            .require_tenant(&file.table, holder.tenant_scoped, false)?;
        let none = || Error::NotFound(format!("{} holds no file {}", file.table, file.id));
        let Some(id) = parse_uuid(&file.id) else {
            return Err(none());
        };
        let mut args = vec![Value::from(id.hyphenated().to_string())];
        let tenant_cond = if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let row = self
            .host
            .row(
                &format!(
                    "SELECT {} FROM {} WHERE id = $1{tenant_cond}{lock_row}",
                    self.columns(holder),
                    holder.table
                ),
                &args,
            )
            .await?
            .ok_or_else(none)?;
        let found = Self::attachment(&file.table, holder, &row);
        if !self
            .host
            .inner
            .visible_keys(&file.table, std::slice::from_ref(&found.key))
            .await?
            .contains(&found.key)
        {
            return Err(none());
        }
        Ok((holder, found))
    }

    /// [`Self::read`] for a change of the file, which needs its reader to
    /// be able to write its row.
    async fn read_to_write(
        &self,
        file: &FileRef,
        lock_row: &str,
    ) -> Result<(&'d AttachmentsHolder, Attachment), Error> {
        let (holder, found) = self.read(file, lock_row).await?;
        self.host
            .inner
            .require_write(&file.table, &found.key)
            .await?;
        Ok((holder, found))
    }

    /// Holds one more file of `size` to the row's bounds, under the row's
    /// lock: the declaration's media types and bounds.
    async fn admit(
        &self,
        holder: &AttachmentsHolder,
        row: &RowRef,
        media_type: &str,
        size: u64,
    ) -> Result<(), Error> {
        if !media_type_allowed(holder.media_types.as_ref(), media_type) {
            let allowed = holder.media_types.clone().unwrap_or_default();
            return Err(refused(
                "media_type",
                format!(
                    "{} holds files of {}, and not {media_type}",
                    row.table,
                    allowed.join(", ")
                ),
                json!({ "mediaType": media_type, "allowed": allowed }),
            ));
        }
        if size > holder.max_file_bytes {
            return Err(refused(
                "too_large",
                format!(
                    "a file of {} is at most {} bytes, and this one is {size}",
                    row.table, holder.max_file_bytes
                ),
                json!({ "size": size, "max": holder.max_file_bytes }),
            ));
        }
        let key = db_key(holder.uuid, &row.key)?;
        self.host
            .lock(&format!("attachments:{}:{key}", holder.table))
            .await?;
        let sql = self.host.sql();
        let tenant_id = self
            .host
            .require_tenant(&row.table, holder.tenant_scoped, false)?;
        let mut held_args = vec![Value::from(key)];
        let held_tenant = if let Some(tid) = tenant_id {
            held_args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let held = self
            .host
            .row(
                &format!(
                    r#"SELECT {} AS files, {} AS bytes FROM {} WHERE {} = $1{held_tenant} AND ("state" IN ('ready', 'processing') OR "expires_at" > {})"#,
                    sql.int("count(*)"),
                    sql.text(r#"COALESCE(sum("size"), 0)"#),
                    holder.table,
                    holder.row,
                    sql.now()
                ),
                &held_args,
            )
            .await?
            .unwrap_or_default();
        let files = held.first().map_or(0, number);
        let bytes = held.get(1).map_or(0, number);
        if files + 1 > holder.max_files {
            return Err(refused(
                "row_full",
                format!(
                    "{} {} holds {files} files, the most a row may",
                    row.table, row.key
                ),
                json!({ "files": files, "max": holder.max_files }),
            ));
        }
        if bytes + size > holder.max_row_bytes {
            return Err(refused(
                "row_full",
                format!(
                    "{} {}'s files hold {bytes} bytes, and {size} more would pass its {}",
                    row.table, row.key, holder.max_row_bytes
                ),
                json!({ "bytes": bytes, "size": size, "max": holder.max_row_bytes }),
            ));
        }
        Ok(())
    }

    /// Validates `begin`, checks visibility and bounds, and takes the locks
    /// before checking the bucket or inserting the row.
    pub(super) async fn prepare_begin(
        &self,
        input: &BeginFile,
        content_addressed: bool,
        expires_in: Option<Duration>,
    ) -> Result<PreparedBegin<'d>, Error> {
        let to = &input.to;
        let holder = self.holder(&to.table)?;
        check_name(&input.name)?;
        if !media_type_ok(&input.media_type) {
            return Err(invalid(format!(
                "a file's media type is type/subtype in lower case with no parameters, not {:?}",
                input.media_type
            )));
        }
        if input.sha256.len() != 64
            || !input
                .sha256
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
        {
            return Err(invalid(
                "a file's sha256 is the SHA-256 of its bytes, 64 lowercase hex digits",
            ));
        }
        let seconds = expires_in.map_or(DEFAULT_UPLOAD_SECONDS, |d| d.as_secs());
        if !(1..=MAX_UPLOAD_SECONDS).contains(&seconds) {
            return Err(invalid(format!(
                "an upload's URL lives 1 to {MAX_UPLOAD_SECONDS} seconds, not {seconds}"
            )));
        }
        self.host.transaction("attachments().begin")?;
        let object_key = if content_addressed {
            content_name(&input.sha256).map_err(|err| invalid(err.to_string()))?
        } else {
            format!("attachments/{}", uuid::Uuid::new_v4())
        };
        let now = SystemTime::now();
        let expires_at = now + Duration::from_secs(seconds);
        let row_key = db_key(holder.uuid, &to.key)?;
        self.host.must_write(to, holder.uuid).await?;
        self.admit(holder, to, &input.media_type, input.size)
            .await?;
        if content_addressed {
            self.host
                .lock(&format!("attachment-object:{object_key}"))
                .await?;
        }
        Ok(PreparedBegin {
            holder,
            row_key,
            object_key,
            seconds,
            expires_at,
        })
    }

    /// Inserts an immediately ready file row when a content-addressed bucket
    /// already holds the bytes of `input.sha256` with matching size.
    pub(super) async fn insert_ready(
        &self,
        input: &BeginFile,
        prepared: &PreparedBegin<'d>,
    ) -> Result<Attachment, Error> {
        let holder = prepared.holder;
        let tenant_id = self
            .host
            .require_tenant(&input.to.table, holder.tenant_scoped, true)?;
        let row = if let Some(tid) = tenant_id {
            self.host
                .row(
                    &format!(
                        r#"INSERT INTO {} ("tenant_id", {}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at", "extraction")
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'ready', $9, NULL, 'pending') RETURNING {}"#,
                        holder.table,
                        holder.row,
                        self.columns(holder)
                    ),
                    &[
                        Value::from(tid),
                        Value::from(prepared.row_key.clone()),
                        Value::from(input.name.clone()),
                        Value::from(input.media_type.clone()),
                        Value::from(input.size.to_string()),
                        Value::from(input.sha256.clone()),
                        Value::from(prepared.object_key.clone()),
                        input.caption.clone().map_or(Value::Null, Value::from),
                        self.host.user(),
                    ],
                )
                .await?
        } else {
            self.host
                .row(
                    &format!(
                        r#"INSERT INTO {} ({}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at", "extraction")
             VALUES ($1, $2, $3, $4, $5, $6, $7, 'ready', $8, NULL, 'pending') RETURNING {}"#,
                        holder.table,
                        holder.row,
                        self.columns(holder)
                    ),
                    &[
                        Value::from(prepared.row_key.clone()),
                        Value::from(input.name.clone()),
                        Value::from(input.media_type.clone()),
                        Value::from(input.size.to_string()),
                        Value::from(input.sha256.clone()),
                        Value::from(prepared.object_key.clone()),
                        input.caption.clone().map_or(Value::Null, Value::from),
                        self.host.user(),
                    ],
                )
                .await?
        }
        .ok_or_else(|| Error::Database("the file's insert returned no row".into()))?;
        Ok(Self::attachment(&input.to.table, holder, &row))
    }

    /// Inserts a pending file row and its expiry release entry.
    pub(super) async fn insert_pending(
        &self,
        input: &BeginFile,
        prepared: &PreparedBegin<'d>,
    ) -> Result<Attachment, Error> {
        let holder = prepared.holder;
        let tenant_id = self
            .host
            .require_tenant(&input.to.table, holder.tenant_scoped, true)?;
        let row = if let Some(tid) = tenant_id {
            self.host
                .row(
                    &format!(
                        r#"INSERT INTO {} ("tenant_id", {}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at")
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, $10) RETURNING {}"#,
                        holder.table,
                        holder.row,
                        self.columns(holder)
                    ),
                    &[
                        Value::from(tid),
                        Value::from(prepared.row_key.clone()),
                        Value::from(input.name.clone()),
                        Value::from(input.media_type.clone()),
                        Value::from(input.size.to_string()),
                        Value::from(input.sha256.clone()),
                        Value::from(prepared.object_key.clone()),
                        input.caption.clone().map_or(Value::Null, Value::from),
                        self.host.user(),
                        Value::from(rfc3339_millis(prepared.expires_at)),
                    ],
                )
                .await?
        } else {
            self.host
                .row(
                    &format!(
                        r#"INSERT INTO {} ({}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at")
             VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9) RETURNING {}"#,
                        holder.table,
                        holder.row,
                        self.columns(holder)
                    ),
                    &[
                        Value::from(prepared.row_key.clone()),
                        Value::from(input.name.clone()),
                        Value::from(input.media_type.clone()),
                        Value::from(input.size.to_string()),
                        Value::from(input.sha256.clone()),
                        Value::from(prepared.object_key.clone()),
                        input.caption.clone().map_or(Value::Null, Value::from),
                        self.host.user(),
                        Value::from(rfc3339_millis(prepared.expires_at)),
                    ],
                )
                .await?
        }
        .ok_or_else(|| Error::Database("the file's insert returned no row".into()))?;
        // An upload never completed is released once its URL has expired, in
        // the tenant of its file where the queue's messages are a tenant's.
        let mut args = vec![
            Value::from(prepared.object_key.clone()),
            Value::from(input.sha256.clone()),
            Value::from(rfc3339_millis(
                prepared.expires_at + Duration::from_secs(RELEASE_GRACE_SECONDS),
            )),
        ];
        let (column, value) = if holder.released_tenant_scoped {
            args.extend(
                self.host
                    .require_tenant(&input.to.table, true, true)?
                    .map(Value::from),
            );
            (r#", "tenant_id""#, ", $4")
        } else {
            ("", "")
        };
        self.host
            .execute(
                &format!(
                    r#"INSERT INTO {} ("object_key", "content_hash", "reason", "due_at"{column}) VALUES ($1, $2, 'expired', $3{value})"#,
                    holder.released
                ),
                &args,
            )
            .await?;
        Ok(Self::attachment(&input.to.table, holder, &row))
    }

    #[cfg(feature = "postgres")]
    pub(super) async fn begin(
        &self,
        input: &BeginFile,
        bucket: AttachmentBucketRef<'_>,
        expires_in: Option<Duration>,
    ) -> Result<(Attachment, Option<Upload>), Error> {
        let prepared = self
            .prepare_begin(input, bucket.content().is_some(), expires_in)
            .await?;
        if let Some(content) = bucket.content() {
            let needs_media = holder_needs_media(prepared.holder);
            if !needs_media
                && content_held(content, &input.sha256, &prepared.object_key, input.size).await?
            {
                let attachment = self.insert_ready(input, &prepared).await?;
                return Ok((attachment, None));
            }
        }
        let attachment = self.insert_pending(input, &prepared).await?;
        let url = sign_upload(bucket.raw(), &attachment, prepared.seconds).await?;
        Ok((
            attachment,
            Some(upload(url, &input.media_type, prepared.expires_at)),
        ))
    }

    /// The file `complete` checks, once it is an upload under way whose
    /// URL has not expired.
    pub(super) async fn pending_upload(
        &self,
        file: &FileRef,
    ) -> Result<(&'d AttachmentsHolder, Attachment), Error> {
        let (holder, found) = self.read_to_write(file, "").await?;
        if found.state != FileState::Pending {
            return Err(refused(
                "not_pending",
                format!("file {} is ready, not an upload under way", file.id),
                json!({ "state": "ready" }),
            ));
        }
        let expires = found.expires_at.as_deref().and_then(epoch_millis);
        let now = epoch_millis(&rfc3339_millis(SystemTime::now())).unwrap_or(0);
        if expires.is_none_or(|at| at <= now) {
            return Err(refused(
                "expired",
                format!(
                    "the upload of file {} expired at {}",
                    file.id,
                    found.expires_at.clone().unwrap_or_default()
                ),
                Value::Null,
            ));
        }
        Ok((holder, found))
    }

    /// Counts rows across all holders still referencing `object_key`.
    pub(super) async fn object_refs(&self, object_key: &str) -> Result<u64, Error> {
        let sql = self.host.sql();
        let mut held = 0u64;
        for holder in self.definition.holders.values() {
            held += self
                .host
                .row(
                    &format!(
                        r#"SELECT {} AS n FROM {} WHERE "object_key" = $1"#,
                        sql.int("count(*)"),
                        holder.table
                    ),
                    &[Value::from(object_key)],
                )
                .await?
                .map_or(0, |row| number(&row[0]));
        }
        Ok(held)
    }

    /// The file's id and, for a tenant-scoped holder, the active tenant,
    /// with the `WHERE` filter on them both placed after `skip` leading
    /// arguments (#923).
    fn file_row_filter(
        &self,
        file: &FileRef,
        holder: &AttachmentsHolder,
        found: &Attachment,
        skip: usize,
    ) -> Result<(Vec<Value>, String), Error> {
        let tenant_id = self
            .host
            .require_tenant(&file.table, holder.tenant_scoped, false)?;
        let mut args = vec![Value::from(hyphenated(&found.id))];
        let mut cond = format!(r#"id = ${} AND "state" = 'pending'"#, skip + 1);
        if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            cond.push_str(&format!(r#" AND "tenant_id" = ${}"#, skip + 2));
        }
        Ok((args, cond))
    }

    /// Deletes a pending attachment row before refusing a failed completion.
    pub(super) async fn delete_pending_row(
        &self,
        file: &FileRef,
        holder: &AttachmentsHolder,
        found: &Attachment,
    ) -> Result<(), Error> {
        let (args, cond) = self.file_row_filter(file, holder, found, 0)?;
        self.host
            .execute(&format!("DELETE FROM {} WHERE {cond}", holder.table), &args)
            .await?;
        Ok(())
    }

    /// The database's half of `complete`, once the upload's bytes were
    /// read, verified, and (when inline) sanitized (#933).
    pub(super) async fn apply_completion(
        &self,
        file: &FileRef,
        holder: &AttachmentsHolder,
        found: &Attachment,
        outcome: &CompletionOutcome,
    ) -> Result<Attachment, Error> {
        let id = hyphenated(&found.id);
        if outcome.processing {
            let row = if holder.media_columns {
                let (filter_args, cond) = self.file_row_filter(file, holder, found, 3)?;
                let mut args = vec![
                    outcome.sniffed_media_type.clone().map_or(Value::Null, Value::from),
                    outcome.width.map_or(Value::Null, Value::from),
                    outcome.height.map_or(Value::Null, Value::from),
                ];
                args.extend(filter_args);
                self.host
                    .row(
                        &format!(
                            r#"UPDATE {} SET "state" = 'processing', "expires_at" = NULL, "uploaded_at" = {}, "sniffed_media_type" = $1, "width" = $2, "height" = $3 WHERE {cond} RETURNING {}"#,
                            holder.table,
                            self.host.sql().now(),
                            self.columns(holder)
                        ),
                        &args,
                    )
                    .await?
            } else {
                let (args, cond) = self.file_row_filter(file, holder, found, 0)?;
                self.host
                    .row(
                        &format!(
                            r#"UPDATE {} SET "state" = 'processing', "expires_at" = NULL, "uploaded_at" = {} WHERE {cond} RETURNING {}"#,
                            holder.table,
                            self.host.sql().now(),
                            self.columns(holder)
                        ),
                        &args,
                    )
                    .await?
            }
            .ok_or_else(|| {
                refused(
                    "not_pending",
                    format!("file {} is no longer an upload under way", file.id),
                    Value::Null,
                )
            })?;
            if let Some(queue) = holder
                .derivatives
                .as_ref()
                .and_then(|d| d.queue.as_deref())
                .filter(|q| !q.is_empty())
            {
                self.host
                    .execute(
                        &format!(
                            r#"INSERT INTO {queue} ("table_name", "attachment_id", "object_key", "media_type") VALUES ($1, $2, $3, $4)"#
                        ),
                        &[
                            Value::from(file.table.clone()),
                            Value::from(id),
                            Value::from(found.object_key.clone()),
                            Value::from(found.media_type.clone()),
                        ],
                    )
                    .await?;
            }
            return Ok(Self::attachment(&file.table, holder, &row));
        }

        let row = if holder.media_columns {
            let derivs_val = outcome
                .derivatives
                .as_ref()
                .filter(|m| !m.is_empty())
                .and_then(|m| serde_json::to_string(m).ok())
                .map_or(Value::Null, Value::from);
            let (filter_args, cond) = self.file_row_filter(file, holder, found, 10)?;
            let mut args = vec![
                Value::from(outcome.object_key.clone()),
                Value::from(outcome.media_type.clone()),
                Value::from(outcome.size.to_string()),
                Value::from(outcome.content_hash.clone()),
                outcome.sniffed_media_type.clone().map_or(Value::Null, Value::from),
                outcome.width.map_or(Value::Null, Value::from),
                outcome.height.map_or(Value::Null, Value::from),
                outcome.blurhash.clone().map_or(Value::Null, Value::from),
                Value::Bool(outcome.sanitized),
                derivs_val,
            ];
            args.extend(filter_args);
            self.host
                .row(
                    &format!(
                        r#"UPDATE {} SET "state" = 'ready', "expires_at" = NULL, "uploaded_at" = {}, "extraction" = 'pending', "object_key" = $1, "media_type" = $2, "size" = $3, "content_hash" = $4, "sniffed_media_type" = $5, "width" = $6, "height" = $7, "blurhash" = $8, "sanitized" = $9, "derivatives" = $10 WHERE {cond} RETURNING {}"#,
                        holder.table,
                        self.host.sql().now(),
                        self.columns(holder)
                    ),
                    &args,
                )
                .await?
        } else {
            let (args, cond) = self.file_row_filter(file, holder, found, 0)?;
            self.host
                .row(
                    &format!(
                        r#"UPDATE {} SET "state" = 'ready', "expires_at" = NULL, "uploaded_at" = {}, "extraction" = 'pending' WHERE {cond} RETURNING {}"#,
                        holder.table,
                        self.host.sql().now(),
                        self.columns(holder)
                    ),
                    &args,
                )
                .await?
        }
        .ok_or_else(|| {
            refused(
                "not_pending",
                format!("file {} is no longer an upload under way", file.id),
                Value::Null,
            )
        })?;
        let attachment = Self::attachment(&file.table, holder, &row);
        self.host.inner.files_changed(&file.table);
        Ok(attachment)
    }

    pub(super) async fn finish_processing(
        &self,
        input: &FinishProcessingInput,
    ) -> Result<Attachment, Error> {
        let holder = self.holder(&input.table)?;
        let id = hyphenated(&input.id);
        if id.is_empty() {
            return Err(Error::NotFound(format!(
                "{} holds no processing file {}",
                input.table, input.id
            )));
        }
        let state_str = match input.state {
            FileState::Ready => "ready",
            FileState::Failed => "failed",
            FileState::Processing => "processing",
            FileState::Pending => "pending",
        };
        let mut sets = vec![r#""state" = $2"#.to_owned()];
        let mut args = vec![Value::from(id), Value::from(state_str)];
        if input.state == FileState::Ready {
            sets.push(r#""extraction" = 'pending'"#.to_owned());
        }
        let mut push = |col: &str, val: Value| {
            args.push(val);
            sets.push(format!("{col} = ${}", args.len()));
        };
        if let Some(k) = &input.object_key {
            push(r#""object_key""#, Value::from(k.clone()));
        }
        if let Some(mt) = &input.media_type {
            push(r#""media_type""#, Value::from(mt.clone()));
        }
        if let Some(sz) = input.size {
            push(r#""size""#, Value::from(sz.to_string()));
        }
        if let Some(ch) = &input.content_hash {
            push(r#""content_hash""#, Value::from(ch.clone()));
        }
        if holder.media_columns {
            if let Some(sn) = &input.sniffed_media_type {
                push(r#""sniffed_media_type""#, Value::from(sn.clone()));
            }
            if let Some(w) = input.width {
                push(r#""width""#, Value::from(w));
            }
            if let Some(h) = input.height {
                push(r#""height""#, Value::from(h));
            }
            if let Some(bh) = &input.blurhash {
                push(r#""blurhash""#, Value::from(bh.clone()));
            }
            if let Some(san) = input.sanitized {
                push(r#""sanitized""#, Value::Bool(san));
            }
            if let Some(derivs) = &input.derivatives {
                if !derivs.is_empty() {
                    if let Ok(raw) = serde_json::to_string(derivs) {
                        push(r#""derivatives""#, Value::from(raw));
                    }
                }
            }
        }
        let row = self
            .host
            .row(
                &format!(
                    r#"UPDATE {} SET {} WHERE id = $1 AND "state" = 'processing' RETURNING {}"#,
                    holder.table,
                    sets.join(", "),
                    self.columns(holder)
                ),
                &args,
            )
            .await?
            .ok_or_else(|| {
                Error::NotFound(format!(
                    "{} holds no processing file {}",
                    input.table, input.id
                ))
            })?;
        let attachment = Self::attachment(&input.table, holder, &row);
        if input.state == FileState::Ready {
            self.host.inner.files_changed(&input.table);
        }
        Ok(attachment)
    }

    #[cfg(feature = "postgres")]
    pub(super) async fn complete(
        &self,
        file: &FileRef,
        bucket: AttachmentBucketRef<'_>,
        processor: Option<&dyn FileProcessor>,
    ) -> Result<Attachment, Error> {
        let (holder, found) = self.pending_upload(file).await?;
        let capture = capture_limit_for(holder, &found, processor.is_some());
        let uploaded = read_upload(bucket.raw(), &found, capture).await?;
        if let Err(err) = check_uploaded_bytes(file, holder, &found, &uploaded) {
            self.delete_pending_row(file, holder, &found).await?;
            if matches!(&err, Error::Refused(r) if r.code == "media_type_mismatch" || r.code == "image_too_large")
                && self.object_refs(&found.object_key).await? == 0
            {
                let _ = bucket.raw().delete(&found.object_key).await;
            }
            return Err(err);
        }
        let outcome = run_media_completion(holder, &found, &uploaded, bucket, processor).await?;
        let completed = self
            .apply_completion(file, holder, &found, &outcome)
            .await?;
        if let Some(old_key) = &outcome.replaced_object_key {
            if self.object_refs(old_key).await? == 0 {
                let _ = bucket.raw().delete(old_key).await;
            }
        }
        Ok(completed)
    }

    /// The ready files of a row, oldest first.
    pub async fn list(&self, row: &RowRef) -> Result<Vec<Attachment>, Error> {
        let holder = self.holder(&row.table)?;
        self.host.must_see(row, holder.uuid).await?;
        let tenant_id = self
            .host
            .require_tenant(&row.table, holder.tenant_scoped, false)?;
        let mut args = vec![Value::from(db_key(holder.uuid, &row.key)?)];
        let tenant_cond = if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let rows = self
            .host
            .rows(
                &format!(
                    r#"SELECT {} FROM {} WHERE {} = $1{tenant_cond} AND "state" = 'ready' ORDER BY "uploaded_at", id"#,
                    self.columns(holder),
                    holder.table,
                    holder.row
                ),
                &args,
            )
            .await?;
        Ok(rows
            .iter()
            .map(|r| Self::attachment(&row.table, holder, r))
            .collect())
    }

    /// One file, whatever its state.
    pub async fn get(&self, file: &FileRef) -> Result<Attachment, Error> {
        Ok(self.read(file, "").await?.1)
    }

    /// The ready file `download` signs; refuses `processing` with 409 (#933).
    pub(super) async fn ready(
        &self,
        file: &FileRef,
    ) -> Result<(&'d AttachmentsHolder, Attachment), Error> {
        let (holder, found) = self.read(file, "").await?;
        if found.state == FileState::Processing {
            return Err(refused_status(
                "attachment_processing",
                409,
                format!(
                    "file {} is still being processed and cannot be downloaded yet",
                    file.id
                ),
                json!({ "state": "processing" }),
            ));
        }
        if found.state != FileState::Ready {
            return Err(refused(
                "not_ready",
                format!("file {} is still being uploaded", file.id),
                Value::Null,
            ));
        }
        Ok((holder, found))
    }

    /// The file a first view asks the preview of.
    pub(super) async fn viewed(
        &self,
        holder: &AttachmentsHolder,
        file: &FileRef,
        found: Attachment,
    ) -> Result<Attachment, Error> {
        if found.preview != ProcessingState::None {
            return Ok(found);
        }
        let tenant_id = self
            .host
            .require_tenant(&file.table, holder.tenant_scoped, false)?;
        let mut args = vec![Value::from(hyphenated(&found.id))];
        let tenant_cond = if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let row = self
            .host
            .row(
                &format!(
                    r#"UPDATE {} SET "preview" = 'pending' WHERE id = $1 AND "preview" = 'none'{tenant_cond} RETURNING {}"#,
                    holder.table,
                    self.columns(holder)
                ),
                &args,
            )
            .await?;
        Ok(match row {
            Some(row) => Self::attachment(&file.table, holder, &row),
            None => found,
        })
    }

    #[cfg(feature = "postgres")]
    pub(super) async fn download_variant(
        &self,
        file: &FileRef,
        bucket: &dyn Bucket,
        variant: Option<&str>,
        expires_in: Option<Duration>,
    ) -> Result<Download, Error> {
        let (holder, found) = self.ready(file).await?;
        let (target_key, signed_variant) = resolve_variant_key(&found, variant)?;
        let (url, expires_at) =
            sign_download_key(bucket, &found.id, &target_key, expires_in).await?;
        let attachment = self.viewed(holder, file, found).await?;
        Ok(Download {
            url,
            expires_at,
            attachment,
            variant: signed_variant,
        })
    }

    /// Sets a file's caption, or removes it.
    pub async fn caption(
        &self,
        file: &FileRef,
        caption: Option<&str>,
    ) -> Result<Attachment, Error> {
        if caption.is_some_and(|c| c.chars().count() > 2000) {
            return Err(invalid(
                "a caption is a string of at most 2000 characters, or null",
            ));
        }
        let (holder, found) = self.read_to_write(file, "").await?;
        let tenant_id = self
            .host
            .require_tenant(&file.table, holder.tenant_scoped, false)?;
        let mut args = vec![
            Value::from(hyphenated(&found.id)),
            caption.map_or(Value::Null, Value::from),
        ];
        let tenant_cond = if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            r#" AND "tenant_id" = $3"#
        } else {
            ""
        };
        let row = self
            .host
            .row(
                &format!(
                    r#"UPDATE {} SET "caption" = $2 WHERE id = $1{tenant_cond} RETURNING {}"#,
                    holder.table,
                    self.columns(holder)
                ),
                &args,
            )
            .await?
            .ok_or_else(|| Error::NotFound(format!("{} holds no file {}", file.table, file.id)))?;
        Ok(Self::attachment(&file.table, holder, &row))
    }

    /// Removes a file from its row, which releases its object.
    pub async fn detach(&self, file: &FileRef) -> Result<(), Error> {
        let (holder, found) = self.read_to_write(file, "").await?;
        let tenant_id = self
            .host
            .require_tenant(&file.table, holder.tenant_scoped, false)?;
        let mut args = vec![Value::from(hyphenated(&found.id))];
        let tenant_cond = if let Some(tid) = tenant_id {
            args.push(Value::from(tid));
            r#" AND "tenant_id" = $2"#
        } else {
            ""
        };
        let removed = self
            .host
            .execute(
                &format!("DELETE FROM {} WHERE id = $1{tenant_cond}", holder.table),
                &args,
            )
            .await?;
        if removed > 0 {
            self.host.inner.files_changed(&file.table);
        }
        Ok(())
    }

    /// Files a ready file onto another row, a copy or the file itself.
    pub async fn file(&self, input: &FileOnto) -> Result<Attachment, Error> {
        if let Some(role) = &input.role {
            app_role(role)?;
        }
        let to = self.holder(&input.to.table)?;
        self.host.transaction("attachments().file")?;
        let sql = self.host.sql();
        let (from, found) = self.read_to_write(&input.file, sql.for_share()).await?;
        if found.state == FileState::Processing {
            return Err(refused_status(
                "attachment_processing",
                409,
                format!("file {} is still being processed", input.file.id),
                json!({ "state": "processing" }),
            ));
        }
        if found.state != FileState::Ready {
            return Err(refused(
                "not_ready",
                format!("file {} is still being uploaded", input.file.id),
                Value::Null,
            ));
        }
        self.host.must_write(&input.to, to.uuid).await?;
        self.admit(to, &input.to, &found.media_type, found.size)
            .await?;
        self.host
            .lock(&format!("attachment-object:{}", found.object_key))
            .await?;
        let filed_from = format!("{}:{}:{}", input.file.table, found.key, found.id);
        let id = hyphenated(&found.id);
        let media_cols = if from.media_columns && to.media_columns {
            r#", "sniffed_media_type", "width", "height", "blurhash", "sanitized", "derivatives""#
        } else {
            ""
        };
        let to_tenant = self
            .host
            .require_tenant(&input.to.table, to.tenant_scoped, true)?;
        let from_tenant = self
            .host
            .require_tenant(&input.file.table, from.tenant_scoped, false)?;
        let mut copy_args = vec![
            Value::from(db_key(to.uuid, &input.to.key)?),
            self.host.user(),
            Value::from(filed_from),
            Value::from(id.clone()),
        ];
        let (ins_tenant_col, sel_tenant_val) = if let Some(tid) = to_tenant {
            copy_args.push(Value::from(tid));
            (r#""tenant_id", "#, format!("${}, ", copy_args.len()))
        } else {
            ("", String::new())
        };
        let from_where_tenant = if let Some(tid) = from_tenant {
            copy_args.push(Value::from(tid));
            format!(r#" AND "tenant_id" = ${}"#, copy_args.len())
        } else {
            String::new()
        };
        let row = self
            .host
            .row(
                &format!(
                    r#"INSERT INTO {to_table} ({ins_tenant_col}{to_row}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "filed_from", "extraction", "extracted_text", "preview", "preview_object"{media_cols})
             SELECT {sel_tenant_val}$1, "name", "media_type", "size", "content_hash", "object_key", "caption", 'ready', $2, $3, "extraction", "extracted_text", "preview", "preview_object"{media_cols} FROM {from_table} WHERE id = $4{from_where_tenant}
             RETURNING {columns}"#,
                    to_table = to.table,
                    to_row = to.row,
                    from_table = from.table,
                    columns = self.columns(to)
                ),
                &copy_args,
            )
            .await?
            .ok_or_else(|| Error::Database("the filed copy's insert returned no row".into()))?;
        if input.r#move {
            let mut del_args = vec![Value::from(id)];
            let del_tenant = if let Some(tid) = from_tenant {
                del_args.push(Value::from(tid));
                r#" AND "tenant_id" = $2"#
            } else {
                ""
            };
            self.host
                .execute(
                    &format!("DELETE FROM {} WHERE id = $1{del_tenant}", from.table),
                    &del_args,
                )
                .await?;
        }
        // The row the file was posted on points at the row it went to, so
        // that row lists it in its backlinks.
        let references = self.host.inner.references();
        let holder = references.and_then(|r| r.holders.get(&input.file.table));
        let target = references.and_then(|r| r.targets.get(&input.to.table));
        if let (Some(holder), Some(target)) = (holder, target) {
            if holder
                .tables
                .as_ref()
                .is_none_or(|t| t.contains(&input.to.table))
            {
                let to_key = self
                    .host
                    .row(
                        &format!(
                            "SELECT {} AS key FROM {} WHERE {key} = $1",
                            sql.text(&target.key),
                            target.table,
                            key = target.key
                        ),
                        &[Value::from(db_key(target.uuid, &input.to.key)?)],
                    )
                    .await?
                    .map_or(Value::Null, |row| row[0].clone());
                let ref_tenant =
                    self.host
                        .require_tenant(&input.file.table, holder.tenant_scoped, true)?;
                if let Some(tid) = ref_tenant {
                    self.host
                        .execute(
                            &format!(
                                r#"INSERT INTO {table} ("tenant_id", {row}, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5, $6)
             ON CONFLICT ("tenant_id", {row}, "target_table", "target_key", "role") DO NOTHING"#,
                                table = holder.table,
                                row = holder.row
                            ),
                            &[
                                Value::from(tid),
                                Value::from(db_key(holder.uuid, &found.key)?),
                                Value::from(input.to.table.clone()),
                                to_key,
                                Value::from(input.role.clone().unwrap_or_else(|| "filed".into())),
                                self.host.user(),
                            ],
                        )
                        .await?;
                } else {
                    self.host
                        .execute(
                            &format!(
                                r#"INSERT INTO {table} ({row}, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5)
             ON CONFLICT ({row}, "target_table", "target_key", "role") DO NOTHING"#,
                                table = holder.table,
                                row = holder.row
                            ),
                            &[
                                Value::from(db_key(holder.uuid, &found.key)?),
                                Value::from(input.to.table.clone()),
                                to_key,
                                Value::from(input.role.clone().unwrap_or_else(|| "filed".into())),
                                self.host.user(),
                            ],
                        )
                        .await?;
                }
            }
        }
        let attachment = Self::attachment(&input.to.table, to, &row);
        self.host.inner.files_changed(&input.to.table);
        if input.r#move && input.file.table != input.to.table {
            self.host.inner.files_changed(&input.file.table);
        }
        Ok(attachment)
    }

    /// The database's half of `release`: the uploads never completed that
    /// named the object removed, and whether no file names it now.
    pub async fn release_rows(&self, object_key: &str) -> Result<bool, Error> {
        if object_key.is_empty() {
            return Err(invalid("a released message names its object"));
        }
        self.host.transaction("attachments().release")?;
        self.host
            .lock(&format!("attachment-object:{object_key}"))
            .await?;
        let sql = self.host.sql();
        let mut held = 0;
        for holder in self.definition.holders.values() {
            self.host
                .execute(
                    &format!(
                        r#"DELETE FROM {} WHERE "object_key" = $1 AND "state" = 'pending' AND "expires_at" <= {}"#,
                        holder.table,
                        sql.now()
                    ),
                    &[Value::from(object_key)],
                )
                .await?;
            held += self
                .host
                .row(
                    &format!(
                        r#"SELECT {} AS n FROM {} WHERE "object_key" = $1"#,
                        sql.int("count(*)"),
                        holder.table
                    ),
                    &[Value::from(object_key)],
                )
                .await?
                .map_or(0, |row| number(&row[0]));
        }
        Ok(held == 0)
    }

    #[cfg(feature = "postgres")]
    pub(super) async fn release(
        &self,
        object_key: &str,
        bucket: &dyn Bucket,
    ) -> Result<bool, Error> {
        if !self.release_rows(object_key).await? {
            return Ok(false);
        }
        let keys = self.objects_of(object_key);
        delete_object_keys(bucket, &keys).await?;
        Ok(true)
    }

    pub(super) async fn pending(
        &self,
        kind: ProcessingKind,
        limit: Option<u32>,
    ) -> Result<Vec<PendingFile>, Error> {
        let limit = limit_of(limit)?;
        if self.definition.holders.is_empty() {
            return Ok(Vec::new());
        }
        let column = match kind {
            ProcessingKind::Preview => r#""preview""#,
            ProcessingKind::Extraction => r#""extraction""#,
        };
        let mut args = Vec::new();
        let mut unions = Vec::new();
        for (table, holder) in &self.definition.holders {
            let scoped = self.host.tenant_scoped(table, holder.tenant_scoped);
            let tenant_id = self
                .host
                .require_tenant(table, holder.tenant_scoped, false)?;
            // Under the system bypass a tenant-scoped table's files of every
            // tenant are read, each named with its tenant, so the pass
            // records each file's result inside that tenant (#1080).
            let (tenant, condition) = match tenant_id {
                Some(tid) => {
                    args.push(Value::from(tid));
                    (
                        "CAST(NULL AS TEXT)".to_owned(),
                        format!(r#" AND "tenant_id" = ${}"#, args.len()),
                    )
                }
                None if scoped => (self.host.sql().text(r#""tenant_id""#), String::new()),
                None => ("CAST(NULL AS TEXT)".to_owned(), String::new()),
            };
            unions.push(format!(
                r#"SELECT "object_key", "media_type", "content_hash", "uploaded_at", {tenant} AS "tenant" FROM {} WHERE {column} = 'pending' AND "state" = 'ready'{condition}"#,
                holder.table
            ));
        }
        let unions = unions.join(" UNION ALL ");
        let rows = self
            .host
            .rows(
                &format!(
                    r#"SELECT "object_key", min("media_type") AS media_type, min("content_hash") AS content_hash, "tenant" FROM ({unions}) AS files GROUP BY "object_key", "tenant" ORDER BY min("uploaded_at") LIMIT {limit}"#
                ),
                &args,
            )
            .await?;
        Ok(rows
            .iter()
            .map(|r| PendingFile {
                object_key: text(&r[0]),
                media_type: text(&r[1]),
                content_hash: text(&r[2]),
                tenant_id: optional(&r[3]),
            })
            .collect())
    }

    /// Records what a processor made of an object on every file of the
    /// active tenant that names it, or of `in_tenant`'s when set: a tenant
    /// a pass read under the system bypass (#1080), which the session must
    /// hold or bypass.
    pub(super) async fn processed(
        &self,
        object_key: &str,
        in_tenant: Option<&str>,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        let mut sets = Vec::new();
        let mut args = vec![Value::from(object_key)];
        for (made, state, value) in [
            (extraction, r#""extraction""#, r#""extracted_text""#),
            (preview, r#""preview""#, r#""preview_object""#),
        ] {
            let Some(made) = made else { continue };
            if !matches!(made.state, ProcessingState::Done | ProcessingState::Failed) {
                return Err(invalid("what a processor made is done or failed"));
            }
            args.push(Value::from(made.state.as_str()));
            args.push(made.value.clone().map_or(Value::Null, Value::from));
            sets.push(format!("{state} = ${}", args.len() - 1));
            sets.push(format!("{value} = ${}", args.len()));
        }
        if sets.is_empty() {
            return Ok(0);
        }
        let mut n = 0;
        for (table, holder) in &self.definition.holders {
            let tenant_id = match in_tenant {
                Some(tid) if self.host.tenant_scoped(table, holder.tenant_scoped) => {
                    match self.host.inner.tenant() {
                        Some(active) if active != tid => {
                            return Err(Error::NoTenant(format!(
                                "the active tenant is not the tenant of the files of {table} being recorded"
                            )))
                        }
                        Some(_) => {}
                        None if self.host.inner.system_bypass() => {}
                        None => {
                            return Err(Error::NoTenant(format!(
                                "tenant context is required for {table}"
                            )))
                        }
                    }
                    Some(tid)
                }
                Some(_) => None,
                None => self
                    .host
                    .require_tenant(table, holder.tenant_scoped, false)?,
            };
            let mut values = args.clone();
            let mut condition = String::new();
            if let Some(tid) = tenant_id {
                values.push(Value::from(tid));
                condition = format!(r#" AND "tenant_id" = ${}"#, values.len());
            }
            let touched = self
                .host
                .execute(
                    &format!(
                        r#"UPDATE {} SET {} WHERE "object_key" = $1{condition}"#,
                        holder.table,
                        sets.join(", ")
                    ),
                    &values,
                )
                .await?;
            n += touched;
            if touched > 0 {
                self.host.inner.files_changed(table);
            }
        }
        Ok(n)
    }
}

// ---- the bucket's half ----

/// Whether `bucket` already holds `sha256` at `object_key` with matching `size`.
pub(super) async fn content_held(
    bucket: &ContentBucket,
    sha256: &str,
    object_key: &str,
    size: u64,
) -> Result<bool, Error> {
    let has = bucket
        .has(sha256)
        .await
        .map_err(|err| Error::Database(format!("check content object {object_key}: {err:?}")))?;
    if !has {
        return Ok(false);
    }
    let head = bucket
        .raw()
        .head(object_key)
        .await
        .map_err(|err| Error::Database(format!("head content object {object_key}: {err:?}")))?;
    Ok(head.is_some_and(|obj| obj.size == size))
}

/// The URL a browser PUTs a file's bytes to, which lives `seconds`.
pub(super) async fn sign_upload(
    bucket: &dyn Bucket,
    file: &Attachment,
    seconds: u64,
) -> Result<String, Error> {
    bucket
        .signed_url(
            &file.object_key,
            SignedUrlOptions::put(Duration::from_secs(seconds))
                .with_content_type(file.media_type.clone()),
        )
        .await
        .map_err(|err| Error::Database(format!("sign the upload of file {}: {err:?}", file.id)))
}

/// What a browser sends its upload with.
pub(super) fn upload(url: String, media_type: &str, expires_at: SystemTime) -> Upload {
    Upload {
        url,
        method: "PUT".into(),
        headers: BTreeMap::from([("content-type".to_owned(), media_type.to_owned())]),
        expires_at: rfc3339_millis(expires_at),
    }
}

pub(super) fn holder_needs_media(holder: &AttachmentsHolder) -> bool {
    let strip = holder.sanitize.as_ref().is_some_and(|s| s.strip_exif);
    let derivs = holder
        .derivatives
        .as_ref()
        .is_some_and(|d| d.blurhash || !d.thumbnails.is_empty());
    strip || derivs
}

pub(super) fn capture_limit_for(
    holder: &AttachmentsHolder,
    found: &Attachment,
    has_processor: bool,
) -> usize {
    let needs = holder_needs_media(holder);
    let has_queue = holder
        .derivatives
        .as_ref()
        .and_then(|d| d.queue.as_deref())
        .is_some_and(|q| !q.is_empty());
    if needs && has_processor && !has_queue && found.size <= DEFAULT_INLINE_SANITIZE_MAX_BYTES {
        usize::try_from(found.size).unwrap_or(SNIFF_HEADER_BYTES)
    } else if holder.verify_magic_bytes || holder.sanitize.is_some() || holder.media_columns {
        SNIFF_HEADER_BYTES
    } else {
        0
    }
}

fn parse_derivatives(value: &Value) -> Option<BTreeMap<String, AttachmentDerivative>> {
    if value.is_null() {
        return None;
    }
    let parsed: BTreeMap<String, AttachmentDerivative> = match value {
        Value::String(text) => serde_json::from_str(text).ok()?,
        other => serde_json::from_value(other.clone()).ok()?,
    };
    (!parsed.is_empty()).then_some(parsed)
}

/// The size, SHA-256, and leading header bytes of an upload (#933).
pub(super) struct Uploaded {
    pub(super) size: u64,
    pub(super) hash: String,
    pub(super) head: Vec<u8>,
}

/// Outcome of verifying and optionally sanitizing an upload (#933).
pub(super) struct CompletionOutcome {
    pub(super) processing: bool,
    pub(super) object_key: String,
    pub(super) replaced_object_key: Option<String>,
    pub(super) media_type: String,
    pub(super) size: u64,
    pub(super) content_hash: String,
    pub(super) sniffed_media_type: Option<String>,
    pub(super) width: Option<u64>,
    pub(super) height: Option<u64>,
    pub(super) blurhash: Option<String>,
    pub(super) sanitized: bool,
    pub(super) derivatives: Option<BTreeMap<String, AttachmentDerivative>>,
}

/// Validates byte size, SHA-256, magic bytes, SVG active content, and
/// header-only image dimensions (#933).
pub(super) fn check_uploaded_bytes(
    file: &FileRef,
    holder: &AttachmentsHolder,
    found: &Attachment,
    uploaded: &Uploaded,
) -> Result<(), Error> {
    if uploaded.size != found.size || uploaded.hash != found.content_hash {
        let hash = if uploaded.size > found.size {
            Value::Null
        } else {
            Value::from(uploaded.hash.clone())
        };
        return Err(refused(
            "mismatch",
            format!(
                "the bytes uploaded for file {} are not the ones its upload declared",
                file.id
            ),
            json!({
                "size": { "declared": found.size, "uploaded": uploaded.size },
                "sha256": { "declared": found.content_hash, "uploaded": hash },
            }),
        ));
    }
    if holder.verify_magic_bytes {
        let sniffed = sniff_media_type(&uploaded.head);
        let compatible = is_sniffed_media_type_compatible(
            &found.media_type,
            sniffed,
            holder.media_types.as_deref(),
        );
        let reject_svg = holder
            .sanitize
            .as_ref()
            .is_none_or(|s| s.reject_svg_scripts);
        let svg_blocked = (found.media_type == "image/svg+xml" || sniffed == "image/svg+xml")
            && reject_svg
            && has_svg_active_content(&uploaded.head);
        if !compatible || svg_blocked {
            let mut details = serde_json::Map::new();
            details.insert("declared".into(), Value::from(found.media_type.clone()));
            details.insert("sniffed".into(), Value::from(sniffed));
            if let Some(allowed) = &holder.media_types {
                details.insert("allowed".into(), json!(allowed));
            }
            if svg_blocked {
                details.insert("reason".into(), Value::from("svg_script_rejected"));
                return Err(refused(
                    "media_type_mismatch",
                    format!(
                        "SVG upload for file {} contains active script content and was rejected",
                        file.id
                    ),
                    Value::Object(details),
                ));
            }
            return Err(refused(
                "media_type_mismatch",
                format!(
                    "uploaded bytes for file {} sniffed as {sniffed}, which does not match declared {}",
                    file.id, found.media_type
                ),
                Value::Object(details),
            ));
        }
    }
    if let Some(dims) = read_image_dimensions(&uploaded.head) {
        if let Some(san) = &holder.sanitize {
            let max_pixels = if san.max_image_pixels > 0 {
                san.max_image_pixels
            } else {
                DEFAULT_MAX_IMAGE_PIXELS
            };
            let pixels = u64::from(dims.width).saturating_mul(u64::from(dims.height));
            if pixels > max_pixels {
                return Err(refused(
                    "image_too_large",
                    format!(
                        "image dimensions {}x{} exceed maxImagePixels limit of {max_pixels}",
                        dims.width, dims.height
                    ),
                    json!({
                        "width": dims.width,
                        "height": dims.height,
                        "pixels": pixels,
                        "maxImagePixels": max_pixels,
                    }),
                ));
            }
        }
    }
    Ok(())
}

/// Runs inline sanitization/derivatives or decides to stage into `processing` (#933).
pub(super) async fn run_media_completion(
    holder: &AttachmentsHolder,
    found: &Attachment,
    uploaded: &Uploaded,
    bucket: AttachmentBucketRef<'_>,
    processor: Option<&dyn FileProcessor>,
) -> Result<CompletionOutcome, Error> {
    let sniffed = (holder.verify_magic_bytes || holder.sanitize.is_some() || holder.media_columns)
        .then(|| sniff_media_type(&uploaded.head).to_owned());
    let dims = (!uploaded.head.is_empty())
        .then(|| read_image_dimensions(&uploaded.head))
        .flatten();
    let mut width = dims.map(|d| u64::from(d.width));
    let mut height = dims.map(|d| u64::from(d.height));
    let needs_sanitize = holder.sanitize.as_ref().is_some_and(|s| s.strip_exif);
    let needs_derivs = holder
        .derivatives
        .as_ref()
        .is_some_and(|d| d.blurhash || !d.thumbnails.is_empty());
    let has_queue = holder
        .derivatives
        .as_ref()
        .and_then(|d| d.queue.as_deref())
        .is_some_and(|q| !q.is_empty());

    if !(needs_sanitize || needs_derivs) {
        return Ok(CompletionOutcome {
            processing: false,
            object_key: found.object_key.clone(),
            replaced_object_key: None,
            media_type: found.media_type.clone(),
            size: found.size,
            content_hash: found.content_hash.clone(),
            sniffed_media_type: sniffed,
            width,
            height,
            blurhash: None,
            sanitized: false,
            derivatives: None,
        });
    }

    let can_inline = !has_queue
        && found.size <= DEFAULT_INLINE_SANITIZE_MAX_BYTES
        && processor.is_some_and(|p| reads_media_type(&p.media_types(), &found.media_type));
    if !can_inline {
        return Ok(CompletionOutcome {
            processing: true,
            object_key: found.object_key.clone(),
            replaced_object_key: None,
            media_type: found.media_type.clone(),
            size: found.size,
            content_hash: found.content_hash.clone(),
            sniffed_media_type: sniffed,
            width,
            height,
            blurhash: None,
            sanitized: false,
            derivatives: None,
        });
    }

    let proc = processor.unwrap();
    let mut final_key = found.object_key.clone();
    let mut replaced_key = None;
    let mut final_media_type = found.media_type.clone();
    let mut final_size = found.size;
    let mut final_hash = found.content_hash.clone();
    let mut working = uploaded.head.clone();
    let mut blurhash = None;
    let mut sanitized = false;

    if needs_sanitize {
        let san = holder.sanitize.as_ref().unwrap();
        let max_pixels = if san.max_image_pixels > 0 {
            san.max_image_pixels
        } else {
            DEFAULT_MAX_IMAGE_PIXELS
        };
        let input = FileInput {
            media_type: final_media_type.clone(),
            bytes: working.clone(),
            name: Some(found.name.clone()),
        };
        let opts = SanitizeOptions {
            strip_exif: san.strip_exif,
            canonicalize_mp4: san.canonicalize_mp4,
            max_image_pixels: Some(max_pixels),
        };
        if let Some(res) = proc
            .sanitize(&input, &opts)
            .await
            .map_err(|err| Error::Database(format!("sanitize file {}: {err}", found.id)))?
        {
            let new_key = if bucket.content().is_some() {
                content_name(&res.sha256)
                    .unwrap_or_else(|_| format!("attachments/{}", uuid::Uuid::new_v4()))
            } else {
                format!("attachments/{}", uuid::Uuid::new_v4())
            };
            bucket
                .raw()
                .put(
                    &new_key,
                    Body::full(res.bytes.clone()),
                    PutOptions::content_type(res.media_type.clone()),
                )
                .await
                .map_err(|err| Error::Database(format!("put sanitized {}: {err:?}", found.id)))?;
            if new_key != final_key {
                replaced_key = Some(final_key);
            }
            final_key = new_key;
            final_media_type = res.media_type;
            final_size = res.bytes.len() as u64;
            final_hash = res.sha256;
            working = res.bytes;
            sanitized = true;
            if let Some(w) = res.metadata.width {
                width = Some(u64::from(w));
            }
            if let Some(h) = res.metadata.height {
                height = Some(u64::from(h));
            }
            if res.metadata.blurhash.is_some() {
                blurhash = res.metadata.blurhash;
            }
        }
    }

    if holder.derivatives.as_ref().is_some_and(|d| d.blurhash) && blurhash.is_none() {
        let input = FileInput {
            media_type: final_media_type.clone(),
            bytes: working.clone(),
            name: Some(found.name.clone()),
        };
        if let Some(meta) = proc
            .inspect(&input, &InspectOptions { blurhash: true })
            .await
            .map_err(|err| Error::Database(format!("inspect file {}: {err}", found.id)))?
        {
            if let Some(w) = meta.width {
                width = Some(u64::from(w));
            }
            if let Some(h) = meta.height {
                height = Some(u64::from(h));
            }
            if meta.blurhash.is_some() {
                blurhash = meta.blurhash;
            }
        }
    }

    let mut derivatives = BTreeMap::new();
    if let Some(derivs) = &holder.derivatives {
        let input = FileInput {
            media_type: final_media_type.clone(),
            bytes: working,
            name: Some(found.name.clone()),
        };
        for thumb in &derivs.thumbnails {
            let opts = PreviewOptions {
                max_width: Some(thumb.max_width),
                max_height: Some(thumb.max_height),
                format: Some(thumb.format.clone()),
            };
            if let Some(prev) = proc
                .preview(&input, &opts)
                .await
                .map_err(|err| Error::Database(format!("thumbnail {}: {err}", found.id)))?
            {
                let key = derivative_object_of(&final_key, &thumb.name, &thumb.format);
                let size = prev.bytes.len() as u64;
                bucket
                    .raw()
                    .put(
                        &key,
                        Body::full(prev.bytes),
                        PutOptions::content_type(prev.media_type.clone()),
                    )
                    .await
                    .map_err(|err| Error::Database(format!("put derivative {key}: {err:?}")))?;
                derivatives.insert(
                    thumb.name.clone(),
                    AttachmentDerivative {
                        key,
                        width: u64::from(prev.width),
                        height: u64::from(prev.height),
                        media_type: prev.media_type,
                        size,
                    },
                );
            }
        }
    }

    Ok(CompletionOutcome {
        processing: false,
        object_key: final_key,
        replaced_object_key: replaced_key,
        media_type: final_media_type,
        size: final_size,
        content_hash: final_hash,
        sniffed_media_type: sniffed,
        width,
        height,
        blurhash,
        sanitized,
        derivatives: (!derivatives.is_empty()).then_some(derivatives),
    })
}

/// Resolves the bucket key to sign for a download, honoring `?variant=` (#933).
pub(super) fn resolve_variant_key(
    found: &Attachment,
    variant: Option<&str>,
) -> Result<(String, Option<String>), Error> {
    let Some(name) = variant.filter(|v| !v.is_empty()) else {
        return Ok((found.object_key.clone(), None));
    };
    if let Some(deriv) = found.derivatives.as_ref().and_then(|m| m.get(name)) {
        return Ok((deriv.key.clone(), Some(name.to_owned())));
    }
    if name == "preview" {
        if let Some(prev) = found.preview_object.as_deref().filter(|s| !s.is_empty()) {
            return Ok((prev.to_owned(), Some(name.to_owned())));
        }
    }
    Err(Error::NotFound(format!(
        "file {} has no variant {name}",
        found.id
    )))
}

/// Reads an upload's bytes back from the bucket, hashing them as they
/// stream and capturing up to `capture_bytes` leading bytes.
pub(super) async fn read_upload(
    bucket: &dyn Bucket,
    found: &Attachment,
    capture_bytes: usize,
) -> Result<Uploaded, Error> {
    let mut reader = match bucket.get(&found.object_key).await {
        Ok(reader) => reader,
        Err(err) if err.is_not_found() => {
            return Err(refused(
                "not_uploaded",
                format!("the bucket holds no bytes of file {} yet", found.id),
                Value::Null,
            ))
        }
        Err(err) => {
            return Err(Error::Database(format!(
                "read the upload of file {}: {err:?}",
                found.id
            )))
        }
    };
    let mut digest = aws_lc_rs::digest::Context::new(&aws_lc_rs::digest::SHA256);
    let mut size = 0u64;
    let mut head = Vec::with_capacity(capture_bytes.min(SNIFF_HEADER_BYTES));
    while let Some(chunk) = reader
        .chunk()
        .await
        .map_err(|err| Error::Database(format!("read the upload of file {}: {err:?}", found.id)))?
    {
        size += chunk.len() as u64;
        if size > found.size {
            break;
        }
        if head.len() < capture_bytes {
            let need = capture_bytes - head.len();
            head.extend_from_slice(&chunk[..chunk.len().min(need)]);
        }
        digest.update(&chunk);
    }
    let hash = digest
        .finish()
        .as_ref()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    Ok(Uploaded { size, hash, head })
}

/// A URL that downloads `object_key` until it expires (an hour unless set).
pub(super) async fn sign_download_key(
    bucket: &dyn Bucket,
    file_id: &str,
    object_key: &str,
    expires_in: Option<Duration>,
) -> Result<(String, String), Error> {
    let seconds = expires_in.map_or(DEFAULT_UPLOAD_SECONDS, |d| d.as_secs());
    let url = bucket
        .signed_url(
            object_key,
            SignedUrlOptions::get(Duration::from_secs(seconds)),
        )
        .await
        .map_err(|err| Error::Database(format!("sign the download of file {file_id}: {err:?}")))?;
    Ok((
        url,
        rfc3339_millis(SystemTime::now() + Duration::from_secs(seconds)),
    ))
}

/// Deletes a list of object keys, each gone already or not.
pub(super) async fn delete_object_keys(bucket: &dyn Bucket, keys: &[String]) -> Result<(), Error> {
    for name in keys {
        match bucket.delete(name).await {
            Ok(()) => {}
            Err(err) if err.is_not_found() => {}
            Err(err) => return Err(Error::Database(format!("delete {name}: {err:?}"))),
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_media_type_is_held_to_the_declaration() {
        let allowed = vec!["text/*".to_owned(), "application/pdf".to_owned()];
        assert!(media_type_allowed(Some(&allowed), "text/plain"));
        assert!(media_type_allowed(Some(&allowed), "application/pdf"));
        assert!(!media_type_allowed(Some(&allowed), "application/zip"));
        assert!(media_type_allowed(None, "application/zip"));
        assert!(media_type_ok("application/octet-stream"));
        assert!(!media_type_ok("Text/plain"));
        assert!(!media_type_ok("text/plain; charset=utf-8"));
    }

    #[test]
    fn a_name_has_no_slash_or_control_character() {
        assert!(check_name("plan.txt").is_ok());
        for name in ["", "a/b", "a\\b", "a\u{7}", "  "] {
            assert!(check_name(name).is_err(), "{name:?}");
        }
    }

    #[test]
    fn a_key_is_held_hyphenated_and_read_in_base62() {
        let hyphenated = "0c7d7f4e-2f3a-4b6e-9c1d-2a3b4c5d6e7f";
        let wire = base62(hyphenated);
        assert_eq!(db_key(true, &wire).unwrap(), hyphenated);
        assert_eq!(db_key(false, "K-1").unwrap(), "K-1");
        assert!(db_key(true, "not a key!").is_err());
    }

    // D182 (#611): a statement in Postgres's words is SQLite's with each
    // parameter ?n, a cast CAST(... AS TEXT), its clock and no lock; a
    // JSON path's $ is left as it is.
    #[cfg(all(feature = "postgres", feature = "sqlite"))]
    #[test]
    fn a_statement_is_written_in_its_dialects_words() {
        let pg = Sql::POSTGRES;
        let lite = Sql::SQLITE;
        let text = r#"SELECT 1 FROM t WHERE a = $1 AND json_extract(b, '$.kind') IN ($2, $10)"#;
        assert_eq!(pg.statement(text), text);
        assert_eq!(
            lite.statement(text),
            r#"SELECT 1 FROM t WHERE a = ?1 AND json_extract(b, '$.kind') IN (?2, ?10)"#
        );
        assert_eq!(pg.text("id"), "id::text");
        assert_eq!(lite.text("id"), "CAST(id AS TEXT)");
        assert_eq!(lite.int("count(*)"), "CAST(count(*) AS INTEGER)");
        assert_eq!(pg.now(), "now()");
        assert_eq!(lite.now(), "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')");
        assert_eq!((pg.for_share(), lite.for_share()), (" FOR SHARE", ""));
        assert!(pg.locks() && !lite.locks());
        assert!(truth(&Value::Bool(true)) && truth(&Value::from(1)) && !truth(&Value::from(0)));
    }
}
