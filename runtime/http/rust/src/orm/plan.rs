//! A repository's statements, filled in the order the Go ORM fills them
//! (D79): what both dialects' clients run. Nothing here reads or writes a
//! database: each function answers a statement's text and the values it
//! binds, in the wire form, with what each one's column holds, which the
//! dialect's client writes as its database reads it.

use std::collections::BTreeMap;
use std::fmt::Display;
use std::sync::Arc;

use serde_json::Value;

use super::{
    audience_conditions, invalid, AccessCaller, AudienceNeed, Bound, Caller, Column, CoreColumns,
    CoreCreate, CoreDeadline, CoreDelete, CoreOperation, CoreRead, CoreRestore, CoreTableOperation,
    CoreUpdate, DeadlineClaim, Definition, Dialect, Error, Fence, FieldCell, FieldKeys,
    FindOptions, ListOp, Marks, OrderBy, PageOptions, Session, Table, UniqueKey, UpsertStatus,
    Upserted, Values, WriteOptions,
};
use crate::search::{like_pattern, terms};
use crate::uuid62::{new_uuid, parse_uuid, uuid_to_base62};
use serde_json::Map;

/// The operation of a list member's filter that keeps the rows whose list
/// holds the id it names (#735): the row rule's, never a request's. No
/// column's filter knows it, so a request's filter that named it would be
/// refused.
pub const ROW_RULE_HOLDS: &str = "$holds";

/// The filter member that keeps the rows whose seat of the `Seats` behavior
/// is held by the caller (#681, D104, D108): the row rule's, never a
/// request's.
pub const ROW_RULE_SEAT: &str = "$seat";

/// A subject's text as `Seats` stores it in its occupants sub-table (D104):
/// a 36-character hyphenated UUID in base62, and any other text as it is.
fn canonical_subject(subject: &str) -> String {
    let hyphenated = subject.len() == 36
        && subject.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => b.is_ascii_hexdigit(),
        });
    if hyphenated {
        if let Ok(uuid) = uuid::Uuid::parse_str(subject) {
            return uuid_to_base62(uuid);
        }
    }
    subject.to_owned()
}

/// Whether a page reads the last deleted row first (#1360): a page of deleted
/// rows that names no sort.
fn last_deleted_first(options: &PageOptions) -> bool {
    options.deleted_only && options.sorts.is_empty() && options.sort.is_none()
}

/// The sorts a page reads by, each a field and whether it descends: the
/// options' terms, or their one sort, or the key; and none for a page that
/// names no sort and reads by an order of its own, which is that of a table
/// with a [`Table::table_order`] (#1316) and of deleted rows (#1360).
fn page_sorts<'a>(table: &'a Table, options: &'a PageOptions) -> Vec<(&'a str, bool)> {
    if !options.sorts.is_empty() {
        return options
            .sorts
            .iter()
            .map(|term| (term.field.as_str(), term.desc))
            .collect();
    }
    match options.sort.as_deref() {
        Some(field) => vec![(field, options.desc)],
        None if table.table_order.is_empty() && !options.deleted_only => {
            vec![(table.key.as_str(), options.desc)]
        }
        None => Vec::new(),
    }
}

/// Fills a format string's `%s` and `%d`, in order, with `args`, and `%%`
/// with `%`, as Go's `fmt.Sprintf` fills the statements `sqlutil` writes.
/// A format that takes more arguments than it was given, or holds another
/// verb, is the definition's fault.
pub fn fill(format: &str, args: &[&dyn Display]) -> Result<String, Error> {
    let mut out = String::with_capacity(format.len() + 16 * args.len());
    let mut next = 0;
    let mut chars = format.chars();
    while let Some(c) = chars.next() {
        if c != '%' {
            out.push(c);
            continue;
        }
        match chars.next() {
            Some('%') => out.push('%'),
            Some('s' | 'd') => {
                let arg = args.get(next).ok_or_else(|| {
                    Error::Definition(format!(
                        "the statement {format:?} takes more than {} arguments",
                        args.len()
                    ))
                })?;
                out.push_str(&arg.to_string());
                next += 1;
            }
            _ => {
                return Err(Error::Definition(format!(
                    "the statement {format:?} holds a verb that is not %s, %d or %%"
                )))
            }
        }
    }
    Ok(out)
}

/// The assignments that advance `fences` in an update whose assignments
/// are `sets`, each of which begins with its column and ` = ` (D119): the
/// bump of each fence that covers a column one of them sets, or of a fence
/// with no covers when they set any, once. Whether a value differs from
/// the stored one is not asked, which the statement cannot know. A fence
/// the update sets itself gets none: its caller is driving the counter,
/// and the fence's trigger judges the value written.
pub(crate) fn fence_bumps(fences: &[Fence], sets: &[String]) -> Vec<String> {
    let assigned = |column: &String| {
        sets.iter().any(|set| {
            set.strip_prefix(column.as_str())
                .is_some_and(|rest| rest.starts_with(" = "))
        })
    };
    fences
        .iter()
        .filter(|fence| !assigned(&fence.column))
        .filter(|fence| {
            if fence.covers.is_empty() {
                !sets.is_empty()
            } else {
                fence.covers.iter().any(assigned)
            }
        })
        .map(|fence| fence.bump.clone())
        .collect()
}

/// A statement and the values it binds, in order.
#[derive(Clone, Debug, PartialEq)]
pub(crate) struct Statement {
    pub(crate) sql: String,
    pub(crate) args: Vec<Bound>,
}

/// A cell of a row's insert: the value a column is written with, or none
/// for a column the row leaves to its default.
type Cell = Option<Bound>;

/// The statements of one table, for a session.
#[derive(Clone)]
pub(crate) struct Plan<'a> {
    pub(crate) definition: &'a Definition,
    pub(crate) table: &'a Table,
    pub(crate) session: &'a Session<'a>,
}

/// What a page's statement was written with, which reading its rows needs.
struct NullsPageArgs<'a> {
    template: &'a str,
    columns: &'a str,
    and: &'a str,
    conditions: &'a [String],
    page_key_col: &'a str,
    sort_col: &'a str,
    after_placeholder: &'a str,
    page_key_tenant: &'a str,
    comparison: &'a str,
    after_key_clause: &'a str,
    order: &'a str,
    direction: &'a str,
    page_limit: u64,
}

/// One term of a page's order: the term qualified by the table, as the
/// order and the keyset write it, and the field a sort names it by.
struct ResolvedTerm<'a> {
    sql: &'a str,
    name: &'a str,
    desc: bool,
    nulls: bool,
    page_key: String,
}

pub(crate) struct PagePlan {
    pub(crate) statement: Statement,
    pub(crate) limit: usize,
    /// The statement that reads whether the after key's row exists, for a
    /// page that came back empty after a key, in an order by another
    /// column.
    pub(crate) key_exists: Option<Statement>,
}

/// An upsert's statements.
pub(crate) struct UpsertPlan {
    /// The read of the row that holds the input's key before the upsert,
    /// on a dialect whose upsert does not say whether it inserted; none
    /// when the input leaves a column of the key unset, which no row then
    /// holds.
    pub(crate) before: Option<Statement>,
    pub(crate) statement: Statement,
    /// Whether the update set a field: a row the statement did not return
    /// is then deleted, where one that set none was left as it was.
    pub(crate) sets: bool,
    /// The read of the row the key holds, for an upsert that left it as it
    /// was.
    pub(crate) held: Option<Statement>,
    /// The encrypted members the update sets, each to its value or null,
    /// which a second statement seals under the key of the row it updates
    /// (D89).
    pub(crate) sealing: Values,
}

/// An upsert of many rows (D89): its batches, in the inputs' order, each
/// as many rows as one statement binds the parameters of.
pub(crate) struct UpsertManyPlan<'a> {
    pub(crate) batches: Vec<UpsertBatch>,
    /// Whether the update sets a field: a row a statement did not return
    /// is then deleted, unless only if changed left it.
    pub(crate) sets: bool,
    /// The encrypted columns the update takes from each input, which a
    /// batched second statement seals under the key of each updated row (D89).
    pub(crate) sealing: Vec<&'a Column>,
    /// The unique key, and its columns in its fields' order, by whose
    /// values a returned row is matched to its input.
    pub(crate) key: &'a UniqueKey,
    pub(crate) key_columns: Vec<&'a Column>,
    /// Expression-key metadata when `key` is a unique index over an expression (D105).
    pub(crate) expr: Option<ParsedExpressionKey>,
}

/// Expression-key SQL metadata derived from `UniqueKey::held` (D105).
#[derive(Clone, Debug)]
pub(crate) struct ParsedExpressionKey {
    pub(crate) expr_sql: String,
    pub(crate) col_types: Option<Vec<String>>,
    pub(crate) eval_sql: String,
    pub(crate) rows_sql: String,
}

/// One parameter-bounded chunk of a batched encrypted-field reseal in `upsert_many`.
pub(crate) struct ResealChunk {
    pub(crate) statement: Statement,
    pub(crate) expected: Vec<(usize, String)>,
}

struct PendingReseal {
    idx: usize,
    key_bound: Bound,
    key_str: String,
    values: Vec<Option<String>>,
    bidx: Vec<Option<String>>,
    set: Vec<bool>,
}

/// One column in an insert tuple: either a domain column or a companion
/// `@blindIndex` column (`<col>_bidx`) (#661).
#[derive(Clone, Copy)]
enum InsertCol<'a> {
    Domain(&'a Column),
    BlindIndex(&'a Column),
}

impl<'a> InsertCol<'a> {
    fn sql_column(self) -> &'a str {
        match self {
            InsertCol::Domain(c) => c.column.as_str(),
            InsertCol::BlindIndex(c) => {
                c.blind_index_column.as_deref().unwrap_or(c.column.as_str())
            }
        }
    }

    fn unquoted(self) -> &'a str {
        self.sql_column().trim_matches('"')
    }
}

fn bidx_member(column: &Column) -> String {
    format!("__ss_bidx:{}", column.name)
}

/// A batch of an upsert of many rows.
pub(crate) struct UpsertBatch {
    /// The batch's inputs, by their index among the upsert's.
    pub(crate) inputs: Vec<usize>,
    /// Each input's value of the key as text (`key_text`), or none for one
    /// that leaves a column of it unset, whose key the database writes.
    pub(crate) keys: Vec<Option<String>>,
    /// Each input's cells of the key's columns, by which the rows the
    /// statements left are read back; none as for `keys`.
    pub(crate) key_cells: Vec<Option<Vec<Bound>>>,
    /// The read of the rows that hold the batch's keys, before its
    /// statements, on a dialect whose upsert does not say whether it
    /// inserted; none when no input sets the key.
    pub(crate) before: Option<Statement>,
    /// The statements, each with the inputs whose rows it writes, by their
    /// place in the batch: one on Postgres, one per set of columns the
    /// inputs set on a dialect whose VALUES take no DEFAULT.
    pub(crate) statements: Vec<(Statement, Vec<usize>)>,
}

/// The text a key column's value matches by: a UUID in base62, whichever
/// form it was written in, a string as it is, and any other value its JSON;
/// none for null.
pub(crate) fn key_text(column: &Column, value: &Value) -> Option<String> {
    match value {
        Value::Null => None,
        Value::String(text) if column.uuid => {
            Some(parse_uuid(text).map_or_else(|| text.clone(), uuid_to_base62))
        }
        Value::String(text) => Some(text.clone()),
        other => Some(other.to_string()),
    }
}

/// The text a row's value of a key matches by, its columns' `key_text`s
/// joined; none when one of them is null, which no unique index holds.
pub(crate) fn row_key_text(columns: &[&Column], row: &Values) -> Option<String> {
    let mut parts = Vec::with_capacity(columns.len());
    for column in columns {
        parts.push(key_text(
            column,
            row.get(&column.name).unwrap_or(&Value::Null),
        )?);
    }
    Some(parts.join("\u{1f}"))
}

/// The most parameters an upsert's update stamps beside its rows:
/// updatedAt and updatedBy (`sqlutil.UpsertStamps`).
const UPSERT_STAMPS: usize = 2;

/// What a write of a row through the core sets of its own.
struct CoreSets {
    /// The fields as the core reads them, by unquoted column.
    fields: Values,
    /// The own columns as the write binds them.
    columns: CoreColumns,
    /// The changes of lists, by schema field name (#814).
    list_ops: BTreeMap<String, ListOp>,
}

/// An upsert of a table that composes behaviors (D103, D116): the read of
/// whether a row holds the key, before the core's create or update.
pub(crate) struct CoreUpsertPlan {
    /// The read of the rows that hold the input's value of the key; none
    /// when the input leaves a column of the key unset, which no row then
    /// holds.
    pub(crate) held: Option<Statement>,
    /// Whether the update sets a field: one that sets none leaves a row
    /// that holds the key as it is (D105).
    pub(crate) sets: bool,
}

/// A parsed, normalized concurrent-safe delta on one UUID-list column (#814).
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct PlannedListOp {
    /// Wire member name in `Values` (`column.name`).
    pub(crate) name: String,
    /// Schema field name (`column.field`), used in error messages and `CoreUpdate`.
    pub(crate) field: String,
    /// Deduplicated base62 wire UUIDs to add, preserving first-seen order.
    pub(crate) add: Vec<String>,
    /// Deduplicated base62 wire UUIDs to remove, disjoint from `add`.
    pub(crate) remove: Vec<String>,
    /// Optional ceiling on resulting length when adding new entries.
    pub(crate) max: Option<usize>,
}

/// What a plain-table `update_one` runs (#814): either an `UPDATE ... RETURNING`
/// statement (possibly carrying concurrent-safe list deltas that need 0-row
/// disambiguation) or a read-only check when every field in the update is an
/// empty list delta.
pub(crate) enum UpdatePlan<'a> {
    /// Only empty list deltas were supplied: read the live row and check any
    /// version/fence expectations without running `UPDATE`.
    ReadOnly {
        read: Statement,
        expected_fences: Vec<(&'a Fence, &'a Column, i64)>,
    },
    /// Execute `statement`; if it returns 0 rows and `list_ops` is non-empty,
    /// disambiguate between missing row, fence conflict, `max` limit, and
    /// idempotent no-op.
    Execute {
        statement: Statement,
        list_ops: Vec<PlannedListOp>,
        only_list_ops: bool,
        expected_fences: Vec<(&'a Fence, &'a Column, i64)>,
    },
}

/// A delete's statements.
pub(crate) struct DeletePlan {
    pub(crate) statement: Statement,
    /// The statement that clears the history actor a hard delete of a
    /// versioned table set for its transaction (D17, D32).
    pub(crate) clear: Option<Statement>,
}

impl<'a> Plan<'a> {
    pub(crate) fn new(
        definition: &'a Definition,
        table: &'a Table,
        session: &'a Session<'a>,
    ) -> Result<Self, Error> {
        if let Some(reason) = &table.unsupported {
            return Err(Error::Definition(format!(
                "{} has no repository on {}: {reason}",
                table.name, definition.dialect
            )));
        }
        Ok(Self {
            definition,
            table,
            session,
        })
    }

    fn placeholder(&self, n: usize) -> Result<String, Error> {
        fill(&self.definition.clauses.placeholder, &[&n])
    }

    /// The acting user, hyphenated, or none: a caller whose subject is no
    /// UUID is no user an audit field can hold.
    fn user(&self) -> Option<String> {
        let user = self.session.user.as_deref()?;
        parse_uuid(user).map(|uuid| uuid.hyphenated().to_string())
    }

    pub(crate) fn require_user(&self) -> Result<String, Error> {
        self.user().ok_or(Error::NoUser)
    }

    /// Returns the active tenant id for `table` when `table.tenant_scoped` is
    /// true. Fails closed with [`Error::NoTenant`] if no tenant context is
    /// present (unless `!for_insert && self.session.system_bypass`). Inserts
    /// and upserts (`for_insert == true`) always require an explicit tenant
    /// context even under `system_bypass` (#923).
    pub(crate) fn require_tenant_id(
        &self,
        table: &Table,
        for_insert: bool,
    ) -> Result<Option<&str>, Error> {
        if !table.tenant_scoped {
            return Ok(None);
        }
        if let Some(tc) = &self.session.tenant {
            return Ok(Some(tc.tenant_id()));
        }
        if !for_insert && self.session.system_bypass {
            return Ok(None);
        }
        Err(Error::NoTenant(format!(
            "tenant context is required for {}",
            table.name
        )))
    }

    fn tenant_bound(&self, table: &Table, tenant_id: &str) -> Bound {
        let col = table.tenant_column_name();
        let marks = table
            .columns
            .iter()
            .find(|c| c.unquoted() == col || c.name == col)
            .map_or(Marks::TEXT, Marks::of);
        Bound {
            value: Value::String(tenant_id.to_owned()),
            marks,
        }
    }

    fn tenant_condition(
        &self,
        table: &Table,
        args: &mut Vec<Bound>,
    ) -> Result<Option<String>, Error> {
        let Some(tid) = self.require_tenant_id(table, false)? else {
            return Ok(None);
        };
        args.push(self.tenant_bound(table, tid));
        let idx = args.len();
        let cond = if !table.statements.tenant_condition.is_empty() {
            fill(&table.statements.tenant_condition, &[&idx])?
        } else {
            let col = table.tenant_column_name();
            let ph = self.placeholder(idx)?;
            format!("{}.\"{col}\" = {ph}", table.table)
        };
        Ok(Some(cond))
    }

    fn append_tenant_and(
        &self,
        table: &Table,
        sql: &mut String,
        args: &mut Vec<Bound>,
    ) -> Result<(), Error> {
        let Some(tid) = self.require_tenant_id(table, false)? else {
            return Ok(());
        };
        args.push(self.tenant_bound(table, tid));
        let idx = args.len();
        let clause = if !table.statements.tenant_and.is_empty() {
            fill(&table.statements.tenant_and, &[&idx])?
        } else {
            let col = table.tenant_column_name();
            let ph = self.placeholder(idx)?;
            format!(" AND \"{col}\" = {ph}")
        };
        sql.push_str(&clause);
        Ok(())
    }

    fn append_tenant_to_exists(
        &self,
        table: &Table,
        sql: &mut String,
        args: &mut Vec<Bound>,
    ) -> Result<(), Error> {
        let Some(tid) = self.require_tenant_id(table, false)? else {
            return Ok(());
        };
        args.push(self.tenant_bound(table, tid));
        let idx = args.len();
        let clause = if !table.statements.tenant_and.is_empty() {
            fill(&table.statements.tenant_and, &[&idx])?
        } else {
            let col = table.tenant_column_name();
            let ph = self.placeholder(idx)?;
            format!(" AND \"{col}\" = {ph}")
        };
        if let Some(prefix) = sql.strip_suffix(')') {
            let mut updated = String::with_capacity(sql.len() + clause.len());
            updated.push_str(prefix);
            updated.push_str(&clause);
            updated.push(')');
            *sql = updated;
        } else {
            sql.push_str(&clause);
        }
        Ok(())
    }

    fn unique_key_has_tenant_column(&self, table: &Table, key: &UniqueKey) -> bool {
        let col = table.tenant_column_name();
        let quoted = format!("(\"{col}\"");
        let bare = format!("({col},");
        key.rows.contains(&quoted) || key.rows.contains(&bare)
    }

    fn bind(&self, value: &Value, column: &Column, what: &str) -> Result<Bound, Error> {
        // A filter compares any JSON; only a write is a document.
        let checked = match &column.rich_text {
            Some(documents) if matches!(what, "create" | "update") => documents.check(value),
            _ => check(value, column),
        };
        checked.map_err(|err| {
            invalid(format!(
                "{}.{}: {what}: {err}",
                self.table.name, column.name
            ))
        })?;
        Ok(Bound {
            value: value.clone(),
            marks: Marks::of(column),
        })
    }

    /// Plans a `@manyToMany` join-table pair read for `owner_keys`, appending
    /// a `tenant_id` predicate when the join table is tenant-scoped (D107).
    pub(crate) fn join_pairs(
        &self,
        join: &super::ManyJoin,
        target: &Table,
        owner_keys: &[Value],
    ) -> Result<Statement, Error> {
        let mut args = Vec::with_capacity(owner_keys.len() + 1);
        let mut placeholders = Vec::with_capacity(owner_keys.len());
        for key in owner_keys {
            args.push(self.key(key)?);
            placeholders.push(self.placeholder(args.len())?);
        }
        let mut extra = String::new();
        if join.tenant_scoped {
            let scoped_table = if self.table.tenant_scoped {
                self.table
            } else {
                target
            };
            if let Some(tid) = self.require_tenant_id(scoped_table, false)? {
                args.push(self.tenant_bound(scoped_table, tid));
                let ph = self.placeholder(args.len())?;
                extra = format!(" AND {}.\"tenant_id\" = {ph}", join.table);
            }
        }
        let in_list = placeholders.join(", ");
        let sql = fill(&join.pairs, &[&in_list, &extra])?;
        Ok(Statement { sql, args })
    }

    /// One of a merge's statements with its arguments (D147): the key of
    /// the row merged away, the key of the row that stays, and, for one
    /// that takes it, the acting user in the form its column holds, null
    /// for none.
    pub(crate) fn merge_statement(
        &self,
        statement: &super::MergeStatement,
        from: &Value,
        into: &Value,
    ) -> Result<Statement, Error> {
        let mut args = vec![self.key(from)?, self.key(into)?];
        if let Some(actor) = &statement.actor {
            let marks = if actor == "uuid" {
                Marks {
                    uuid: true,
                    ..Marks::TEXT
                }
            } else {
                Marks::TEXT
            };
            args.push(Bound {
                value: self.user().map_or(Value::Null, Value::String),
                marks,
            });
        }
        Ok(Statement {
            sql: statement.sql.clone(),
            args,
        })
    }

    /// The acting user a merge that stamps a row deleted needs (D147).
    pub(crate) fn merge_user(&self) -> Result<String, Error> {
        self.require_user()
    }

    /// The read of a row of a merge's step the caller may not write
    /// (D156): one of the step's rows, those that reference `from`, that
    /// the conditions of a write of their table leave out. None for
    /// repositories opened for no caller, and for a table no audience or
    /// grant holds for the caller, whose rows it may all write.
    pub(crate) fn merge_reach(
        &self,
        reach: &super::MergeReach,
        from: &Value,
        into: &Value,
    ) -> Result<Option<Statement>, Error> {
        if self.session.access.is_none() {
            return Ok(None);
        }
        let table = self.definition.table(&reach.table)?;
        let mut args = vec![self.key(from)?];
        if reach.into {
            args.push(self.key(into)?);
        }
        let conditions = self.access_conditions(table, &mut args, true)?;
        if conditions.is_empty() {
            return Ok(None);
        }
        let c = &self.definition.clauses;
        let writable = fill(&c.group, &[&conditions.join(&c.and)])?;
        Ok(Some(Statement {
            sql: format!("{} AND NOT COALESCE({writable}, FALSE) LIMIT 1", reach.rows),
            args,
        }))
    }

    /// The statement that sets the history actor for a merge's
    /// transaction, whose steps delete a @versioned table's rows (D147).
    pub(crate) fn merge_history_actor(&self) -> Statement {
        Statement {
            sql: format!(
                "{}SELECT _history_actor FROM history_actor",
                self.definition.history_actor_cte
            ),
            args: vec![Bound {
                value: self.user().map_or(Value::Null, Value::String),
                marks: Marks::TEXT,
            }],
        }
    }

    pub(crate) fn key(&self, key: &Value) -> Result<Bound, Error> {
        if key.is_null() {
            return Err(invalid(format!(
                "{} is keyed by {}, not null",
                self.table.name, self.table.key
            )));
        }
        self.bind(key, self.table.key_column(), "key")
    }

    /// Whether the reads of `table` keep to a caller now (D156): an
    /// `@audience` table's, or any table's for a caller with grants or a
    /// share link with nobody signed in (#1360), when the repositories were
    /// opened for a caller.
    pub(crate) fn kept(&self, table: &Table) -> bool {
        self.session
            .access
            .as_ref()
            .is_some_and(|sees| table.audience.is_some() || sees.grants.is_some() || sees.is_link())
    }

    /// Whether the repositories were opened for a share link with nobody
    /// signed in (#1360), which writes no row whatever the lists say.
    pub(crate) fn for_link(&self) -> bool {
        self.session
            .access
            .as_ref()
            .is_some_and(AccessCaller::is_link)
            || self.session.caller.as_ref().is_some_and(Caller::is_link)
    }

    /// Refuses a write of the table that names the reserved id of every
    /// member ([`crate::share::MEMBERS_PRINCIPAL`], #1360) in a column of
    /// ids, among them a row's audience lists and its owner, or as the
    /// acting user its audit columns take: on a table where that id is
    /// everyone, whoever could write it could share a row with every
    /// member. The database refuses it too.
    pub(crate) fn refuse_members(&self, write: &Values) -> Result<(), Error> {
        if !self
            .table
            .audience
            .as_ref()
            .is_some_and(|audience| audience.members)
        {
            return Ok(());
        }
        let named = |value: &Value| {
            value
                .as_str()
                .is_some_and(crate::share::is_members_principal)
        };
        let listed = |value: Option<&Value>| match value {
            Some(Value::Array(ids)) => ids.iter().any(named),
            Some(value) => named(value),
            None => false,
        };
        let member = self
            .table
            .columns
            .iter()
            .filter(|column| column.uuid)
            .find(|column| match write.get(&column.name) {
                Some(Value::Object(delta)) => {
                    listed(delta.get("add")) || listed(delta.get("remove"))
                }
                value => listed(value),
            })
            .map(|column| column.name.as_str());
        if let Some(member) = member {
            return Err(invalid(format!(
                "{}.{member}: {} stands for every member and is no id to write",
                self.table.name,
                crate::share::MEMBERS_PRINCIPAL
            )));
        }
        if self
            .session
            .user
            .as_deref()
            .is_some_and(crate::share::is_members_principal)
        {
            return Err(invalid(format!(
                "{}: the acting user is the id that stands for every member",
                self.table.name
            )));
        }
        Ok(())
    }

    /// Whether `table` has no row for the repositories' caller whatever its
    /// rows say (#1360): a share link with nobody signed in reaches only
    /// tables whose audience has `links`, as a caller with grants reaches
    /// no table that no grant leads to.
    fn closed_to_link(&self, table: &Table) -> bool {
        self.session
            .access
            .as_ref()
            .is_some_and(AccessCaller::is_link)
            && !table
                .audience
                .as_ref()
                .is_some_and(|audience| audience.links)
    }

    /// The filter's conditions, each value appended to `args`, as the Go
    /// ORM's `conditions` writes them, then the conditions that keep the
    /// rows to what the repositories' caller sees (D156,
    /// [`Plan::access_conditions`]).
    fn conditions(
        &self,
        table: &Table,
        filter: Option<&Values>,
        args: &mut Vec<Bound>,
    ) -> Result<Vec<String>, Error> {
        self.conditions_for(table, filter, args, false)
    }

    /// The caller's access to `table`'s rows alone, of a read: what a read
    /// across tables holds each table's rows to (D188, #615).
    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    pub(crate) fn read_conditions(
        &self,
        table: &Table,
        args: &mut Vec<Bound>,
    ) -> Result<Vec<String>, Error> {
        let mut conditions = Vec::new();
        if let Some(cond) = self.tenant_condition(table, args)? {
            conditions.push(cond);
        }
        conditions.extend(self.access_conditions(table, args, false)?);
        Ok(conditions)
    }

    /// The filter's conditions, then the tenant and caller's access, of a
    /// read, or with `write` of a write.
    fn conditions_for(
        &self,
        table: &Table,
        filter: Option<&Values>,
        args: &mut Vec<Bound>,
        write: bool,
    ) -> Result<Vec<String>, Error> {
        let mut conditions = self.filter_conditions(table, filter, args, true)?;
        if let Some(cond) = self.tenant_condition(table, args)? {
            conditions.push(cond);
        }
        conditions.extend(self.access_conditions(table, args, write)?);
        Ok(conditions)
    }

    /// The conditions that keep a read, or with `write` a write, of `table`
    /// to what the caller sees (D156), as the TypeScript repositories'
    /// `accessConditions` writes them: an `@audience` table's audience
    /// ([`audience_conditions`]), and for a party or an agent run, the rows
    /// one of its grants reaches, its target and the rows its role's paths
    /// lead to it from. None for repositories opened for no caller, and on a
    /// table no audience holds for a caller with no grants. A table no grant
    /// reaches has no row for a caller with grants, and a table without
    /// `links` none for a share link with nobody signed in (#1360).
    fn access_conditions(
        &self,
        table: &Table,
        args: &mut Vec<Bound>,
        write: impl Into<AudienceNeed>,
    ) -> Result<Vec<String>, Error> {
        let Some(sees) = &self.session.access else {
            return Ok(Vec::new());
        };
        let c = &self.definition.clauses;
        if self.closed_to_link(table) {
            return Ok(vec![c.never.clone()]);
        }
        let mut out = Vec::new();
        if let Some(audience) = &table.audience {
            out.extend(audience_conditions(
                self.definition,
                audience,
                sees,
                args,
                write,
            )?);
        }
        let Some(grants) = &sees.grants else {
            return Ok(out);
        };
        let start = args.len();
        let mut branches = Vec::new();
        for grant in grants {
            if grant.target_type == table.name {
                let key = table.key_column();
                let target = Value::String(grant.target_id.clone());
                check(&target, key).map_err(|err| {
                    invalid(format!("{}.{}: grant target: {err}", table.name, key.name))
                })?;
                args.push(Bound {
                    value: target,
                    marks: Marks::of(key),
                });
                branches.push(fill(&c.eq, &[&key.qualified, &args.len()])?);
            }
            for path in grant.reaches.get(&table.name).into_iter().flatten() {
                // Every row of the table, whatever the other branches
                // bound.
                if path == "*" {
                    args.truncate(start);
                    return Ok(out);
                }
                let Some(filter) =
                    self.reach_filter(table, path, &grant.target_type, &grant.target_id)?
                else {
                    continue;
                };
                let inner = self.filter_conditions(table, Some(&filter), args, false)?;
                if !inner.is_empty() {
                    branches.push(fill(&c.group, &[&inner.join(&c.and)])?);
                }
            }
        }
        // No grant reaches a row of the table: none is there.
        out.push(if branches.is_empty() {
            "FALSE".to_owned()
        } else {
            fill(&c.group, &[&branches.join(&c.or)])?
        });
        Ok(out)
    }
}

/// Computes the SQL `WHERE` conditions and bound values (with placeholders
/// numbered from `offset + 1`) that restrict a read of `type_name` to rows the
/// session's caller may read (`@audience` and row access grants). Returns empty
/// vectors when the session carries no caller or `type_name` is not in
/// `definition`.
pub fn access_read_filter(
    definition: &Definition,
    session: &Session<'_>,
    type_name: &str,
    offset: usize,
) -> Result<(Vec<String>, Vec<Value>), Error> {
    access_filter(definition, session, type_name, offset, false)
}

/// [`access_read_filter`] of a read across a table as its command's caller
/// (#1260, the members Pool's pick chooses among): the rows the session's
/// caller may read, and for a session that carries none, those the caller
/// its behaviors run as may, a [`Session::caller`] or else the acting user.
/// Empty when that is no one: a job's and the system actor's read answers
/// every row, unless the session names a caller.
pub fn access_rows_filter(
    definition: &Definition,
    session: &Session<'_>,
    type_name: &str,
    offset: usize,
) -> Result<(Vec<String>, Vec<Value>), Error> {
    let Some(table) = definition.tables.iter().find(|t| t.name == type_name) else {
        return Ok((Vec::new(), Vec::new()));
    };
    let reads = Session {
        access: session.ranges(definition, table),
        ..session.clone()
    };
    access_filter(definition, &reads, type_name, offset, false)
}

/// [`access_read_filter`] of the rows the session's caller may write (#1360):
/// at the edit level of a table with levels, as an update of a row is held.
pub fn access_write_filter(
    definition: &Definition,
    session: &Session<'_>,
    type_name: &str,
    offset: usize,
) -> Result<(Vec<String>, Vec<Value>), Error> {
    access_filter(definition, session, type_name, offset, true)
}

fn access_filter(
    definition: &Definition,
    session: &Session<'_>,
    type_name: &str,
    offset: usize,
    write: bool,
) -> Result<(Vec<String>, Vec<Value>), Error> {
    if session.access.is_none() {
        return Ok((Vec::new(), Vec::new()));
    }
    let Some(table) = definition.tables.iter().find(|t| t.name == type_name) else {
        return Ok((Vec::new(), Vec::new()));
    };
    let plan = Plan {
        definition,
        table,
        session,
    };
    let mut args = vec![
        Bound {
            value: Value::Null,
            marks: Marks::TEXT,
        };
        offset
    ];
    let conditions = plan.access_conditions(table, &mut args, write)?;
    let mut values = Vec::with_capacity(args.len().saturating_sub(offset));
    for bound in args.into_iter().skip(offset) {
        let value = match bound.value {
            Value::String(ref text) if bound.marks.uuid => Value::String(
                crate::uuid62::parse_uuid(text)
                    .map(|u| u.to_string())
                    .unwrap_or_else(|| text.clone()),
            ),
            other => other,
        };
        values.push(value);
    }
    Ok((conditions, values))
}

impl<'a> Plan<'a> {
    /// The filter of a role's path from `table` to a grant's target (D156):
    /// `unit.contract` is `{"unit": {"contract": {<key>: {"eq": target}}}}`,
    /// each step a to-one or a one-to-many relation of the table it is on.
    /// None for a path that names no relation, or that ends at another
    /// table than the target's: it reaches no row.
    pub(crate) fn reach_filter(
        &self,
        table: &Table,
        path: &str,
        target_type: &str,
        target_id: &str,
    ) -> Result<Option<Values>, Error> {
        let steps: Vec<&str> = path.split('.').collect();
        let mut at = table;
        for step in &steps {
            let Some(next) = at.relation_target(step) else {
                return Ok(None);
            };
            let Ok(next) = self.definition.table(next) else {
                return Ok(None);
            };
            at = next;
        }
        if at.name != target_type {
            return Ok(None);
        }
        let mut eq = Map::new();
        eq.insert("eq".to_owned(), Value::String(target_id.to_owned()));
        let mut filter = Values::new();
        filter.insert(at.key.clone(), Value::Object(eq));
        for step in steps.iter().rev() {
            let mut outer = Values::new();
            outer.insert((*step).to_owned(), Value::Object(filter));
            filter = outer;
        }
        Ok(Some(filter))
    }

    /// The read of the live row whose key is `key` if the caller sees it,
    /// or with `write` may write it (D156), at a level on a table with some
    /// (#1324): what a write of a row checks first, so a row the caller may
    /// not write is not there. `include_deleted` reads a deleted row too,
    /// which a restore writes (#1360).
    pub(crate) fn reach(
        &self,
        key: &Value,
        write: impl Into<AudienceNeed>,
        include_deleted: bool,
    ) -> Result<Statement, Error> {
        let table = self.table;
        let column = table.key_column();
        let mut args = vec![self.key(key)?];
        let mut conditions = vec![fill(
            &self.definition.clauses.eq,
            &[&column.qualified, &args.len()],
        )?];
        if let Some(cond) = self.tenant_condition(table, &mut args)? {
            conditions.push(cond);
        }
        conditions.extend(self.access_conditions(table, &mut args, write)?);
        let where_ = self.live_where(self.where_of(&conditions), include_deleted);
        let s = &table.statements;
        let sql = fill(&s.find_one, &[&s.columns, &where_, &""])?;
        Ok(Statement { sql, args })
    }

    /// The read of the live row of `target`, the table this one inherits its
    /// audience from, whose key `key` is, as `member` holds it, if its
    /// audience admits the caller to `need`. The caller's grants say
    /// nothing here: what they reach is asked of the row written. None when
    /// no audience holds `target`'s rows, or the repositories were opened
    /// for no caller. A share link with nobody signed in writes nothing, so
    /// its writes are refused before they ask this.
    pub(crate) fn parent_reach(
        &self,
        target: &Table,
        member: &str,
        key: &Value,
        need: AudienceNeed,
    ) -> Result<Option<Statement>, Error> {
        let (Some(sees), Some(audience)) = (&self.session.access, &target.audience) else {
            return Ok(None);
        };
        let mut args = vec![self.bind(key, self.member(member)?, "key")?];
        let mut conditions = vec![fill(
            &self.definition.clauses.eq,
            &[&target.key_column().qualified, &1],
        )?];
        if let Some(cond) = self.tenant_condition(target, &mut args)? {
            conditions.push(cond);
        }
        conditions.extend(audience_conditions(
            self.definition,
            audience,
            sees,
            &mut args,
            need,
        )?);
        let s = &target.statements;
        if target.soft_delete {
            conditions.push(s.live_condition.clone());
        }
        let where_ = self.where_of(&conditions);
        let sql = fill(&s.find_one, &[&s.columns, &where_, &""])?;
        Ok(Some(Statement { sql, args }))
    }

    /// The column of `name`, a member the table's audience names.
    fn member(&self, name: &str) -> Result<&'a Column, Error> {
        self.table.column(name).ok_or_else(|| {
            Error::Definition(format!(
                "{}: its audience names {name}, which it has no column of",
                self.table.name
            ))
        })
    }

    /// The read of the live row whose key is `key` when it holds the value
    /// `change` gives each of `members`, as the database compares them, or,
    /// with `owner`, when that column names the caller. A list's delta may
    /// change it whatever it holds. `include_deleted` asks it of a deleted
    /// row too, which a restore changes (#1360).
    pub(crate) fn holds_values(
        &self,
        key: &Value,
        change: &Values,
        members: &[&str],
        owner: Option<&str>,
        include_deleted: bool,
    ) -> Result<Statement, Error> {
        let c = &self.definition.clauses;
        let mut args = vec![self.key(key)?];
        let mut same = Vec::with_capacity(members.len());
        for member in members {
            let column = self.member(member)?;
            let value = change.get(*member).unwrap_or(&Value::Null);
            if value.is_object() && (column.list || !(column.json || column.point)) {
                same.push("FALSE".to_owned());
                continue;
            }
            let held = if value.is_null() {
                c.null.clone()
            } else {
                args.push(self.bind(value, column, "update")?);
                self.placeholder(args.len())?
            };
            same.push(format!(
                "NOT ({})",
                fill(&c.changed, &[&column.qualified, &held])?
            ));
        }
        // With no member asked, only an owner has it.
        let mut held = if same.is_empty() {
            c.never.clone()
        } else {
            same.join(&c.and)
        };
        // A link its request carries makes nobody the owner (#1360).
        let ids = match (owner, &self.session.access) {
            (Some(_), Some(sees)) => sees.own_ids(),
            _ => Vec::new(),
        };
        if let (Some(owner), false) = (owner, ids.is_empty()) {
            let mut mine = Vec::with_capacity(ids.len());
            for id in ids {
                args.push(Bound {
                    value: Value::String(id),
                    marks: Marks {
                        uuid: true,
                        ..Marks::TEXT
                    },
                });
                mine.push(self.placeholder(args.len())?);
            }
            held = format!("({owner} IN ({}) OR ({held}))", mine.join(", "));
        }
        let mut conditions = vec![
            fill(&c.eq, &[&self.table.key_column().qualified, &1])?,
            held,
        ];
        if let Some(cond) = self.tenant_condition(self.table, &mut args)? {
            conditions.push(cond);
        }
        let where_ = self.live_where(self.where_of(&conditions), include_deleted);
        let s = &self.table.statements;
        let sql = fill(&s.find_one, &[&s.columns, &where_, &""])?;
        Ok(Statement { sql, args })
    }

    /// The statement that reads which of the keys name rows the caller may
    /// reach (D156), as [`Plan::reach`] reads one: the keys in one `IN`
    /// list, so a batch create checks the rows it made in one read.
    pub(crate) fn reach_many(&self, keys: &[Value], write: bool) -> Result<Statement, Error> {
        let table = self.table;
        let column = table.key_column();
        let mut args = Vec::with_capacity(keys.len());
        let mut placeholders = Vec::with_capacity(keys.len());
        for key in keys {
            args.push(self.key(key)?);
            placeholders.push(self.placeholder(args.len())?);
        }
        let mut conditions = vec![fill(
            &self.definition.clauses.in_,
            &[&column.qualified, &placeholders.join(", ")],
        )?];
        if let Some(cond) = self.tenant_condition(table, &mut args)? {
            conditions.push(cond);
        }
        conditions.extend(self.access_conditions(table, &mut args, write)?);
        let where_ = self.live_where(self.where_of(&conditions), false);
        let s = &table.statements;
        let sql = fill(&s.find_many, &[&s.columns, &where_, &"", &""])?;
        Ok(Statement { sql, args })
    }

    /// The conditions of a filter through the table's relations. Through a
    /// to-one relation (D90): the foreign key in the keys of the target's
    /// live rows its filter finds. Through a one-to-many relation (D156):
    /// the key in the keys its rows' foreign key holds, of the rows the
    /// filter finds, so a path to a row's members reaches through a list of
    /// them. Each holds the other table's rows to what the caller sees,
    /// unless `access` is false.
    fn relation_conditions(
        &self,
        table: &Table,
        filter: &Values,
        args: &mut Vec<Bound>,
        access: bool,
    ) -> Result<Vec<String>, Error> {
        let mut conditions = Vec::new();
        let inner_of = |target: &Table, through: &Values, args: &mut Vec<Bound>| {
            let mut inner = if access {
                self.conditions(target, Some(through), args)?
            } else {
                let mut inner = self.filter_conditions(target, Some(through), args, false)?;
                if let Some(cond) = self.tenant_condition(target, args)? {
                    inner.push(cond);
                }
                inner
            };
            if target.soft_delete {
                inner.push(target.statements.live_condition.clone());
            }
            Ok::<_, Error>(self.where_of(&inner))
        };
        for relation in &table.relations {
            let Some(Value::Object(through)) = filter.get(&relation.field) else {
                continue;
            };
            let target = self.definition.table(&relation.target)?;
            let where_ = inner_of(target, through, args)?;
            conditions.push(fill(&relation.probe, &[&where_])?);
        }
        for many in &table.many {
            let Some(Value::Object(through)) = filter.get(&many.name) else {
                continue;
            };
            let source = self.definition.table(&many.target)?;
            let where_ = inner_of(source, through, args)?;
            if let Some(join) = &many.join {
                conditions.push(fill(&join.probe, &[&where_])?);
            } else {
                let foreign = source.column(&many.column).ok_or_else(|| {
                    Error::Definition(format!(
                        "{}'s relation {} reads {}, which {} has no column of",
                        table.name, many.name, many.column, source.name
                    ))
                })?;
                conditions.push(format!(
                    "{} IN (SELECT {} FROM {}{where_})",
                    table.key_column().qualified,
                    foreign.qualified,
                    source.table,
                ));
            }
        }
        Ok(conditions)
    }

    /// The condition of the rows whose `column`, a list of ids, holds the id
    /// `value` (#735): a row rule's, under [`ROW_RULE_HOLDS`]. `$n =
    /// ANY(column)` on Postgres, an EXISTS over `json_each` on SQLite,
    /// whose list is a JSON array of the ids' text.
    fn holds_condition(
        &self,
        table: &Table,
        column: &Column,
        value: &Value,
        args: &mut Vec<Bound>,
    ) -> Result<String, Error> {
        let id = value
            .as_str()
            .and_then(parse_uuid)
            .filter(|_| column.list && column.uuid)
            .ok_or_else(|| {
                invalid(format!(
                    "{}.{}: a row rule's list holds a UUID, of a list of UUIDs",
                    table.name, column.name
                ))
            })?;
        args.push(Bound {
            value: Value::String(id.hyphenated().to_string()),
            marks: Marks {
                uuid: true,
                ..Marks::TEXT
            },
        });
        let n = self.placeholder(args.len())?;
        let q = &column.qualified;
        Ok(match self.definition.dialect {
            Dialect::Postgres => format!("{n} = ANY({q})"),
            Dialect::Sqlite => {
                format!("EXISTS (SELECT 1 FROM json_each({q}) WHERE json_each.value = {n})")
            }
        })
    }

    /// The condition of the rows where the caller holds a seat of the table's
    /// `Seats` behavior (#681, D104, D108): an `EXISTS` over the occupants
    /// sub-table, ORed with the seat's `fromField` column when configured.
    fn seat_condition(
        &self,
        table: &Table,
        filter: &Values,
        args: &mut Vec<Bound>,
    ) -> Result<Option<String>, Error> {
        let Some(value) = filter.get(ROW_RULE_SEAT).filter(|v| !v.is_null()) else {
            return Ok(None);
        };
        let c = &self.definition.clauses;
        let seats = table
            .seats
            .as_ref()
            .ok_or_else(|| invalid(format!("{} has no Seats behavior", table.name)))?;
        let obj = value
            .as_object()
            .ok_or_else(|| invalid(format!("{}: {ROW_RULE_SEAT} takes an object", table.name)))?;
        let seat_name = obj
            .get("seat")
            .and_then(Value::as_str)
            .ok_or_else(|| invalid(format!("{}: {ROW_RULE_SEAT}.seat takes text", table.name)))?;
        let subject = obj.get("subject").and_then(Value::as_str).ok_or_else(|| {
            invalid(format!(
                "{}: {ROW_RULE_SEAT}.subject takes text",
                table.name
            ))
        })?;
        let seat_def = seats
            .seats
            .get(seat_name)
            .ok_or_else(|| invalid(format!("{} has no Seats seat {seat_name:?}", table.name)))?;
        if subject.is_empty() {
            return Ok(Some("FALSE".to_owned()));
        }
        let canonical = canonical_subject(subject);
        args.push(Bound {
            value: Value::String(seat_name.to_owned()),
            marks: Marks::TEXT,
        });
        let seat_param = self.placeholder(args.len())?;
        args.push(Bound {
            value: Value::String(canonical.clone()),
            marks: Marks::TEXT,
        });
        let subject_param = self.placeholder(args.len())?;
        let exists = format!(
            "EXISTS (SELECT 1 FROM {} WHERE {} = {} AND {} = {seat_param} AND {} = {subject_param})",
            seats.table,
            seats.row_column,
            table.key_column().qualified,
            seats.seat_column,
            seats.subject_column,
        );
        let mut branches = vec![exists];
        if let Some(from_field) = seat_def.from_field.as_deref().filter(|f| !f.is_empty()) {
            if let Some(from_col) = table.column(from_field) {
                if from_col.uuid {
                    if let Some(id) = parse_uuid(subject) {
                        args.push(Bound {
                            value: Value::String(id.hyphenated().to_string()),
                            marks: Marks::of(from_col),
                        });
                        branches.push(fill(&c.eq, &[&from_col.qualified, &args.len()])?);
                    }
                } else {
                    args.push(Bound {
                        value: Value::String(canonical.clone()),
                        marks: Marks::of(from_col),
                    });
                    branches.push(fill(&c.eq, &[&from_col.qualified, &args.len()])?);
                    if canonical != subject {
                        args.push(Bound {
                            value: Value::String(subject.to_owned()),
                            marks: Marks::of(from_col),
                        });
                        branches.push(fill(&c.eq, &[&from_col.qualified, &args.len()])?);
                    }
                }
            }
        }
        if branches.len() == 1 {
            Ok(Some(branches.pop().unwrap_or_default()))
        } else {
            Ok(Some(fill(&c.group, &[&branches.join(&c.or)])?))
        }
    }

    /// The filter's conditions alone. A filter through a relation holds
    /// the target's rows to what the caller sees too, unless `access` is
    /// false, as a grant's path is: its steps are the role's to name.
    /// Builds the `IN (...)` predicate over `column.blind_index_qualified` for
    /// one or more plaintext filter values across every key in the keyring.
    fn blind_index_in_condition(
        &self,
        column: &Column,
        bidx_q: &str,
        values: &[&Value],
        op: &str,
        args: &mut Vec<Bound>,
    ) -> Result<String, Error> {
        let mut placeholders = Vec::new();
        for v in values {
            for token in self.blind_index_tokens_all(column, v, op)? {
                args.push(Bound {
                    value: Value::String(token),
                    marks: Marks::TEXT,
                });
                placeholders.push(self.placeholder(args.len())?);
            }
        }
        fill(
            &self.definition.clauses.in_,
            &[&bidx_q, &placeholders.join(", ")],
        )
    }

    fn in_filter_condition(
        &self,
        table: &Table,
        column: &Column,
        op: &str,
        value: &Value,
        json: Option<&super::JsonClauses>,
        args: &mut Vec<Bound>,
    ) -> Result<Option<String>, Error> {
        let Value::Array(values) = value else {
            return Err(invalid(format!(
                "{}.{}: {op} takes a list",
                table.name, column.name
            )));
        };
        if values.is_empty() {
            return Ok(None);
        }
        if op == "in" {
            if let Some(bidx_q) = column.blind_index_qualified.as_deref() {
                let refs: Vec<&Value> = values.iter().collect();
                return Ok(Some(
                    self.blind_index_in_condition(column, bidx_q, &refs, op, args)?,
                ));
            }
        }
        let mut placeholders = Vec::with_capacity(values.len());
        for value in values {
            check(value, column)
                .map_err(|err| invalid(format!("{}.{}: {op}: {err}", table.name, column.name)))?;
            args.push(Bound {
                value: value.clone(),
                marks: Marks::of(column),
            });
            let n = args.len();
            placeholders.push(match json {
                Some(json) => fill(&json.value, &[&n])?,
                None => self.placeholder(n)?,
            });
        }
        let c = &self.definition.clauses;
        let clause = match (op == "in", json) {
            (true, Some(json)) => &json.in_,
            (false, Some(json)) => &json.none_of,
            (true, None) => &c.in_,
            (false, None) => &c.none_of,
        };
        Ok(Some(fill(
            clause,
            &[&column.qualified, &placeholders.join(", ")],
        )?))
    }

    fn filter_conditions(
        &self,
        table: &Table,
        filter: Option<&Values>,
        args: &mut Vec<Bound>,
        access: bool,
    ) -> Result<Vec<String>, Error> {
        let Some(filter) = filter else {
            return Ok(Vec::new());
        };
        let c = &self.definition.clauses;
        let mut conditions = Vec::new();
        self.known(table, filter)?;
        let ordered = table
            .columns
            .iter()
            .filter(|column| column.relation.is_none())
            .chain(
                table
                    .columns
                    .iter()
                    .filter(|column| column.relation.is_some()),
            );
        for column in ordered {
            let Some(Value::Object(member)) = filter.get(&column.name) else {
                continue;
            };
            let q = &column.qualified;
            // A row rule's list of ids (#735): no column's filter knows the
            // operation, so no request's filter can name it.
            if let Some(value) = member.get(ROW_RULE_HOLDS) {
                conditions.push(self.holds_condition(table, column, value, args)?);
            }
            for (op, _) in member {
                if op == ROW_RULE_HOLDS {
                    continue;
                }
                if !column.filter.iter().any(|known| known == op) {
                    return Err(invalid(format!(
                        "{}.{} filters by {}, not {op}",
                        table.name,
                        column.name,
                        column.filter.join(", ")
                    )));
                }
            }
            let push = |value: &Value, what: &str, args: &mut Vec<Bound>| -> Result<usize, Error> {
                check(value, column).map_err(|err| {
                    invalid(format!("{}.{}: {what}: {err}", table.name, column.name))
                })?;
                args.push(Bound {
                    value: value.clone(),
                    marks: Marks::of(column),
                });
                Ok(args.len())
            };
            // A JSON column compares JSON values, by the dialect's own
            // conditions where its column holds text (D116).
            let json = if column.json {
                self.definition.json_clauses.as_ref()
            } else {
                None
            };
            for op in &column.filter {
                let Some(value) = member.get(op).filter(|value| !value.is_null()) else {
                    continue;
                };
                match op.as_str() {
                    "contains" | "overlaps" => {
                        let Value::Array(_) = value else {
                            return Err(invalid(format!(
                                "{}.{}: {op} takes a list",
                                table.name, column.name
                            )));
                        };
                        let clause = if op == "contains" {
                            &c.list_contains
                        } else {
                            &c.list_overlaps
                        };
                        if clause.is_empty() {
                            return Err(Error::Definition(format!(
                                "{}.{}: this definition holds no clause for {op}: build it again",
                                table.name, column.name
                            )));
                        }
                        let n = push(value, op, args)?;
                        conditions.push(fill(clause, &[q, &n])?);
                    }
                    "eq" if column.blind_index_qualified.is_some() => {
                        let bidx_q = column.blind_index_qualified.as_deref().unwrap();
                        conditions.push(self.blind_index_in_condition(
                            column,
                            bidx_q,
                            &[value],
                            op,
                            args,
                        )?);
                    }
                    "eq" if column.list => {
                        let Value::Array(_) = value else {
                            return Err(invalid(format!(
                                "{}.{}: eq takes a list",
                                table.name, column.name
                            )));
                        };
                        if c.list_eq.is_empty() {
                            return Err(Error::Definition(format!(
                                "{}.{}: this definition holds no clause for eq: build it again",
                                table.name, column.name
                            )));
                        }
                        let n = push(value, op, args)?;
                        conditions.push(fill(&c.list_eq, &[q, &n])?);
                    }
                    "eq" | "ne" | "gt" | "gte" | "lt" | "lte" => {
                        let clause = match (op.as_str(), json) {
                            ("eq", Some(json)) => &json.eq,
                            ("ne", Some(json)) => &json.ne,
                            ("eq", None) => &c.eq,
                            ("ne", None) => &c.ne,
                            ("gt", _) => &c.gt,
                            ("gte", _) => &c.gte,
                            ("lt", _) => &c.lt,
                            _ => &c.lte,
                        };
                        let n = push(value, op, args)?;
                        conditions.push(fill(clause, &[q, &n])?);
                    }
                    "ilike" => {
                        let Value::String(text) = value else {
                            return Err(invalid(format!(
                                "{}.{}: ilike takes text",
                                table.name, column.name
                            )));
                        };
                        args.push(Bound {
                            value: Value::String(format!("%{text}%")),
                            marks: Marks::TEXT,
                        });
                        conditions.push(fill(&c.ilike, &[q, &args.len()])?);
                    }
                    "in" | "notIn" => {
                        if let Some(cond) =
                            self.in_filter_condition(table, column, op, value, json, args)?
                        {
                            conditions.push(cond);
                        }
                    }
                    "between" => {
                        let bounds = match value {
                            Value::Array(bounds) if bounds.len() == 2 => bounds,
                            _ => {
                                return Err(invalid(format!(
                                    "{}.{}: between takes [min, max]",
                                    table.name, column.name
                                )))
                            }
                        };
                        let n = push(&bounds[0], op, args)?;
                        conditions.push(fill(&c.gte, &[q, &n])?);
                        let n = push(&bounds[1], op, args)?;
                        conditions.push(fill(&c.lte, &[q, &n])?);
                    }
                    "isNull" => {
                        let clause = if value.as_bool() == Some(true) {
                            &c.is_null
                        } else {
                            &c.is_not_null
                        };
                        conditions.push(fill(clause, &[q])?);
                    }
                    other => {
                        return Err(Error::Definition(format!(
                            "{}.{} filters by {other}, which the repositories do not write",
                            table.name, column.name
                        )))
                    }
                }
            }
        }
        conditions.extend(self.relation_conditions(table, filter, args, access)?);
        for reference in &table.referenced_by {
            let Some(Value::Object(probe)) = filter.get(&reference.filter) else {
                continue;
            };
            // The probe asks of rows no condition holds to the caller, and a
            // share link with nobody signed in is told of none (#1360).
            if access
                && self
                    .session
                    .access
                    .as_ref()
                    .is_some_and(AccessCaller::is_link)
            {
                conditions.push(c.never.clone());
                continue;
            }
            let mut text = reference.probe.clone();
            if probe.get("includeDeleted").and_then(Value::as_bool) != Some(true) {
                text.push_str(&reference.live);
            }
            let clause = if probe.get("exists").and_then(Value::as_bool) == Some(true) {
                &c.exists
            } else {
                &c.not_exists
            };
            conditions.push(fill(clause, &[&text])?);
        }
        if let (Some(search), Some(Value::String(text))) = (&table.search, filter.get("searchText"))
        {
            let mut words = Vec::new();
            for term in terms(text) {
                args.push(Bound {
                    value: Value::String(like_pattern(&term)),
                    marks: Marks::TEXT,
                });
                words.push(fill(&c.search, &[search, &args.len()])?);
            }
            if let Some(probe) = &table.search_probe {
                if !words.is_empty() {
                    conditions.push(fill(probe, &[&self.where_of(&words)])?);
                }
            } else {
                conditions.extend(words);
            }
        }
        // A row rule's seat of the table's Seats behavior (D104, D108).
        conditions.extend(self.seat_condition(table, filter, args)?);
        conditions.extend(self.not_condition(table, filter, args, access)?);
        // allOf's filters' conditions are the filter's own, ANDed (D99).
        if let Some(Value::Array(all)) = filter.get("allOf") {
            for each in all {
                conditions.extend(self.filter_conditions(table, each.as_object(), args, access)?);
            }
        }
        // anyOf ORs filters of the table (D90), each one's conditions
        // ANDed. A filter of no condition keeps every row, and so does the
        // whole, whose parameters then go too; it is the last condition, so
        // no placeholder follows theirs.
        if let Some(Value::Array(any)) = filter.get("anyOf") {
            if !any.is_empty() {
                let start = args.len();
                let mut branches = Vec::new();
                let mut every = false;
                for branch in any {
                    let inner = self.filter_conditions(table, branch.as_object(), args, access)?;
                    if inner.is_empty() {
                        every = true;
                        continue;
                    }
                    branches.push(fill(&c.group, &[&inner.join(&c.and)])?);
                }
                if every {
                    args.truncate(start);
                } else {
                    conditions.push(fill(&c.group, &[&branches.join(&c.or)])?);
                }
            }
        }
        Ok(conditions)
    }

    /// The condition of a filter's `not` (#811), none without one: the
    /// rows `not` does not find, each row its conditions do not all hold
    /// on, one on which they compare a null among them. A filter of no
    /// condition finds every row, so its `not` keeps none.
    fn not_condition(
        &self,
        table: &Table,
        filter: &Values,
        args: &mut Vec<Bound>,
        access: bool,
    ) -> Result<Option<String>, Error> {
        let Some(Value::Object(not)) = filter.get("not") else {
            return Ok(None);
        };
        let inner = self.filter_conditions(table, Some(not), args, access)?;
        if inner.is_empty() {
            return Ok(Some("FALSE".to_owned()));
        }
        let c = &self.definition.clauses;
        Ok(Some(format!(
            "NOT COALESCE({}, FALSE)",
            fill(&c.group, &[&inner.join(&c.and)])?
        )))
    }

    /// Refuses a member of `filter` the table's filter has none of: a
    /// condition dropped in silence would read rows the caller left out.
    fn known(&self, table: &Table, filter: &Values) -> Result<(), Error> {
        for (member, value) in filter {
            if value.is_null() {
                continue;
            }
            let known = matches!(member.as_str(), "allOf" | "anyOf")
                || (member == "not" && value.is_object())
                || (member == ROW_RULE_SEAT && table.seats.is_some())
                || (member == "searchText" && table.search.is_some())
                || table
                    .column(member)
                    .is_some_and(|column| !column.filter.is_empty())
                // A row rule's list of ids (#735), under its operation alone.
                || table.column(member).is_some_and(|column| {
                    column.list
                        && column.uuid
                        && value
                            .as_object()
                            .is_some_and(|ops| ops.keys().all(|op| op == ROW_RULE_HOLDS))
                })
                || table.relations.iter().any(|r| &r.field == member)
                || table.many.iter().any(|m| &m.name == member)
                || table.referenced_by.iter().any(|r| &r.filter == member);
            if !known {
                return Err(invalid(format!("{} has no filter by {member}", table.name)));
            }
        }
        Ok(())
    }

    fn where_of(&self, conditions: &[String]) -> String {
        if conditions.is_empty() {
            return String::new();
        }
        let c = &self.definition.clauses;
        format!("{}{}", c.where_, conditions.join(&c.and))
    }

    /// The WHERE of a filter, then the soft-delete condition unless
    /// deleted rows are asked for, as Go's FindMany writes it.
    fn live_where(&self, where_: String, include_deleted: bool) -> String {
        self.live_where_qualified(where_, include_deleted, false)
    }

    fn live_where_qualified(
        &self,
        where_: String,
        include_deleted: bool,
        qualified: bool,
    ) -> String {
        let s = &self.table.statements;
        if !self.table.soft_delete || include_deleted {
            where_
        } else if qualified {
            let c = &self.definition.clauses;
            if where_.is_empty() {
                format!("{}{}", c.where_, s.live_condition)
            } else {
                format!("{where_}{}{}", c.and, s.live_condition)
            }
        } else if where_.is_empty() {
            s.live_where.clone()
        } else {
            where_ + &s.live
        }
    }

    /// The condition of a list of deleted rows (#1360); a table that keeps
    /// none of its own has none for `method` to read.
    pub(crate) fn deleted_condition(&self, method: &str) -> Result<&'a str, Error> {
        let table = self.table;
        let condition = table.statements.deleted_condition.as_str();
        if !condition.is_empty() {
            return Ok(condition);
        }
        if table.audit("deletedAt").is_some() {
            return Err(Error::Definition(format!(
                "{} holds no statement for {method}; regenerate the types crate",
                table.name
            )));
        }
        Err(invalid(format!(
            "{} keeps no deleted rows of its own, so it has none for {method}",
            table.name
        )))
    }

    /// The WHERE of a filter, then what the options say of deleted rows:
    /// the live rows alone, the deleted ones alone, or both.
    fn read_where(
        &self,
        where_: String,
        options: &FindOptions,
        qualified: bool,
    ) -> Result<String, Error> {
        if !options.deleted_only {
            return Ok(self.live_where_qualified(where_, options.include_deleted, qualified));
        }
        let c = &self.definition.clauses;
        let lead = if where_.is_empty() { &c.where_ } else { &c.and };
        Ok(format!(
            "{where_}{lead}{}",
            self.deleted_condition("deleted_only")?
        ))
    }

    /// The order of a read, that of a list of deleted rows that names none
    /// the last deleted first (#1360).
    fn read_order(&self, options: &FindOptions) -> Result<(String, String), Error> {
        if !options.deleted_only || !options.order_by.is_empty() {
            return self.order_by_plan(&options.order_by);
        }
        self.deleted_condition("deleted_only")?;
        let deleted_at = self.audit_column("deletedAt")?;
        self.order_by_plan(&[
            OrderBy {
                field: deleted_at.name.clone(),
                desc: true,
            },
            OrderBy {
                field: self.table.key.clone(),
                desc: true,
            },
        ])
    }

    /// The table's stamp `role`, which its statements say it has.
    fn audit_column(&self, role: &str) -> Result<&'a Column, Error> {
        let table = self.table;
        table
            .audit(role)
            .ok_or_else(|| Error::Definition(format!("{} has no column {role}", table.name)))
    }

    fn order_by_plan(&self, order_by: &[OrderBy]) -> Result<(String, String), Error> {
        if order_by.is_empty() {
            return Ok((String::new(), String::new()));
        }
        let c = &self.definition.clauses;
        let mut aliases: BTreeMap<String, String> = BTreeMap::new();
        let mut joins: Vec<String> = Vec::new();
        let mut terms = Vec::with_capacity(order_by.len());
        for order in order_by {
            let direction = if order.desc { "DESC" } else { "ASC" };
            if !order.field.contains('.') {
                let column = self
                    .table
                    .column(&order.field)
                    .filter(|column| column.relation.is_none() && !column.encrypted)
                    .ok_or_else(|| {
                        invalid(format!(
                            "{} orders by its columns, not {}",
                            self.table.name, order.field
                        ))
                    })?;
                terms.push(fill(&c.order_term, &[&column.qualified, &direction])?);
                continue;
            }
            let parts: Vec<&str> = order.field.split('.').collect();
            let mut cur = self.table;
            let mut parent_alias = cur.table.clone();
            let mut path = String::new();
            for (i, seg) in parts[..parts.len() - 1].iter().enumerate() {
                let relation = cur
                    .relations
                    .iter()
                    .find(|rel| rel.field == *seg)
                    .ok_or_else(|| {
                        invalid(format!(
                            "{} has no to-one relation {} in order_by {}",
                            cur.name, seg, order.field
                        ))
                    })?;
                let fk_col = cur
                    .columns
                    .iter()
                    .find(|col| col.field == relation.field && col.relation.is_some())
                    .ok_or_else(|| {
                        invalid(format!(
                            "{} has no foreign key column for relation {}",
                            cur.name, relation.field
                        ))
                    })?;
                let target = self.definition.table(&relation.target)?;
                if path.is_empty() {
                    path.push_str(seg);
                } else {
                    path.push('.');
                    path.push_str(seg);
                }
                let alias = if let Some(existing) = aliases.get(&path) {
                    existing.clone()
                } else {
                    let alias = format!("_ord_{}", joins.len());
                    aliases.insert(path.clone(), alias.clone());
                    let target_key = target.key_column().column.trim_matches('"');
                    let left_ref = if i == 0 {
                        fk_col.qualified.clone()
                    } else {
                        format!("{parent_alias}.\"{}\"", fk_col.column.trim_matches('"'))
                    };
                    let mut on = format!("{left_ref} = {alias}.\"{target_key}\"");
                    if target.soft_delete {
                        if let Some(del) = target.audit("deletedAt") {
                            let del_col = del.column.trim_matches('"');
                            on.push_str(&format!(" AND {alias}.\"{del_col}\" IS NULL"));
                        }
                    }
                    joins.push(format!(" LEFT JOIN {} AS {alias} ON {on}", target.table));
                    alias
                };
                cur = target;
                parent_alias = alias;
            }
            let leaf_name = parts[parts.len() - 1];
            let leaf = cur
                .column(leaf_name)
                .filter(|col| col.relation.is_none() && !col.encrypted)
                .ok_or_else(|| {
                    invalid(format!(
                        "{} orders by its columns, not {}",
                        cur.name, order.field
                    ))
                })?;
            let leaf_ref = format!("{parent_alias}.\"{}\"", leaf.column.trim_matches('"'));
            terms.push(fill(&c.order_term, &[&leaf_ref, &direction])?);
        }
        Ok((
            joins.concat(),
            format!("{}{}", c.order_by, terms.join(", ")),
        ))
    }

    fn order_by(&self, order_by: &[OrderBy]) -> Result<String, Error> {
        Ok(self.order_by_plan(order_by)?.1)
    }

    pub(crate) fn find_one(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Statement, Error> {
        let mut args = Vec::new();
        let conditions = self.conditions(self.table, filter, &mut args)?;
        let (joins, order) = self.read_order(options)?;
        let has_joins = !joins.is_empty();
        let where_ = self.read_where(self.where_of(&conditions), options, has_joins)?;
        let s = &self.table.statements;
        let columns = if has_joins {
            &s.qualified_columns
        } else {
            &s.columns
        };
        let from_tail = format!("{joins}{where_}");
        let sql = fill(&s.find_one, &[columns, &from_tail, &order])?;
        Ok(Statement { sql, args })
    }

    /// `find_many`'s count, unless the options skip it, and its read, in
    /// the order the Go ORM runs them.
    pub(crate) fn find_many(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<(Option<Statement>, Statement), Error> {
        let mut args = Vec::new();
        let conditions = self.conditions(self.table, filter, &mut args)?;
        let (joins, order) = self.read_order(options)?;
        let has_joins = !joins.is_empty();
        let where_ = self.read_where(self.where_of(&conditions), options, has_joins)?;
        let c = &self.definition.clauses;
        let limit = options
            .limit
            .filter(|limit| *limit > 0)
            .unwrap_or(self.definition.default_limit);
        let mut limit_offset = fill(&c.limit, &[&limit])?;
        if let Some(offset) = options.offset.filter(|offset| *offset > 0) {
            limit_offset.push_str(&fill(&c.offset, &[&offset])?);
        }
        let s = &self.table.statements;
        let count = if options.skip_count {
            None
        } else {
            Some(Statement {
                sql: fill(&s.count, &[&where_])?,
                args: args.clone(),
            })
        };
        let from_tail = format!("{joins}{where_}");
        let sql = fill(
            &s.find_many,
            &[&s.qualified_columns, &from_tail, &order, &limit_offset],
        )?;
        Ok((count, Statement { sql, args }))
    }

    /// The terms the order of a page that names no sort starts with, before
    /// the key, which the keyset appends.
    fn unsorted_order(&self, options: &PageOptions) -> Result<Vec<ResolvedTerm<'a>>, Error> {
        let table = self.table;
        // A page of deleted rows reads the last deleted first (#1360). Every
        // row it reads holds a deletedAt, so the order needs no place for
        // nulls.
        if last_deleted_first(options) {
            self.deleted_condition("deleted_only")?;
            let deleted_at = self.audit_column("deletedAt")?;
            return Ok(vec![ResolvedTerm {
                sql: &deleted_at.qualified,
                name: &deleted_at.name,
                desc: true,
                nulls: false,
                page_key: fill(&self.definition.clauses.page_key, &[&deleted_at.column])?,
            }]);
        }
        // The rows of a table that composes Ordered read in the order a
        // person set (#1316), where any other table's read by the key.
        Ok(table
            .table_order
            .iter()
            .map(|term| ResolvedTerm {
                sql: &term.sql,
                name: "",
                desc: options.desc,
                nulls: term.nulls,
                page_key: term.page_key.clone(),
            })
            .collect())
    }

    /// The condition that keeps a page to the live rows, or to the deleted
    /// ones (#1360).
    fn page_rows(&self, options: &PageOptions) -> Result<Option<String>, Error> {
        if options.deleted_only {
            return Ok(Some(self.deleted_condition("deleted_only")?.to_owned()));
        }
        let live = self.table.soft_delete && !options.include_deleted;
        Ok(live.then(|| self.table.statements.live_condition.clone()))
    }

    pub(crate) fn find_page(
        &self,
        filter: Option<&Values>,
        options: &PageOptions,
    ) -> Result<PagePlan, Error> {
        let table = self.table;
        let limit = options
            .limit
            .filter(|limit| *limit > 0)
            .unwrap_or(self.definition.default_limit);
        let s = &table.statements;
        let c = &self.definition.clauses;
        let by_deleted_at = last_deleted_first(options);
        let raw_sorts = page_sorts(table, options);
        let mut resolved = if raw_sorts.is_empty() {
            self.unsorted_order(options)?
        } else {
            Vec::new()
        };
        let mut key_index = None;
        for (i, (field, desc)) in raw_sorts.into_iter().enumerate() {
            let column = table
                .columns
                .iter()
                .find(|column| column.name == field && (column.key || column.sortable))
                .ok_or_else(|| {
                    let mut fields = vec![table.key.as_str()];
                    fields.extend(
                        table
                            .columns
                            .iter()
                            .filter(|column| column.sortable && !column.key)
                            .map(|column| column.name.as_str()),
                    );
                    invalid(format!(
                        "{} sorts by {}, not {field}",
                        table.name,
                        fields.join(", ")
                    ))
                })?;
            if resolved
                .iter()
                .any(|seen: &ResolvedTerm<'_>| seen.name == column.name)
            {
                return Err(invalid(format!(
                    "{} sort repeats field {field}",
                    table.name
                )));
            }
            if column.key {
                key_index = Some(i);
            }
            let nulls = !column.key && !column.required;
            let page_key = fill(&c.page_key, &[&column.column])?;
            resolved.push(ResolvedTerm {
                sql: &column.qualified,
                name: &column.name,
                desc,
                nulls,
                page_key,
            });
        }
        let primary = &resolved[0];
        let has_key = key_index.is_some();
        let first_is_key = key_index == Some(0);
        let mut args = Vec::new();
        let mut conditions = self.conditions(table, filter, &mut args)?;
        conditions.extend(self.page_rows(options)?);
        let (comparison, direction) = if primary.desc {
            ("<", "DESC")
        } else {
            (">", "ASC")
        };
        let mut key_exists = None;
        let mut use_nulls_union = false;
        let mut after_placeholder = String::new();
        let mut after_key_clause = String::new();
        let mut page_key_tenant = String::new();
        if let Some(after) = options.after.as_ref().filter(|after| !after.is_null()) {
            let key = table.key_column();
            let held = match after {
                Value::String(text) if key.uuid => parse_uuid(text).is_some(),
                Value::String(text) => !text.is_empty(),
                Value::Number(_) => true,
                _ => false,
            };
            if !held {
                return Err(Error::PageKey(format!(
                    "the {} key holds no {}",
                    table.name, table.key
                )));
            }
            let bound = self.bind(after, key, "page key")?;
            args.push(bound.clone());
            let placeholder = self.placeholder(args.len())?;
            let after_key = fill(&s.page_after_key, &[&comparison, &placeholder])?;
            if first_is_key {
                conditions.push(after_key);
            } else if resolved.len() == 1 {
                if primary.nulls && s.page_after_nulls.starts_with("WITH ") {
                    use_nulls_union = true;
                    after_placeholder = placeholder;
                    after_key_clause = after_key;
                    page_key_tenant = self.page_key_tenant_clause(table, &mut args)?;
                } else {
                    // The key's row gives the sort field's value. After a null
                    // come the nulls past the key; after a value, every null
                    // and the values past it.
                    let mut after_value = fill(
                        &s.page_after,
                        &[
                            &primary.sql,
                            &comparison,
                            &primary.page_key,
                            &placeholder,
                            &placeholder,
                        ],
                    )?;
                    if primary.nulls {
                        after_value = fill(
                            &s.page_after_nulls,
                            &[
                                &primary.page_key,
                                &placeholder,
                                &primary.sql,
                                &after_key,
                                &primary.sql,
                                &after_value,
                            ],
                        )?;
                    }
                    conditions.push(after_value);
                }
                // A key whose row no longer exists places no row: only
                // then is the page empty without being the last.
                key_exists = Some(self.page_key_exists_statement(table, bound, by_deleted_at)?);
            } else {
                let pk_page_key = fill(&c.page_key, &[&key.column])?;
                let last_desc = resolved.last().is_some_and(|term| term.desc);
                let mut keyset_terms: Vec<(&str, &str, bool, bool)> = match key_index {
                    Some(idx) => resolved[..=idx]
                        .iter()
                        .map(|t| (t.sql, t.page_key.as_str(), t.nulls, t.desc))
                        .collect(),
                    None => {
                        let mut v: Vec<(&str, &str, bool, bool)> = resolved
                            .iter()
                            .map(|t| (t.sql, t.page_key.as_str(), t.nulls, t.desc))
                            .collect();
                        v.push((
                            key.qualified.as_str(),
                            pk_page_key.as_str(),
                            false,
                            last_desc,
                        ));
                        v
                    }
                };
                let mut branches = Vec::with_capacity(keyset_terms.len());
                let mut prefixes = Vec::with_capacity(keyset_terms.len());
                let count = keyset_terms.len();
                for (i, (col_sql, key_sql, nulls, desc)) in keyset_terms.drain(..).enumerate() {
                    let op = if desc { "<" } else { ">" };
                    let (after_term, eq_term) = if nulls {
                        (
                            format!(
                                "(({key_sql} IS NOT NULL AND {col_sql} IS NULL) OR ({col_sql} IS NOT NULL AND {key_sql} IS NOT NULL AND {col_sql} {op} {key_sql}))"
                            ),
                            format!(
                                "(({col_sql} IS NULL AND {key_sql} IS NULL) OR ({col_sql} IS NOT NULL AND {key_sql} IS NOT NULL AND {col_sql} = {key_sql}))"
                            ),
                        )
                    } else {
                        (
                            format!("{col_sql} {op} {key_sql}"),
                            format!("{col_sql} = {key_sql}"),
                        )
                    };
                    if prefixes.is_empty() {
                        branches.push(after_term);
                    } else {
                        branches.push(format!("({} AND {after_term})", prefixes.join(" AND ")));
                    }
                    if i + 1 < count {
                        prefixes.push(eq_term);
                    }
                }
                let tenant_page_key = self.page_key_tenant_clause(table, &mut args)?;
                conditions.push(format!(
                    "EXISTS (SELECT 1 FROM {} AS page_key WHERE {pk_page_key} = {placeholder}{tenant_page_key} AND ({}))",
                    table.table,
                    branches.join(" OR ")
                ));
                key_exists = Some(self.page_key_exists_statement(table, bound, by_deleted_at)?);
            }
        }
        let order = if resolved.len() == 1 {
            let order_format = if primary.nulls {
                &s.page_order_nulls
            } else {
                &s.page_order
            };
            let mut order = fill(order_format, &[&primary.sql, &direction])?;
            if !first_is_key {
                order.push_str(&fill(&s.page_tiebreak, &[&direction])?);
            }
            order
        } else {
            let mut parts: Vec<String> = resolved
                .iter()
                .map(|t| {
                    let dir = if t.desc { "DESC" } else { "ASC" };
                    if t.nulls {
                        format!("{} {dir} NULLS LAST", t.sql)
                    } else {
                        format!("{} {dir}", t.sql)
                    }
                })
                .collect();
            if !has_key {
                let dir = if resolved.last().is_some_and(|t| t.desc) {
                    "DESC"
                } else {
                    "ASC"
                };
                parts.push(format!("{} {dir}", table.key_column().qualified));
            }
            format!(" ORDER BY {}", parts.join(", "))
        };
        let page_limit = u64::from(limit) + 1;
        let sql = if use_nulls_union {
            self.fill_page_after_nulls(&NullsPageArgs {
                template: &s.page_after_nulls,
                columns: &s.qualified_columns,
                and: &c.and,
                conditions: &conditions,
                page_key_col: &primary.page_key,
                sort_col: primary.sql,
                after_placeholder: &after_placeholder,
                page_key_tenant: &page_key_tenant,
                comparison,
                after_key_clause: &after_key_clause,
                order: &order,
                direction,
                page_limit,
            })?
        } else {
            fill(
                &s.page,
                &[
                    &s.qualified_columns,
                    &self.where_of(&conditions),
                    &order,
                    &page_limit,
                ],
            )?
        };
        Ok(PagePlan {
            statement: Statement { sql, args },
            limit: limit as usize,
            key_exists,
        })
    }

    /// The read of whether the page key's row places a page. With `deleted`
    /// it is one of the deleted rows, in the order they were deleted in: a
    /// row restored since has no place in it (#1360).
    fn page_key_exists_statement(
        &self,
        table: &Table,
        bound: Bound,
        deleted: bool,
    ) -> Result<Statement, Error> {
        let mut sql = table.statements.page_key_exists.clone();
        if deleted {
            if let Some(open) = sql.trim_end().strip_suffix(')') {
                sql = format!("{open}{})", table.statements.deleted);
            }
        }
        let mut args = vec![bound];
        self.append_tenant_to_exists(table, &mut sql, &mut args)?;
        Ok(Statement { sql, args })
    }

    fn page_key_tenant_clause(
        &self,
        table: &Table,
        args: &mut Vec<Bound>,
    ) -> Result<String, Error> {
        let Some(tid) = self.require_tenant_id(table, false)? else {
            return Ok(String::new());
        };
        args.push(self.tenant_bound(table, tid));
        let tph = self.placeholder(args.len())?;
        Ok(format!(
            " AND page_key.\"{}\" = {tph}",
            table.tenant_column_name()
        ))
    }

    fn fill_page_after_nulls(&self, p: &NullsPageArgs<'_>) -> Result<String, Error> {
        let base_and = if p.conditions.is_empty() {
            String::new()
        } else {
            format!("{}{}", p.and, p.conditions.join(p.and))
        };
        fill(
            p.template,
            &[
                &p.page_key_col,
                &p.after_placeholder,
                &p.page_key_tenant,
                &p.columns,
                &p.columns,
                &p.sort_col,
                &p.sort_col,
                &p.sort_col,
                &p.comparison,
                &p.after_placeholder,
                &base_and,
                &p.order,
                &p.page_limit,
                &p.columns,
                &p.sort_col,
                &p.sort_col,
                &base_and,
                &p.order,
                &p.page_limit,
                &p.columns,
                &p.sort_col,
                &p.sort_col,
                &p.after_key_clause,
                &base_and,
                &p.order,
                &p.page_limit,
                &p.direction,
                &p.direction,
                &p.page_limit,
            ],
        )
    }

    /// `input` with the members a create stamps: createdBy needs a user,
    /// as the Go ORM's CreateOne does.
    fn stamped(&self, input: &Values) -> Result<Values, Error> {
        let mut out = input.clone();
        if let Some(created_by) = self.table.audit("createdBy") {
            out.insert(created_by.name.clone(), Value::String(self.require_user()?));
        }
        if let Some(updated_by) = self.table.audit("updatedBy") {
            if updated_by.required || self.definition.require_updated_by {
                out.insert(updated_by.name.clone(), Value::String(self.require_user()?));
            } else if let Some(user) = self.user() {
                out.insert(updated_by.name.clone(), Value::String(user));
            }
        }
        Ok(out)
    }

    /// Serializes a plaintext value for an encrypted column (raw string for v1, canonical JSON for v2).
    fn serialize_encrypted(
        &self,
        column: &Column,
        value: &Value,
        what: &str,
    ) -> Result<String, Error> {
        if column.encrypted_tag.is_none() {
            let Value::String(plaintext) = value else {
                return Err(invalid(format!(
                    "{what} {}: {} is Encrypted<string>, and takes a string",
                    self.table.name, column.name
                )));
            };
            return Ok(plaintext.clone());
        }
        super::fieldcrypt::canonical_json(value)
            .map_err(|err| invalid(format!("{what} {}.{}: {err}", self.table.name, column.name)))
    }

    fn require_field_keys(&self, column: &Column) -> Result<&'a dyn FieldKeys, Error> {
        self.session.keys.ok_or_else(|| {
            Error::Encryption(format!(
                "{}.{} is an Encrypted<T> field, and the repositories were opened with no field keys",
                self.table.name, column.field
            ))
        })
    }

    /// Computes the blind index token under the current key for `column`'s plaintext value (#661).
    fn blind_index_token(
        &self,
        column: &Column,
        value: &Value,
        what: &str,
    ) -> Result<String, Error> {
        let keys = self.require_field_keys(column)?;
        let payload = self.serialize_encrypted(column, value, what)?;
        match column.encrypted_tag.as_deref() {
            Some(tag) => keys
                .blind_index_value(&self.table.name, &column.field, tag, &payload)
                .map_err(|err| {
                    Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
                }),
            None => keys
                .blind_index(&self.table.name, &column.field, &payload)
                .map_err(|err| {
                    Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
                }),
        }
    }

    /// Computes all blind index tokens across every key in the keyring for equality lookup (#661).
    fn blind_index_tokens_all(
        &self,
        column: &Column,
        value: &Value,
        what: &str,
    ) -> Result<Vec<String>, Error> {
        let keys = self.require_field_keys(column)?;
        let payload = self.serialize_encrypted(column, value, what)?;
        match column.encrypted_tag.as_deref() {
            Some(tag) => keys
                .blind_index_value_all(&self.table.name, &column.field, tag, &payload)
                .map_err(|err| {
                    Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
                }),
            None => keys
                .blind_index_all(&self.table.name, &column.field, &payload)
                .map_err(|err| {
                    Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
                }),
        }
    }

    /// The cell `column`'s envelope is bound to in the row whose key is
    /// `key`.
    fn seal(
        &self,
        column: &Column,
        value: &Value,
        key: &Value,
        what: &str,
    ) -> Result<Value, Error> {
        let payload = self.serialize_encrypted(column, value, what)?;
        let row = self.cell_key(key).ok_or_else(|| {
            invalid(format!(
                "{what} {}: {} is required, since {}'s envelope is bound to it",
                self.table.name, self.table.key, column.name
            ))
        })?;
        let keys = self.require_field_keys(column)?;
        let cell = FieldCell {
            table: &self.table.name,
            field: &column.field,
            row: &row,
        };
        let sealed = match column.encrypted_tag.as_deref() {
            Some(tag) => keys.seal_value(cell, tag, &payload),
            None => keys.seal(cell, &payload),
        };
        sealed.map(Value::String).map_err(|err| {
            Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
        })
    }

    /// A row's key as an envelope is bound to it: a UUID hyphenated, any
    /// other key its text; none for a key that holds nothing.
    fn cell_key(&self, key: &Value) -> Option<String> {
        match key {
            Value::String(text) if self.table.key_column().uuid => {
                parse_uuid(text).map(|uuid| uuid.hyphenated().to_string())
            }
            Value::String(text) if !text.is_empty() => Some(text.clone()),
            Value::Number(number) => Some(number.to_string()),
            _ => None,
        }
    }

    /// `input` with its key, which a table with an encrypted column
    /// generates when a UUID key is left unset (D85), and each encrypted
    /// member sealed under it (plus any `@blindIndex` digest).
    fn sealed(&self, mut input: Values, what: &str) -> Result<Values, Error> {
        if self.table.encrypted().next().is_none() {
            return Ok(input);
        }
        let key = self.table.key_column();
        let unset = match input.get(&key.name) {
            None | Some(Value::Null) => true,
            Some(Value::String(text)) => text.is_empty(),
            Some(_) => false,
        };
        if key.uuid && unset {
            input.insert(
                key.name.clone(),
                Value::String(new_uuid(key.uuid_version).hyphenated().to_string()),
            );
        }
        let key_value = input.get(&key.name).cloned().unwrap_or(Value::Null);
        for column in self.table.encrypted() {
            let Some(value) = input.get(&column.name).cloned() else {
                continue;
            };
            if value.is_null() {
                if column.blind_index_column.is_some() {
                    input.insert(bidx_member(column), Value::Null);
                }
                continue;
            }
            if column.blind_index_column.is_some() {
                let token = self.blind_index_token(column, &value, what)?;
                input.insert(bidx_member(column), Value::String(token));
            }
            let envelope = self.seal(column, &value, &key_value, what)?;
            input.insert(column.name.clone(), envelope);
        }
        Ok(input)
    }

    /// `update` with each encrypted member it sets sealed for the row
    /// whose key is `key` (plus any `@blindIndex` digest).
    fn sealed_update(&self, mut update: Values, key: &Value, what: &str) -> Result<Values, Error> {
        for column in self.table.encrypted() {
            let Some(value) = update.get(&column.name).cloned() else {
                continue;
            };
            if value.is_null() {
                if column.blind_index_column.is_some() {
                    update.insert(bidx_member(column), Value::Null);
                }
                continue;
            }
            if column.blind_index_column.is_some() {
                let token = self.blind_index_token(column, &value, what)?;
                update.insert(bidx_member(column), Value::String(token));
            }
            let envelope = self.seal(column, &value, key, what)?;
            update.insert(column.name.clone(), envelope);
        }
        Ok(update)
    }

    /// A row as the repository returns it: each encrypted member opened
    /// under the row's key.
    pub(crate) fn open(&self, mut row: Values) -> Result<Values, Error> {
        if self.table.encrypted().next().is_none() {
            return Ok(row);
        }
        let key = row.get(&self.table.key).cloned().unwrap_or(Value::Null);
        for column in self.table.encrypted() {
            let Some(Value::String(envelope)) = row.get(&column.name) else {
                continue;
            };
            let keys = self.require_field_keys(column)?;
            let row_key = self.cell_key(&key).ok_or_else(|| {
                Error::Definition(format!(
                    "a row of {} holds no {}, which {}'s envelope is bound to",
                    self.table.name, self.table.key, column.name
                ))
            })?;
            let cell = FieldCell {
                table: &self.table.name,
                field: &column.field,
                row: &row_key,
            };
            let opened = match column.encrypted_tag.as_deref() {
                Some(tag) => {
                    let payload = keys.open_value(cell, tag, envelope).map_err(|err| {
                        Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
                    })?;
                    serde_json::from_str::<Value>(&payload).map_err(|err| {
                        Error::Encryption(format!(
                            "{}.{}: invalid JSON payload: {err}",
                            self.table.name, column.field
                        ))
                    })?
                }
                None => {
                    let plaintext = keys.open(cell, envelope).map_err(|err| {
                        Error::Encryption(format!("{}.{}: {err}", self.table.name, column.field))
                    })?;
                    Value::String(plaintext)
                }
            };
            row.insert(column.name.clone(), opened);
        }
        Ok(row)
    }

    /// The keys a reencrypt seals with, refusing a table with no
    /// `Encrypted<T>` field, repositories opened with no keys, and keys that
    /// name no current key.
    fn reencrypt_keys(&self) -> Result<&'a dyn FieldKeys, Error> {
        let table = self.table;
        let s = &table.statements;
        let Some(first) = table.encrypted().next() else {
            return Err(invalid(format!(
                "{} has no Encrypted<T> field to reencrypt",
                table.name
            )));
        };
        if s.stale.is_empty() || s.reseal.is_empty() {
            return Err(Error::Definition(format!(
                "{} has no statements to reencrypt with: regenerate the types crate",
                table.name
            )));
        }
        self.session.keys.ok_or_else(|| {
            Error::Encryption(format!(
                "{}.{} is an Encrypted<T> field, and the repositories were opened with no field keys",
                table.name, first.field
            ))
        })
    }

    /// The read of up to `batch` rows, deleted ones too, in key order, a
    /// column of which another key than the current one sealed (D85), and
    /// the columns it reads: the key, then each encrypted column.
    pub(crate) fn stale(&self, batch: Option<u32>) -> Result<(Statement, Vec<&'a Column>), Error> {
        let keys = self.reencrypt_keys()?;
        let prefix = keys.current_prefix().ok_or_else(|| {
            Error::Encryption(format!(
                "{}: the field keys name no current key, so a reencrypt cannot tell another key's envelope",
                self.table.name
            ))
        })?;
        let batch = batch
            .filter(|batch| *batch > 0)
            .unwrap_or(self.definition.default_limit);
        let columns = std::iter::once(self.table.key_column())
            .chain(self.table.encrypted())
            .chain(
                self.table
                    .encrypted()
                    .filter(|c| c.blind_index_column.is_some()),
            )
            .collect();
        let mut args = vec![
            Bound {
                value: Value::String(prefix),
                marks: Marks::TEXT,
            },
            Bound {
                value: Value::from(batch),
                marks: Marks::TEXT,
            },
        ];
        let mut sql = self.table.statements.stale.clone();
        if let Some(tid) = self.require_tenant_id(self.table, false)? {
            args.push(self.tenant_bound(self.table, tid));
            let idx = args.len();
            let clause = if !self.table.statements.tenant_and.is_empty() {
                fill(&self.table.statements.tenant_and, &[&idx])?
            } else {
                let col = self.table.tenant_column_name();
                let ph = self.placeholder(idx)?;
                format!(" AND \"{col}\" = {ph}")
            };
            if let Some((head, tail)) = sql.split_once(" ORDER BY ") {
                if let Some((before_where, cond)) = head.split_once(" WHERE ") {
                    sql = format!("{before_where} WHERE ({cond}){clause} ORDER BY {tail}");
                } else {
                    sql = format!("{head}{clause} ORDER BY {tail}");
                }
            } else {
                sql.push_str(&clause);
            }
        }
        let statement = Statement { sql, args };
        Ok((statement, columns))
    }

    /// The reseal of a row the stale read returned, its key and then the
    /// envelope each encrypted column held: each envelope another key
    /// sealed is opened and sealed again under the current key, for the
    /// row, and the statement sets them on the row when each column still
    /// holds what was read, so a write between the two keeps its own.
    pub(crate) fn reseal(&self, cells: &[Value]) -> Result<Statement, Error> {
        let keys = self.reencrypt_keys()?;
        let table = self.table;
        let key = cells.first().cloned().unwrap_or(Value::Null);
        let row = self.cell_key(&key).ok_or_else(|| {
            Error::Definition(format!(
                "a row of {} holds no {}, which its envelopes are bound to",
                table.name, table.key
            ))
        })?;
        let encrypted: Vec<&Column> = table.encrypted().collect();
        let bidx_cols: Vec<(usize, &Column)> = encrypted
            .iter()
            .enumerate()
            .filter(|(_, c)| c.blind_index_column.is_some())
            .map(|(i, c)| (i, *c))
            .collect();
        let mut sealed = Vec::with_capacity(encrypted.len());
        let mut held = Vec::with_capacity(encrypted.len());
        let mut opened_payloads: Vec<Option<String>> = vec![None; encrypted.len()];
        for (i, column) in encrypted.iter().enumerate() {
            let envelope = cells.get(i + 1).cloned().unwrap_or(Value::Null);
            let next = match &envelope {
                Value::String(text) if !keys.is_current(text) => {
                    let cell = FieldCell {
                        table: &table.name,
                        field: &column.field,
                        row: &row,
                    };
                    let (payload, resealed) = match column.encrypted_tag.as_deref() {
                        Some(tag) => {
                            let payload = keys.open_value(cell, tag, text).map_err(|err| {
                                Error::Encryption(format!("{}.{}: {err}", table.name, column.field))
                            })?;
                            let resealed = keys.seal_value(cell, tag, &payload).map_err(|err| {
                                Error::Encryption(format!("{}.{}: {err}", table.name, column.field))
                            })?;
                            (payload, resealed)
                        }
                        None => {
                            let plaintext = keys.open(cell, text).map_err(|err| {
                                Error::Encryption(format!("{}.{}: {err}", table.name, column.field))
                            })?;
                            let resealed = keys.seal(cell, &plaintext).map_err(|err| {
                                Error::Encryption(format!("{}.{}: {err}", table.name, column.field))
                            })?;
                            (plaintext, resealed)
                        }
                    };
                    opened_payloads[i] = Some(payload);
                    Value::String(resealed)
                }
                other => other.clone(),
            };
            sealed.push(Bound {
                value: next,
                marks: Marks::of(column),
            });
            held.push(Bound {
                value: envelope,
                marks: Marks::of(column),
            });
        }
        let mut bidx_bounds = Vec::with_capacity(bidx_cols.len());
        for (bidx_pos, (enc_idx, column)) in bidx_cols.iter().enumerate() {
            let envelope = cells.get(enc_idx + 1).cloned().unwrap_or(Value::Null);
            let held_bidx = cells
                .get(encrypted.len() + 1 + bidx_pos)
                .cloned()
                .unwrap_or(Value::Null);
            let next_bidx = match &envelope {
                Value::String(text) => {
                    let needs_recompute = opened_payloads[*enc_idx].is_some()
                        || !matches!(&held_bidx, Value::String(tok) if keys.is_current_blind_index(tok));
                    if needs_recompute {
                        let payload = match &opened_payloads[*enc_idx] {
                            Some(p) => p.clone(),
                            None => {
                                let cell = FieldCell {
                                    table: &table.name,
                                    field: &column.field,
                                    row: &row,
                                };
                                match column.encrypted_tag.as_deref() {
                                    Some(tag) => {
                                        keys.open_value(cell, tag, text).map_err(|err| {
                                            Error::Encryption(format!(
                                                "{}.{}: {err}",
                                                table.name, column.field
                                            ))
                                        })?
                                    }
                                    None => keys.open(cell, text).map_err(|err| {
                                        Error::Encryption(format!(
                                            "{}.{}: {err}",
                                            table.name, column.field
                                        ))
                                    })?,
                                }
                            }
                        };
                        let token = match column.encrypted_tag.as_deref() {
                            Some(tag) => keys
                                .blind_index_value(&table.name, &column.field, tag, &payload)
                                .map_err(|err| {
                                    Error::Encryption(format!(
                                        "{}.{}: {err}",
                                        table.name, column.field
                                    ))
                                })?,
                            None => keys
                                .blind_index(&table.name, &column.field, &payload)
                                .map_err(|err| {
                                    Error::Encryption(format!(
                                        "{}.{}: {err}",
                                        table.name, column.field
                                    ))
                                })?,
                        };
                        Value::String(token)
                    } else {
                        held_bidx
                    }
                }
                _ => Value::Null,
            };
            bidx_bounds.push(Bound {
                value: next_bidx,
                marks: Marks::TEXT,
            });
        }
        let mut args = sealed;
        args.extend(bidx_bounds);
        args.push(self.key(&key)?);
        args.extend(held);
        let mut sql = table.statements.reseal.clone();
        self.append_tenant_and(table, &mut sql, &mut args)?;
        Ok(Statement { sql, args })
    }

    /// Whether a create writes the column, and what: the member when set,
    /// else its default, as Go writes an unset enum's. Null sets a JSON
    /// column that takes no NULL to the JSON null.
    fn insert_value(&self, input: &Values, column: &Column) -> Result<Cell, Error> {
        let value = input.get(&column.name);
        if matches!(value, Some(Value::Null)) && column.json_null() {
            return self.bind(&Value::Null, column, "create").map(|mut bound| {
                bound.marks.json = true;
                Some(bound)
            });
        }
        if let Some(value) = value.filter(|value| !value.is_null()) {
            let blank = matches!(value, Value::String(text) if text.is_empty());
            if !(column.default.is_some() && blank) {
                return self.bind(value, column, "create").map(Some);
            }
        }
        if let Some(default) = &column.default {
            return self.bind(default, column, "default").map(Some);
        }
        // The database gives a row with no UUID key one. Any other key is the
        // caller's to give (#1260).
        if column.required && !column.auto && !(column.key && column.uuid) {
            return Err(invalid(format!(
                "create {}: {} is required",
                self.table.name, column.name
            )));
        }
        Ok(None)
    }

    /// Whether a create writes the column at all: never createdAt,
    /// updatedAt or internal metadata.
    fn insertable(column: &Column) -> bool {
        !column.internal && !matches!(column.audit.as_deref(), Some("createdAt" | "updatedAt"))
    }

    /// The columns of one row's insert and their cells, in CreateOne's
    /// order: the key, the fields, the relations.
    fn insert_cells(&self, input: &Values) -> Result<Vec<(InsertCol<'a>, Bound)>, Error> {
        let table = self.table;
        let mut cells = Vec::new();
        let key = table.key_column();
        if let Some(bound) = self.insert_value(input, key)? {
            cells.push((InsertCol::Domain(key), bound));
        }
        for column in &table.columns {
            if column.key || column.relation.is_some() || !Self::insertable(column) {
                continue;
            }
            if let Some(bound) = self.insert_value(input, column)? {
                cells.push((InsertCol::Domain(column), bound));
                if column.blind_index_column.is_some() {
                    let val = input
                        .get(&bidx_member(column))
                        .cloned()
                        .unwrap_or(Value::Null);
                    cells.push((
                        InsertCol::BlindIndex(column),
                        Bound {
                            value: val,
                            marks: Marks::TEXT,
                        },
                    ));
                }
            }
        }
        for column in table.columns.iter().filter(|c| c.relation.is_some()) {
            if let Some(bound) = self.insert_value(input, column)? {
                cells.push((InsertCol::Domain(column), bound));
            }
        }
        Ok(cells)
    }

    /// Refuses a member of a create's input the table has no column for.
    fn known_members(&self, input: &Values, what: &str) -> Result<(), Error> {
        for member in input.keys() {
            if self.table.column(member).is_none() {
                return Err(invalid(format!(
                    "{what} {}: it has no member {member}",
                    self.table.name
                )));
            }
        }
        Ok(())
    }

    pub(crate) fn create_one(&self, input: &Values) -> Result<Statement, Error> {
        self.known_members(input, "create")?;
        let sealed = self.sealed(self.stamped(input)?, "create")?;
        self.insert(&sealed)
    }

    /// The insert of one row whose members are stamped and sealed.
    fn insert(&self, sealed: &Values) -> Result<Statement, Error> {
        let tenant_id = self.require_tenant_id(self.table, true)?;
        let cells = self.insert_cells(sealed)?;
        let tenant_col_name = self.table.tenant_column_name();
        let tenant_col_quoted = format!("\"{tenant_col_name}\"");
        let prepend_tenant = tenant_id.is_some()
            && !cells
                .iter()
                .any(|(column, _)| column.unquoted() == tenant_col_name);
        let extra = usize::from(prepend_tenant);
        let mut args = Vec::with_capacity(cells.len() + extra);
        let mut columns: Vec<&str> = Vec::with_capacity(cells.len() + extra);
        let mut placeholders = Vec::with_capacity(cells.len() + extra);
        if let Some(tid) = tenant_id.filter(|_| prepend_tenant) {
            columns.push(tenant_col_quoted.as_str());
            args.push(self.tenant_bound(self.table, tid));
            placeholders.push(self.placeholder(args.len())?);
        }
        for (column, bound) in cells {
            columns.push(column.sql_column());
            args.push(bound);
            placeholders.push(self.placeholder(args.len())?);
        }
        let s = &self.table.statements;
        let sql = fill(
            &s.insert,
            &[&columns.join(", "), &placeholders.join(", "), &s.columns],
        )?;
        Ok(Statement { sql, args })
    }

    /// The columns a batch's rows have cells for, in CreateMany's order:
    /// the fields, the key at its place among them, then the relations
    /// (`sqlutil.TableModel.InsertColumns`).
    fn insert_order(&self) -> Vec<InsertCol<'a>> {
        let columns = &self.table.columns;
        let mut out = Vec::with_capacity(columns.len());
        for c in columns {
            if c.relation.is_none() && (c.key || Self::insertable(c)) {
                out.push(InsertCol::Domain(c));
                if c.blind_index_column.is_some() {
                    out.push(InsertCol::BlindIndex(c));
                }
            }
        }
        for c in columns {
            if c.relation.is_some() {
                out.push(InsertCol::Domain(c));
            }
        }
        out
    }

    fn insert_col_value(&self, input: &Values, col: InsertCol<'a>) -> Result<Cell, Error> {
        match col {
            InsertCol::Domain(c) => self.insert_value(input, c),
            InsertCol::BlindIndex(c) => {
                if self.insert_value(input, c)?.is_some() {
                    let val = input.get(&bidx_member(c)).cloned().unwrap_or(Value::Null);
                    Ok(Some(Bound {
                        value: val,
                        marks: Marks::TEXT,
                    }))
                } else {
                    Ok(None)
                }
            }
        }
    }

    /// The statements of a batch insert: one, each row a tuple of
    /// placeholders and DEFAULT, on a dialect whose VALUES take DEFAULT,
    /// and one a row, in order, on one whose do not.
    pub(crate) fn create_many(&self, inputs: &[Values]) -> Result<Vec<Statement>, Error> {
        let tenant_id = self.require_tenant_id(self.table, true)?;
        let c = &self.definition.clauses;
        let mut sealed = Vec::with_capacity(inputs.len());
        for input in inputs {
            self.known_members(input, "create")?;
            sealed.push(self.sealed(self.stamped(input)?, "create")?);
        }
        if c.default.is_empty() {
            return sealed.iter().map(|row| self.insert(row)).collect();
        }
        let order = self.insert_order();
        let tenant_col_name = self.table.tenant_column_name();
        let tenant_col_quoted = format!("\"{tenant_col_name}\"");
        let prepend_tenant = tenant_id.is_some()
            && !order
                .iter()
                .any(|column| column.unquoted() == tenant_col_name);
        let mut rows = Vec::with_capacity(sealed.len());
        for row in &sealed {
            let mut cells = Vec::with_capacity(order.len());
            for column in &order {
                cells.push(self.insert_col_value(row, *column)?);
            }
            rows.push(cells);
        }
        let max_params = if self.definition.max_parameters == 0 {
            65_535
        } else {
            self.definition.max_parameters
        };
        let per_row = order.len() + usize::from(prepend_tenant);
        let batch = (max_params / per_row.max(1)).max(1);
        let s = &self.table.statements;
        let mut statements = Vec::with_capacity(rows.len().div_ceil(batch));
        for chunk in rows.chunks(batch) {
            let inserted: Vec<bool> = (0..order.len())
                .map(|i| chunk.iter().any(|row| row[i].is_some()))
                .collect();
            let mut columns: Vec<&str> =
                Vec::with_capacity(order.len() + usize::from(prepend_tenant));
            if prepend_tenant {
                columns.push(tenant_col_quoted.as_str());
            }
            columns.extend(
                order
                    .iter()
                    .zip(&inserted)
                    .filter(|(_, inserted)| **inserted)
                    .map(|(column, _)| column.sql_column()),
            );
            let mut args = Vec::new();
            let mut tuples = Vec::with_capacity(chunk.len());
            for row in chunk {
                let mut cells = Vec::with_capacity(columns.len());
                if let Some(tid) = tenant_id.filter(|_| prepend_tenant) {
                    args.push(self.tenant_bound(self.table, tid));
                    cells.push(self.placeholder(args.len())?);
                }
                for (cell, inserted) in row.iter().zip(&inserted) {
                    if !inserted {
                        continue;
                    }
                    match cell {
                        Some(bound) => {
                            args.push(bound.clone());
                            cells.push(self.placeholder(args.len())?);
                        }
                        None => cells.push(c.default.clone()),
                    }
                }
                tuples.push(format!("({})", cells.join(", ")));
            }
            let sql = fill(
                &s.insert_many,
                &[&columns.join(", "), &tuples.join(", "), &s.columns],
            )?;
            statements.push(Statement { sql, args });
        }
        Ok(statements)
    }

    /// Validates that every member in `update` names a settable column.
    fn check_update_members(&self, update: &Values) -> Result<(), Error> {
        let table = self.table;
        for member in update.keys() {
            if member.starts_with("__ss_bidx:") {
                continue;
            }
            let settable = table.column(member).is_some_and(|column| {
                !column.key
                    && !column.internal
                    && (column.audit.is_none() || column.audit.as_deref() == Some("updatedBy"))
            });
            if !settable {
                return Err(invalid(format!(
                    "update {}: it sets no member {member}",
                    table.name
                )));
            }
        }
        Ok(())
    }

    /// The assignments of `update`, each value appended to `args`, in
    /// UpdateOne's order: the fields, the relations' keys. `compared`
    /// takes, for an upsert only if changed, each column it sets and the
    /// value it sets (D89).
    fn set_clauses(
        &self,
        update: &Values,
        args: &mut Vec<Bound>,
        mut compared: Option<&mut (Vec<String>, Vec<String>)>,
    ) -> Result<Vec<String>, Error> {
        let c = &self.definition.clauses;
        let table = self.table;
        self.check_update_members(update)?;
        let settable = |column: &&Column| !column.key && column.audit.is_none() && !column.internal;
        let ordered = table
            .columns
            .iter()
            .filter(|column| column.relation.is_none())
            .filter(settable)
            .chain(
                table
                    .columns
                    .iter()
                    .filter(|column| column.relation.is_some()),
            );
        let mut sets = Vec::new();
        for column in ordered {
            let Some(value) = update.get(&column.name) else {
                continue;
            };
            if value.is_null() && !column.json_null() {
                if column.required {
                    return Err(invalid(format!(
                        "update {}: {} cannot be null",
                        table.name, column.name
                    )));
                }
                sets.push(fill(&c.set_null, &[&column.column])?);
                if let Some(bidx_col) = column.blind_index_column.as_deref() {
                    sets.push(fill(&c.set_null, &[&bidx_col])?);
                }
                if let Some(compared) = compared.as_deref_mut() {
                    compared.0.push(column.qualified.clone());
                    compared.1.push(c.null.clone());
                }
                continue;
            }
            let mut bound = self.bind(value, column, "update")?;
            if value.is_null() {
                bound.marks.json = true;
            }
            args.push(bound);
            let col_arg = args.len();
            sets.push(fill(&c.set, &[&column.column, &col_arg])?);
            if let Some(bidx_col) = column.blind_index_column.as_deref() {
                let bidx_val = update
                    .get(&bidx_member(column))
                    .cloned()
                    .unwrap_or(Value::Null);
                args.push(Bound {
                    value: bidx_val,
                    marks: Marks::TEXT,
                });
                sets.push(fill(&c.set, &[&bidx_col, &args.len()])?);
            }
            if let Some(compared) = compared.as_deref_mut() {
                compared.0.push(column.qualified.clone());
                compared.1.push(self.placeholder(col_arg)?);
            }
        }
        Ok(sets)
    }

    fn require_list_clause<'c>(&self, clause: &'c str, name: &str) -> Result<&'c str, Error> {
        if clause.is_empty() {
            return Err(Error::Definition(format!(
                "{}: ORM definition has no {name} clause; regenerate database types",
                self.table.name
            )));
        }
        Ok(clause)
    }

    fn append_list_op_set(
        &self,
        column: &'a Column,
        op: &PlannedListOp,
        args: &mut Vec<Bound>,
        sets: &mut Vec<String>,
        changed_guards: &mut Vec<String>,
        max_guards: &mut Vec<(&'a Column, Option<usize>, usize, usize)>,
    ) -> Result<(), Error> {
        let c = &self.definition.clauses;
        let bind_ids = |ids: &[String]| Bound {
            value: Value::Array(ids.iter().cloned().map(Value::String).collect()),
            marks: Marks::of(column),
        };
        match (!op.add.is_empty(), !op.remove.is_empty()) {
            (true, false) => {
                args.push(bind_ids(&op.add));
                let add_idx = args.len();
                let set_clause = self.require_list_clause(&c.list_add_set, "listAddSet")?;
                let changed_clause =
                    self.require_list_clause(&c.list_add_changed, "listAddChanged")?;
                sets.push(fill(
                    set_clause,
                    &[&column.column, &column.column, &add_idx, &column.column],
                )?);
                changed_guards.push(fill(changed_clause, &[&add_idx, &column.column])?);
                if let Some(max) = op.max {
                    max_guards.push((column, None, add_idx, max));
                }
            }
            (false, true) => {
                args.push(bind_ids(&op.remove));
                let rem_idx = args.len();
                let set_clause = self.require_list_clause(&c.list_remove_set, "listRemoveSet")?;
                let changed_clause =
                    self.require_list_clause(&c.list_remove_changed, "listRemoveChanged")?;
                sets.push(fill(
                    set_clause,
                    &[&column.column, &column.column, &rem_idx],
                )?);
                changed_guards.push(fill(changed_clause, &[&column.column, &rem_idx])?);
            }
            (true, true) => {
                args.push(bind_ids(&op.remove));
                let rem_idx = args.len();
                args.push(bind_ids(&op.add));
                let add_idx = args.len();
                let set_clause = self.require_list_clause(&c.list_patch_set, "listPatchSet")?;
                let rem_changed =
                    self.require_list_clause(&c.list_remove_changed, "listRemoveChanged")?;
                let add_changed =
                    self.require_list_clause(&c.list_add_changed, "listAddChanged")?;
                sets.push(fill(
                    set_clause,
                    &[
                        &column.column,
                        &column.column,
                        &rem_idx,
                        &add_idx,
                        &column.column,
                    ],
                )?);
                changed_guards.push(fill(rem_changed, &[&column.column, &rem_idx])?);
                changed_guards.push(fill(add_changed, &[&add_idx, &column.column])?);
                if let Some(max) = op.max {
                    max_guards.push((column, Some(rem_idx), add_idx, max));
                }
            }
            (false, false) => {}
        }
        Ok(())
    }

    /// The stamps an update writes after its assignments: updatedAt, the
    /// database's clock, which its insert's default read too, so the
    /// host's can't stamp a row earlier than its insert; and updatedBy, the
    /// update's own when it names one, else the acting user.
    fn stamp(
        &self,
        sets: &mut Vec<String>,
        update: &Values,
        args: &mut Vec<Bound>,
    ) -> Result<(), Error> {
        let s = &self.table.statements;
        if self.table.audit("updatedAt").is_some() {
            sets.push(fill(&s.updated_at, &[])?);
        }
        if let Some(updated_by) = self.table.audit("updatedBy") {
            let by = match update
                .get(&updated_by.name)
                .filter(|value| !value.is_null())
            {
                Some(by) => Some(by.clone()),
                None => self.user().map(Value::String),
            };
            match by {
                Some(by) => {
                    args.push(self.bind(&by, updated_by, "updatedBy")?);
                    sets.push(fill(&s.updated_by, &[&args.len()])?);
                }
                None if self.definition.require_updated_by => return Err(Error::NoUser),
                None => {}
            }
        }
        Ok(())
    }

    /// Adds to an update's assignments, its stamps among them, the bump
    /// of each fence they advance (D119).
    fn advance(&self, sets: &mut Vec<String>) {
        let bumps = fence_bumps(&self.table.fences, sets);
        sets.extend(bumps);
    }

    /// Refuses preconditions given to a write of a table that composes no
    /// behaviors (D104): nothing would check them.
    pub(crate) fn refuse_preconditions(&self, options: &WriteOptions) -> Result<(), Error> {
        match &options.preconditions {
            Some(preconditions) if !preconditions.is_empty() => Err(invalid(format!(
                "preconditions are a behavior table's (D104): {} composes none",
                self.table.name
            ))),
            _ => Ok(()),
        }
    }

    fn version(&self, options: &WriteOptions) -> Result<Option<Bound>, Error> {
        let Some(version) = options.expected_version else {
            return Ok(None);
        };
        if !self.table.versioned() {
            return Err(invalid(format!(
                "{} holds no _version to fence a write on: it is not @optimistic",
                self.table.name
            )));
        }
        Ok(Some(Bound {
            value: Value::from(version),
            marks: Marks::TEXT,
        }))
    }

    /// Resolves `options.expected_fences` against this table's `@fenced` fields
    /// (D119), refusing unknown names, duplicates, and updates that also set a
    /// CAS-checked fence field.
    pub(crate) fn resolve_expected_fences(
        &self,
        options: &WriteOptions,
        update: &Values,
    ) -> Result<Vec<(&'a Fence, &'a Column, i64)>, Error> {
        if options.expected_fences.is_empty() {
            return Ok(Vec::new());
        }
        let mut out = Vec::with_capacity(options.expected_fences.len());
        let mut seen: Vec<&str> = Vec::with_capacity(options.expected_fences.len());
        for (name, &expected) in &options.expected_fences {
            let Some(fence) = self.table.fences.iter().find(|fence| {
                if fence.field == *name
                    || fence.column == *name
                    || fence.column.trim_matches('"') == name.as_str()
                {
                    return true;
                }
                self.table
                    .columns
                    .iter()
                    .find(|col| col.column == fence.column)
                    .is_some_and(|col| col.name == *name || col.field == *name)
            }) else {
                return Err(invalid(format!(
                    "update {}: {name:?} is not a @fenced field of {}",
                    self.table.name, self.table.name
                )));
            };
            let Some(column) = self
                .table
                .columns
                .iter()
                .find(|col| col.column == fence.column)
            else {
                return Err(Error::Definition(format!(
                    "update {}: fence column {} is missing from {}",
                    self.table.name, fence.column, self.table.name
                )));
            };
            if seen.contains(&fence.column.as_str()) {
                return Err(invalid(format!(
                    "update {}: expected_fences names {} more than once",
                    self.table.name, column.name
                )));
            }
            seen.push(fence.column.as_str());
            if update.contains_key(&column.name) {
                return Err(invalid(format!(
                    "update {}: expected_fences.{name} advances {} itself; leave {} unset in update",
                    self.table.name, column.name, column.name
                )));
            }
            out.push((fence, column, expected));
        }
        Ok(out)
    }

    /// Refuses non-empty `expected_fences` on operations that do not take them.
    pub(crate) fn refuse_expected_fences(
        &self,
        options: &WriteOptions,
        method: &str,
    ) -> Result<(), Error> {
        if !options.expected_fences.is_empty() {
            return Err(invalid(format!(
                "{method} of {} does not take expected_fences; fence updates with update_one",
                self.table.name
            )));
        }
        Ok(())
    }

    pub(crate) fn update_one(
        &self,
        key: &Value,
        update: &Values,
        options: &WriteOptions,
    ) -> Result<UpdatePlan<'a>, Error> {
        let key_bound = self.key(key)?;
        let expected_fences = self.resolve_expected_fences(options, update)?;
        let version_bound = self.version(options)?;
        self.check_update_members(update)?;
        let update = self.sealed_update(update.clone(), key, "update")?;
        let c = &self.definition.clauses;
        let table = self.table;
        let settable = |column: &&Column| !column.key && column.audit.is_none() && !column.internal;
        let ordered = table
            .columns
            .iter()
            .filter(|column| column.relation.is_none())
            .filter(settable)
            .chain(
                table
                    .columns
                    .iter()
                    .filter(|column| column.relation.is_some()),
            );
        let mut args = Vec::new();
        let mut sets = Vec::new();
        let mut ordinary_count = 0usize;
        let mut had_list_ops = false;
        let mut active_list_ops = Vec::new();
        let mut changed_guards = Vec::new();
        let mut max_guards = Vec::new();
        for column in ordered {
            let Some(value) = update.get(&column.name) else {
                continue;
            };
            if let Value::Object(map) = value {
                if !column.json && !column.point {
                    let op = parse_list_op(&table.name, column, map)?;
                    had_list_ops = true;
                    if !op.add.is_empty() || !op.remove.is_empty() {
                        self.append_list_op_set(
                            column,
                            &op,
                            &mut args,
                            &mut sets,
                            &mut changed_guards,
                            &mut max_guards,
                        )?;
                        active_list_ops.push(op);
                    }
                    continue;
                }
            }
            ordinary_count += 1;
            if value.is_null() && !column.json_null() {
                if column.required {
                    return Err(invalid(format!(
                        "update {}: {} cannot be null",
                        table.name, column.name
                    )));
                }
                sets.push(fill(&c.set_null, &[&column.column])?);
                if let Some(bidx_col) = column.blind_index_column.as_deref() {
                    sets.push(fill(&c.set_null, &[&bidx_col])?);
                }
                continue;
            }
            let mut bound = self.bind(value, column, "update")?;
            if value.is_null() {
                bound.marks.json = true;
            }
            args.push(bound);
            sets.push(fill(&c.set, &[&column.column, &args.len()])?);
            if let Some(bidx_col) = column.blind_index_column.as_deref() {
                let bidx_val = update
                    .get(&bidx_member(column))
                    .cloned()
                    .unwrap_or(Value::Null);
                args.push(Bound {
                    value: bidx_val,
                    marks: Marks::TEXT,
                });
                sets.push(fill(&c.set, &[&bidx_col, &args.len()])?);
            }
        }
        let only_list_ops = had_list_ops && ordinary_count == 0;
        if only_list_ops && active_list_ops.is_empty() {
            return Ok(UpdatePlan::ReadOnly {
                read: self.get_one(key)?,
                expected_fences,
            });
        }
        self.stamp(&mut sets, &update, &mut args)?;
        if sets.is_empty() {
            return Err(invalid(format!(
                "update {}: no fields to update",
                self.table.name
            )));
        }
        self.advance(&mut sets);
        for (fence, _, _) in &expected_fences {
            let prefix = format!("{} = ", fence.column);
            if !sets.iter().any(|set| set.starts_with(&prefix)) {
                sets.push(fence.bump.clone());
            }
        }
        args.push(key_bound);
        let s = &self.table.statements;
        let mut sql = fill(&s.update, &[&sets.join(", "), &args.len()])?;
        if let Some(version) = version_bound {
            args.push(version);
            sql.push_str(&fill(&s.version_fence, &[&args.len()])?);
        }
        for (fence, column, expected) in &expected_fences {
            args.push(self.bind(&Value::from(*expected), column, "expected_fences")?);
            sql.push_str(&format!(
                " AND {} = {}",
                fence.column,
                self.placeholder(args.len())?
            ));
        }
        for (column, rem_idx, add_idx, max) in max_guards {
            let max_i64 = i64::try_from(max).map_err(|_| {
                invalid(format!(
                    "update {}.{}: max is too large",
                    table.name, column.name
                ))
            })?;
            args.push(Bound {
                value: Value::from(max_i64),
                marks: Marks::TEXT,
            });
            let max_idx = args.len();
            let guard = match rem_idx {
                Some(rem_idx) => {
                    let clause =
                        self.require_list_clause(&c.list_patch_within_max, "listPatchWithinMax")?;
                    fill(
                        clause,
                        &[
                            &column.column,
                            &column.column,
                            &rem_idx,
                            &add_idx,
                            &column.column,
                            &max_idx,
                        ],
                    )?
                }
                None => {
                    let clause =
                        self.require_list_clause(&c.list_add_within_max, "listAddWithinMax")?;
                    fill(
                        clause,
                        &[&column.column, &add_idx, &column.column, &max_idx],
                    )?
                }
            };
            sql.push_str(&c.and);
            sql.push_str(&guard);
        }
        if only_list_ops && !changed_guards.is_empty() {
            sql.push_str(&c.and);
            sql.push_str(&fill(&c.group, &[&changed_guards.join(&c.or)])?);
        }
        sql.push_str(&s.live);
        self.append_tenant_and(table, &mut sql, &mut args)?;
        sql.push_str(&s.returning);
        Ok(UpdatePlan::Execute {
            statement: Statement { sql, args },
            list_ops: active_list_ops,
            only_list_ops,
            expected_fences,
        })
    }

    /// Checks whether a live row holds `key`, to tell a `@fenced` CAS conflict
    /// from a missing or deleted row (D119).
    pub(crate) fn fence_exists(&self, key: &Value) -> Result<Statement, Error> {
        let key_col = self.table.key_column();
        let placeholder = self.placeholder(1)?;
        let mut sql = format!(
            "SELECT 1 FROM {} WHERE {} = {placeholder}{}",
            self.table.table, key_col.column, self.table.statements.live
        );
        let mut args = vec![self.key(key)?];
        self.append_tenant_and(self.table, &mut sql, &mut args)?;
        Ok(Statement { sql, args })
    }

    /// Reads the current values of `columns` for a live behavior-table row
    /// (locked with `FOR UPDATE` on Postgres), so `update_one` can check
    /// `expected_fences` before calling the behaviors' core (D119).
    pub(crate) fn fence_read(
        &self,
        key: &Value,
        columns: &[&'a Column],
    ) -> Result<Statement, Error> {
        let key_col = self.table.key_column();
        let placeholder = self.placeholder(1)?;
        let cols: Vec<&str> = columns.iter().map(|col| col.column.as_str()).collect();
        let lock = match self.definition.dialect {
            Dialect::Postgres => " FOR UPDATE",
            Dialect::Sqlite => "",
        };
        let mut sql = format!(
            "SELECT {} FROM {} WHERE {} = {placeholder}{}",
            cols.join(", "),
            self.table.table,
            key_col.column,
            self.table.statements.live
        );
        let mut args = vec![self.key(key)?];
        self.append_tenant_and(self.table, &mut sql, &mut args)?;
        sql.push_str(lock);
        Ok(Statement { sql, args })
    }

    /// The read of the live row's `_version`, which tells a fenced
    /// write's miss from a conflict.
    pub(crate) fn version_of(&self, key: &Value) -> Result<Statement, Error> {
        let mut sql = self.table.statements.version.clone();
        let mut args = vec![self.key(key)?];
        self.append_tenant_and(self.table, &mut sql, &mut args)?;
        Ok(Statement { sql, args })
    }

    pub(crate) fn update_many(
        &self,
        filter: Option<&Values>,
        update: &Values,
    ) -> Result<Statement, Error> {
        if let Some(column) = self.table.encrypted().find(|column| {
            update
                .get(&column.name)
                .is_some_and(|value| !value.is_null())
        }) {
            return Err(invalid(format!(
                "update_many of {} cannot set {}, an Encrypted<T> field: each row's envelope is bound to its key; set it with update_one",
                self.table.name, column.name
            )));
        }
        let mut args = Vec::new();
        let mut sets = self.set_clauses(update, &mut args, None)?;
        self.stamp(&mut sets, update, &mut args)?;
        if sets.is_empty() {
            return Err(invalid(format!(
                "update {}: no fields to update",
                self.table.name
            )));
        }
        self.advance(&mut sets);
        let conditions = self.conditions_for(self.table, filter, &mut args, true)?;
        let where_ = self.live_where(self.where_of(&conditions), false);
        let sql = fill(
            &self.table.statements.update_many,
            &[&sets.join(", "), &where_],
        )?;
        Ok(Statement { sql, args })
    }

    fn unique_key(&self, name: &str) -> Result<&'a UniqueKey, Error> {
        self.table.unique_keys.get(name).ok_or_else(|| {
            let keys: Vec<&str> = self.table.unique_keys.keys().map(String::as_str).collect();
            invalid(format!(
                "{} has no unique key {name:?}; its keys are {}",
                self.table.name,
                keys.join("; ")
            ))
        })
    }

    /// The columns of the unique key `name`, in its fields' order.
    fn key_columns(&self, name: &str) -> Result<Vec<&'a Column>, Error> {
        name.split(',')
            .map(|field| {
                self.table
                    .columns
                    .iter()
                    .find(|column| column.field == field)
                    .ok_or_else(|| {
                        Error::Definition(format!(
                            "{}'s unique key {name} names no column {field}",
                            self.table.name
                        ))
                    })
            })
            .collect()
    }

    /// The read of the row that holds the unique key's value of `sealed`,
    /// an input as its insert binds it: by the key's columns, or, for a
    /// key over an expression, by the expression's value over them
    /// (D105). None when the input leaves a column of the key unset.
    fn held(
        &self,
        name: &str,
        key: &UniqueKey,
        sealed: &Values,
    ) -> Result<Option<Statement>, Error> {
        let tenant_id = self.require_tenant_id(self.table, false)?;
        let mut args = Vec::new();
        for column in self.key_columns(name)? {
            match self.insert_value(sealed, column)? {
                Some(bound) => args.push(bound),
                None => return Ok(None),
            }
        }
        if key.rows.is_empty() {
            if key.held.is_empty() {
                return Err(Error::Definition(format!(
                    "{}'s unique key {name}, over an expression, has no read of the row that holds it",
                    self.table.name
                )));
            }
            let mut sql = key.held.clone();
            self.append_tenant_and(self.table, &mut sql, &mut args)?;
            return Ok(Some(Statement { sql, args }));
        }
        let in_tuple = tenant_id.is_some() && self.unique_key_has_tenant_column(self.table, key);
        if let Some(tid) = tenant_id.filter(|_| in_tuple) {
            args.insert(0, self.tenant_bound(self.table, tid));
        }
        let mut placeholders = Vec::with_capacity(args.len());
        for n in 1..=args.len() {
            placeholders.push(self.placeholder(n)?);
        }
        let tuple = format!("({})", placeholders.join(", "));
        let mut sql = fill(&key.rows, &[&tuple])?;
        if !in_tuple {
            self.append_tenant_and(self.table, &mut sql, &mut args)?;
        }
        Ok(Some(Statement { sql, args }))
    }

    pub(crate) fn upsert_one(
        &self,
        input: &Values,
        on: &[&str],
        update: &Values,
        only_if_changed: bool,
    ) -> Result<UpsertPlan, Error> {
        let table = self.table;
        if table.behaviors.is_some() {
            return Err(Error::Definition(format!(
                "upsert_one of {}: a table that composes behaviors upserts through the core (D103), with core_upsert",
                table.name
            )));
        }
        let tenant_id = self.require_tenant_id(table, true)?;
        self.known_members(input, "upsert")?;
        let name = on.join(",");
        let key = self.unique_key(&name)?;
        let sealed = self.sealed(self.stamped(input)?, "upsert")?;
        let cells = self.insert_cells(&sealed)?;
        let tenant_col_name = table.tenant_column_name();
        let tenant_col_quoted = format!("\"{tenant_col_name}\"");
        let prepend_tenant = tenant_id.is_some()
            && !cells
                .iter()
                .any(|(column, _)| column.unquoted() == tenant_col_name);
        let extra = usize::from(prepend_tenant);
        let mut args = Vec::with_capacity(cells.len() + extra);
        let mut columns: Vec<&str> = Vec::with_capacity(cells.len() + extra);
        let mut placeholders = Vec::with_capacity(cells.len() + extra);
        if let Some(tid) = tenant_id.filter(|_| prepend_tenant) {
            columns.push(tenant_col_quoted.as_str());
            args.push(self.tenant_bound(table, tid));
            placeholders.push(self.placeholder(args.len())?);
        }
        for (column, bound) in cells {
            columns.push(column.sql_column());
            args.push(bound);
            placeholders.push(self.placeholder(args.len())?);
        }
        // An encrypted field the update sets is sealed under the key of
        // the row it updates, which only the upsert's statement names, so
        // a second statement sets it (D89).
        let mut plain = update.clone();
        let mut sealing = Values::new();
        for column in table.encrypted() {
            if let Some(value) = plain.remove(&column.name) {
                sealing.insert(column.name.clone(), value);
            }
        }
        let mut compared = (Vec::new(), Vec::new());
        let sets = self.set_clauses(&plain, &mut args, Some(&mut compared))?;
        let c = &self.definition.clauses;
        let s = &table.statements;
        let mut assignments = sets.clone();
        if sets.is_empty() {
            assignments.push(key.keep.clone());
        } else {
            self.stamp(&mut assignments, update, &mut args)?;
            self.advance(&mut assignments);
        }
        // The WHERE of the update: the live rows, the tenant predicate, and,
        // only if changed or for an update that sets nothing, the rows whose
        // columns differ from the values it sets, none when it compares none.
        let mut conditions = Vec::new();
        if table.soft_delete {
            conditions.push(s.live_condition.clone());
        }
        if let Some(cond) = self.tenant_condition(table, &mut args)? {
            conditions.push(cond);
        }
        if only_if_changed || sets.is_empty() {
            conditions.push(if compared.0.is_empty() {
                c.never.clone()
            } else {
                fill(
                    &c.changed,
                    &[&compared.0.join(", "), &compared.1.join(", ")],
                )?
            });
        }
        let tuple = format!("({})", placeholders.join(", "));
        let sql = fill(
            &s.upsert,
            &[
                &columns.join(", "),
                &tuple,
                &key.conflict,
                &assignments.join(", "),
                &self.where_of(&conditions),
            ],
        )?;
        let held = self.held(&name, key, &sealed)?;
        Ok(UpsertPlan {
            before: match self.definition.dialect {
                Dialect::Sqlite => held.clone(),
                Dialect::Postgres => None,
            },
            statement: Statement { sql, args },
            sets: !sets.is_empty(),
            held,
            sealing,
        })
    }

    /// An upsert of many rows (D89): each input inserted, or, when a row
    /// holds its value of the unique key `on`, each field `fields` names,
    /// by member or by field, set to the value the input would have
    /// inserted, its default or NULL for one it leaves unset; the stamps
    /// and fences as an update's. A batch is as many rows as one statement
    /// binds the parameters of, or `options.batch`. On a dialect whose
    /// VALUES take no DEFAULT, SQLite's, a batch is a statement per set of
    /// columns its inputs set, and the rows that hold its keys are read
    /// before them, which say which rows each inserted. Two inputs of one
    /// batch that hold one key are refused before anything runs, as
    /// Postgres refuses to change a row twice in one statement.
    pub(crate) fn upsert_many(
        &self,
        inputs: &[Values],
        on: &[&str],
        fields: &[&str],
        options: super::UpsertManyOptions,
    ) -> Result<UpsertManyPlan<'a>, Error> {
        let table = self.table;
        if table.behaviors.is_some() {
            return Err(invalid(format!(
                "upsert_many of {}: a table that composes behaviors upserts through the core (D103), a row at a time: upsert each with upsert_one",
                table.name
            )));
        }
        let tenant_id = self.require_tenant_id(table, true)?;
        let c = &self.definition.clauses;
        if c.set_excluded.is_empty() || c.excluded.is_empty() || self.definition.max_parameters == 0
        {
            return Err(Error::Definition(format!(
                "upsert_many of {}: the definition carries no upsert of many rows; regenerate the types crate",
                table.name
            )));
        }
        let name = on.join(",");
        let key = self.unique_key(&name)?;
        let key_columns = self.key_columns(&name)?;
        let expr = if key.rows.is_empty() {
            Some(self.parse_expression_key(&name, key, &key_columns)?)
        } else {
            None
        };
        let settable = |column: &&Column| !column.key && column.audit.is_none() && !column.internal;
        for named in fields {
            let found = table
                .columns
                .iter()
                .find(|column| column.name == *named || column.field == *named);
            if !found.is_some_and(|column| settable(&column)) {
                return Err(invalid(format!(
                    "upsert_many of {} sets the fields an update sets, not {named:?}",
                    table.name
                )));
            }
        }
        // In UpdateOne's order, whatever the order `fields` names them in:
        // the fields, then the relations' keys.
        let named = |column: &&Column| {
            fields
                .iter()
                .any(|named| column.name == *named || column.field == *named)
        };
        let chosen: Vec<&'a Column> = table
            .columns
            .iter()
            .filter(|column| column.relation.is_none())
            .chain(
                table
                    .columns
                    .iter()
                    .filter(|column| column.relation.is_some()),
            )
            .filter(settable)
            .filter(named)
            .collect();
        let (sealing, plain): (Vec<&'a Column>, Vec<&'a Column>) =
            chosen.into_iter().partition(|column| column.encrypted);
        if options.batch == Some(0) {
            return Err(invalid(format!(
                "upsert_many writes 1 or more {} rows a statement, not 0",
                table.name
            )));
        }
        let order = self.insert_order();
        let extra_tenant = usize::from(
            tenant_id.is_some()
                && !order
                    .iter()
                    .any(|column| column.unquoted() == table.tenant_column_name()),
        );
        let most = ((self.definition.max_parameters - UPSERT_STAMPS)
            / (order.len() + extra_tenant).max(1))
        .max(1);
        let batch = options.batch.unwrap_or(most).min(most);

        let mut rows = Vec::with_capacity(inputs.len());
        for input in inputs {
            self.known_members(input, "upsert")?;
            let sealed = self.sealed(self.stamped(input)?, "upsert")?;
            let mut cells = Vec::with_capacity(order.len());
            for column in &order {
                cells.push(self.insert_col_value(&sealed, *column)?);
            }
            rows.push(cells);
        }
        let key_at: Vec<usize> = key_columns
            .iter()
            .map(|column| {
                order
                    .iter()
                    .position(|c| matches!(c, InsertCol::Domain(d) if std::ptr::eq(*d, *column)))
                    .ok_or_else(|| {
                        Error::Definition(format!(
                            "{}'s unique key {name} has a column no insert writes",
                            table.name
                        ))
                    })
            })
            .collect::<Result<_, _>>()?;

        let mut batches = Vec::new();
        for (start, chunk) in rows.chunks(batch).enumerate() {
            let start = start * batch;
            let mut keys = Vec::with_capacity(chunk.len());
            let mut key_cells = Vec::with_capacity(chunk.len());
            for (i, cells) in chunk.iter().enumerate() {
                let held: Option<Vec<Bound>> = key_at.iter().map(|&at| cells[at].clone()).collect();
                let text = if expr.is_some() {
                    None
                } else {
                    match &held {
                        Some(bounds) => {
                            let mut parts = Vec::with_capacity(bounds.len());
                            for (column, bound) in key_columns.iter().zip(bounds) {
                                parts.push(key_text(column, &bound.value));
                            }
                            parts
                                .into_iter()
                                .collect::<Option<Vec<_>>>()
                                .map(|parts| parts.join("\u{1f}"))
                        }
                        None => None,
                    }
                };
                if let Some(text) = &text {
                    if let Some(first) = keys
                        .iter()
                        .position(|k: &Option<String>| k.as_ref() == Some(text))
                    {
                        return Err(invalid(format!(
                            "upsert_many of {}: inputs {} and {} of one statement hold one {name}, and an upsert changes a row once",
                            table.name,
                            start + first,
                            start + i
                        )));
                    }
                }
                keys.push(text);
                key_cells.push(held);
            }
            // One statement on a dialect whose VALUES take DEFAULT, else
            // one per set of columns the inputs set, in the order the
            // sets first appear.
            let mut groups: Vec<(Vec<bool>, Vec<usize>)> = Vec::new();
            for (i, cells) in chunk.iter().enumerate() {
                let set: Vec<bool> = if c.default.is_empty() {
                    cells.iter().map(Option::is_some).collect()
                } else {
                    Vec::new()
                };
                match groups.iter_mut().find(|(s, _)| *s == set) {
                    Some((_, members)) => members.push(i),
                    None => groups.push((set, vec![i])),
                }
            }
            let mut statements = Vec::with_capacity(groups.len());
            let expr_sql = expr.as_ref().map(|e| e.expr_sql.as_str());
            for (_, members) in groups {
                let group: Vec<&Vec<Option<Bound>>> = members.iter().map(|&i| &chunk[i]).collect();
                statements.push((
                    self.upsert_rows(
                        &order,
                        &group,
                        key,
                        &plain,
                        options.only_if_changed,
                        expr_sql,
                    )?,
                    members,
                ));
            }
            let before = match self.definition.dialect {
                Dialect::Sqlite if expr.is_none() => {
                    self.rows_of_keys(key, key_cells.iter().flatten())?
                }
                _ => None,
            };
            batches.push(UpsertBatch {
                inputs: (start..start + chunk.len()).collect(),
                keys,
                key_cells,
                before,
                statements,
            });
        }
        Ok(UpsertManyPlan {
            batches,
            sets: !plain.is_empty(),
            sealing,
            key,
            key_columns,
            expr,
        })
    }

    /// Validates a behavior-table `upsert_many` call and returns the chosen
    /// columns to apply from each input on conflict (D103, D104, D116).
    pub(crate) fn core_upsert_many(
        &self,
        on: &[&str],
        fields: &[&str],
        options: super::UpsertManyOptions,
    ) -> Result<Vec<&'a Column>, Error> {
        let table = self.table;
        if table.behaviors.as_ref().is_some_and(|b| b.no_upsert) {
            return Err(invalid(format!(
                "upsert_many of {}: the table's behaviors keep sub-tables or arm deadlines, so the table has no upserts in any language (D103); create the row with create_one",
                table.name
            )));
        }
        let name = on.join(",");
        let _ = self.unique_key(&name)?;
        if options.batch == Some(0) {
            return Err(invalid(format!(
                "upsert_many writes 1 or more {} rows a statement, not 0",
                table.name
            )));
        }
        let settable = |column: &&Column| !column.key && column.audit.is_none() && !column.internal;
        for named in fields {
            let found = table
                .columns
                .iter()
                .find(|column| column.name == *named || column.field == *named);
            let Some(column) = found.filter(|c| settable(c)) else {
                return Err(invalid(format!(
                    "upsert_many of {} sets the fields an update sets, not {named:?}",
                    table.name
                )));
            };
            if self.owned().contains(&column.name) {
                return Err(invalid(format!(
                    "upsert_many of {} sets the fields an update sets, not {}, which a behavior owns (D103): only its operations change it",
                    table.name, column.name
                )));
            }
        }
        let named = |column: &&Column| {
            fields
                .iter()
                .any(|named| column.name == *named || column.field == *named)
        };
        Ok(table
            .columns
            .iter()
            .filter(|column| column.relation.is_none())
            .chain(
                table
                    .columns
                    .iter()
                    .filter(|column| column.relation.is_some()),
            )
            .filter(settable)
            .filter(named)
            .collect())
    }

    /// Derives the SQL expression, Postgres cast types, batched evaluation
    /// query, and batched ordinality lookup query from `key.held` (D105), or
    /// takes them from `key.batch`.
    fn parse_expression_key(
        &self,
        name: &str,
        key: &UniqueKey,
        key_columns: &[&Column],
    ) -> Result<ParsedExpressionKey, Error> {
        if let Some(batch) = &key.batch {
            return Ok(ParsedExpressionKey {
                expr_sql: batch.key.clone(),
                col_types: (!batch.types.is_empty()).then(|| batch.types.clone()),
                eval_sql: batch.eval.clone(),
                rows_sql: batch.rows.clone(),
            });
        }
        let held = &key.held;
        if held.is_empty() {
            return Err(Error::Definition(format!(
                "{}'s unique key {name}, over an expression, has no read of the row that holds it",
                self.table.name
            )));
        }
        let where_marker = " WHERE (";
        let eq_marker = ") = (SELECT (";
        let where_idx = held.find(where_marker).ok_or_else(|| {
            Error::Definition(format!(
                "{}'s unique key {name}, over an expression, has an unrecognized held query",
                self.table.name
            ))
        })?;
        let expr_start = where_idx + where_marker.len();
        let eq_rel = held[expr_start..].find(eq_marker).ok_or_else(|| {
            Error::Definition(format!(
                "{}'s unique key {name}, over an expression, has an unrecognized held query",
                self.table.name
            ))
        })?;
        let eq_idx = expr_start + eq_rel;
        let expr_sql = held[expr_start..eq_idx].to_owned();
        let qual_cols = if self.table.statements.qualified_columns.is_empty() {
            self.table
                .columns
                .iter()
                .map(|c| c.qualified.as_str())
                .collect::<Vec<_>>()
                .join(", ")
        } else {
            self.table.statements.qualified_columns.clone()
        };
        let quoted_cols = key_columns
            .iter()
            .map(|c| c.column.as_str())
            .collect::<Vec<_>>()
            .join(", ");
        if self.definition.dialect == Dialect::Sqlite {
            let tail_marker = format!(") AS {})", self.table.table);
            let predicate_suffix = held[eq_idx..]
                .find(&tail_marker)
                .map(|pos| &held[eq_idx + pos + tail_marker.len()..])
                .unwrap_or("");
            let mut sqlite_cols = Vec::with_capacity(key_columns.len() + 1);
            sqlite_cols.push("column1 AS _ss_ord".to_owned());
            for (i, c) in key_columns.iter().enumerate() {
                sqlite_cols.push(format!("column{} AS {}", i + 2, c.column));
            }
            let sqlite_from = format!(
                "(SELECT {} FROM (VALUES %s)) AS {}",
                sqlite_cols.join(", "),
                self.table.table
            );
            return Ok(ParsedExpressionKey {
                eval_sql: format!(
                    "SELECT _ss_ord, CAST(({expr_sql}) AS TEXT) AS _upsert_key FROM {sqlite_from}"
                ),
                rows_sql: format!(
                    "WITH _ss_eval AS (SELECT _ss_ord, ({expr_sql}) AS _ss_key FROM {sqlite_from}) SELECT {qual_cols}, _ss_eval._ss_ord FROM _ss_eval JOIN {} ON ({expr_sql}) = _ss_eval._ss_key{predicate_suffix}",
                    self.table.table
                ),
                expr_sql,
                col_types: None,
            });
        }
        let values_marker = "FROM (VALUES (";
        let values_rel = held[eq_idx..].find(values_marker).ok_or_else(|| {
            Error::Definition(format!(
                "{}'s unique key {name}, over an expression, has an unrecognized VALUES cast list",
                self.table.name
            ))
        })?;
        let casts_start = eq_idx + values_rel + values_marker.len();
        let as_marker = format!(")) AS {} (", self.table.table);
        let as_rel = held[casts_start..].find(&as_marker).ok_or_else(|| {
            Error::Definition(format!(
                "{}'s unique key {name}, over an expression, has an unrecognized VALUES cast list",
                self.table.name
            ))
        })?;
        let casts_text = &held[casts_start..casts_start + as_rel];
        let col_types: Vec<String> = casts_text
            .split(", ")
            .map(|part| {
                part.rfind(" AS ")
                    .and_then(|pos| part.strip_suffix(')').map(|s| s[pos + 4..].to_owned()))
                    .unwrap_or_else(|| "TEXT".to_owned())
            })
            .collect();
        let tail_marker = format!(")) AS {} ({quoted_cols}))", self.table.table);
        let predicate_suffix = held[casts_start..]
            .find(&tail_marker)
            .map(|pos| &held[casts_start + pos + tail_marker.len()..])
            .unwrap_or("");
        let pg_alias_cols = format!("_ss_ord, {quoted_cols}");
        Ok(ParsedExpressionKey {
            eval_sql: format!(
                "SELECT _ss_ord, CAST(({expr_sql}) AS TEXT) AS _upsert_key FROM (VALUES %s) AS {} ({pg_alias_cols})",
                self.table.table
            ),
            rows_sql: format!(
                "WITH _ss_eval AS (SELECT _ss_ord, ({expr_sql}) AS _ss_key FROM (VALUES %s) AS {} ({pg_alias_cols})) SELECT {qual_cols}, _ss_eval._ss_ord FROM _ss_eval JOIN {} ON ({expr_sql}) = _ss_eval._ss_key{predicate_suffix}",
                self.table.table, self.table.table
            ),
            expr_sql,
            col_types: Some(col_types),
        })
    }

    /// Builds a batched expression-key VALUES query from `template`.
    fn expr_keys_statement<'k>(
        &self,
        template: &str,
        col_types: Option<&[String]>,
        keys: impl Iterator<Item = &'k Vec<Bound>>,
    ) -> Result<Option<Statement>, Error> {
        let mut args = Vec::new();
        let mut tuples = Vec::new();
        for (ord, cells) in keys.enumerate() {
            let mut parts = Vec::with_capacity(cells.len() + 1);
            parts.push(ord.to_string());
            for (j, cell) in cells.iter().enumerate() {
                args.push(cell.clone());
                let ph = self.placeholder(args.len())?;
                match col_types {
                    Some(types) => {
                        let ty = types.get(j).map(String::as_str).unwrap_or("TEXT");
                        parts.push(format!("CAST({ph} AS {ty})"));
                    }
                    None => parts.push(ph),
                }
            }
            tuples.push(format!("({})", parts.join(", ")));
        }
        if tuples.is_empty() {
            return Ok(None);
        }
        Ok(Some(Statement {
            sql: fill(template, &[&tuples.join(", ")])?,
            args,
        }))
    }

    /// Evaluates `expr` over `keys` in one batched query, returning `(_ss_ord, _upsert_key)`.
    pub(crate) fn eval_expr_keys<'k>(
        &self,
        expr: &ParsedExpressionKey,
        keys: impl Iterator<Item = &'k Vec<Bound>>,
    ) -> Result<Option<Statement>, Error> {
        self.expr_keys_statement(&expr.eval_sql, expr.col_types.as_deref(), keys)
    }

    /// Reads the rows holding `expr`'s evaluated values for `keys`, matched by `_ss_ord`.
    pub(crate) fn expr_rows_of_keys<'k>(
        &self,
        expr: &ParsedExpressionKey,
        keys: impl Iterator<Item = &'k Vec<Bound>>,
    ) -> Result<Option<Statement>, Error> {
        let Some(mut stmt) =
            self.expr_keys_statement(&expr.rows_sql, expr.col_types.as_deref(), keys)?
        else {
            return Ok(None);
        };
        if let Some(cond) = self.tenant_condition(self.table, &mut stmt.args)? {
            stmt.sql.push_str(&format!(" AND {cond}"));
        }
        Ok(Some(stmt))
    }

    /// Plans batched `UPDATE ... FROM (VALUES ...) RETURNING ...` statements
    /// for all non-inserted rows whose decrypted `Encrypted<T>` values differ
    /// from their inputs (D89).
    pub(crate) fn reseal_many(
        &self,
        matched: &[Option<Upserted<Values>>],
        inputs: &[Values],
        batch_inputs: &[usize],
        sealing: &[&Column],
    ) -> Result<Vec<ResealChunk>, Error> {
        if sealing.is_empty() {
            return Ok(Vec::new());
        }
        let mut col_used = vec![false; sealing.len()];
        let mut pending = Vec::new();
        for (i, slot) in matched.iter().enumerate() {
            let Some(upserted) = slot.as_ref() else {
                continue;
            };
            if upserted.status == UpsertStatus::Inserted {
                continue;
            }
            let input = &inputs[batch_inputs[i]];
            let id = upserted
                .row
                .get(&self.table.key)
                .cloned()
                .unwrap_or(Value::Null);
            let mut values = vec![None; sealing.len()];
            let mut bidx = vec![None; sealing.len()];
            let mut set = vec![false; sealing.len()];
            let mut row_changed = false;
            for (k, column) in sealing.iter().enumerate() {
                let wanted = input.get(&column.name).cloned().unwrap_or(Value::Null);
                let held = upserted.row.get(&column.name).filter(|v| !v.is_null());
                let same = match held {
                    None => wanted.is_null(),
                    Some(v) => v == &wanted,
                };
                if same {
                    continue;
                }
                if wanted.is_null() {
                    if column.required {
                        return Err(invalid(format!(
                            "upsert {}: {} cannot be null",
                            self.table.name, column.name
                        )));
                    }
                } else {
                    let sealed_val = self.seal(column, &wanted, &id, "upsert")?;
                    values[k] = sealed_val.as_str().map(str::to_owned);
                    if column.blind_index_column.is_some() {
                        bidx[k] = Some(self.blind_index_token(column, &wanted, "upsert")?);
                    }
                }
                set[k] = true;
                col_used[k] = true;
                row_changed = true;
            }
            if row_changed {
                let key_bound = self.key(&id)?;
                let key_str = text_of_value(&id);
                pending.push(PendingReseal {
                    idx: i,
                    key_bound,
                    key_str,
                    values,
                    bidx,
                    set,
                });
            }
        }
        if pending.is_empty() {
            return Ok(Vec::new());
        }
        let mut active_cols = Vec::new();
        let mut partial = vec![false; sealing.len()];
        let mut params_per_row = 1usize;
        for (k, &used) in col_used.iter().enumerate() {
            if !used {
                continue;
            }
            active_cols.push(k);
            params_per_row += 1;
            if sealing[k].blind_index_column.is_some() {
                params_per_row += 1;
            }
            if pending.iter().any(|p| !p.set[k]) {
                partial[k] = true;
                params_per_row += 1;
            }
        }
        let max_params = if self.definition.max_parameters == 0 {
            65_535
        } else {
            self.definition.max_parameters
        };
        let max_rows = ((max_params.saturating_sub(1)) / params_per_row).max(1);
        let mut v_cols = Vec::with_capacity(params_per_row);
        v_cols.push("_ss_key".to_owned());
        for (col_pos, &k) in active_cols.iter().enumerate() {
            v_cols.push(format!("_ss_v{col_pos}"));
            if sealing[k].blind_index_column.is_some() {
                v_cols.push(format!("_ss_b{col_pos}"));
            }
            if partial[k] {
                v_cols.push(format!("_ss_set{col_pos}"));
            }
        }
        let mut chunks = Vec::new();
        for sub in pending.chunks(max_rows) {
            chunks.push(self.build_reseal_chunk(
                sub,
                sealing,
                &active_cols,
                &partial,
                &v_cols,
                params_per_row,
            )?);
        }
        Ok(chunks)
    }

    fn build_reseal_chunk(
        &self,
        sub: &[PendingReseal],
        sealing: &[&Column],
        active_cols: &[usize],
        partial: &[bool],
        v_cols: &[String],
        params_per_row: usize,
    ) -> Result<ResealChunk, Error> {
        let key_col = self.table.key_column();
        let sqlite = self.definition.dialect == Dialect::Sqlite;
        let s = &self.table.statements;
        let mut args = Vec::new();
        let mut tuples = Vec::with_capacity(sub.len());
        let mut expected = Vec::with_capacity(sub.len());
        for p in sub {
            let mut parts = Vec::with_capacity(params_per_row);
            args.push(p.key_bound.clone());
            let key_ph = self.placeholder(args.len())?;
            if sqlite {
                parts.push(key_ph);
            } else {
                let key_type = if key_col.uuid {
                    "UUID"
                } else if key_col.numeric {
                    "NUMERIC"
                } else if p.key_bound.value.is_number() {
                    "BIGINT"
                } else {
                    "TEXT"
                };
                parts.push(format!("CAST({key_ph} AS {key_type})"));
            }
            for &k in active_cols {
                let val = match &p.values[k] {
                    Some(s) => Value::String(s.clone()),
                    None => Value::Null,
                };
                args.push(Bound {
                    value: val,
                    marks: Marks::TEXT,
                });
                let val_ph = self.placeholder(args.len())?;
                parts.push(if sqlite {
                    val_ph
                } else {
                    format!("CAST({val_ph} AS TEXT)")
                });
                if sealing[k].blind_index_column.is_some() {
                    let bval = match &p.bidx[k] {
                        Some(s) => Value::String(s.clone()),
                        None => Value::Null,
                    };
                    args.push(Bound {
                        value: bval,
                        marks: Marks::TEXT,
                    });
                    let bidx_ph = self.placeholder(args.len())?;
                    parts.push(if sqlite {
                        bidx_ph
                    } else {
                        format!("CAST({bidx_ph} AS TEXT)")
                    });
                }
                if partial[k] {
                    if sqlite {
                        args.push(Bound {
                            value: Value::from(i64::from(p.set[k])),
                            marks: Marks::TEXT,
                        });
                        parts.push(self.placeholder(args.len())?);
                    } else {
                        args.push(Bound {
                            value: Value::Bool(p.set[k]),
                            marks: Marks {
                                boolean: true,
                                ..Marks::TEXT
                            },
                        });
                        let set_ph = self.placeholder(args.len())?;
                        parts.push(format!("CAST({set_ph} AS BOOLEAN)"));
                    }
                }
            }
            tuples.push(format!("({})", parts.join(", ")));
            expected.push((p.idx, p.key_str.clone()));
        }
        let mut set_clauses = Vec::with_capacity(active_cols.len() + 4);
        for (col_pos, &k) in active_cols.iter().enumerate() {
            let column = sealing[k];
            if partial[k] {
                set_clauses.push(format!(
                    "{} = CASE WHEN _v._ss_set{col_pos} THEN _v._ss_v{col_pos} ELSE {} END",
                    column.column, column.qualified
                ));
                if let Some(bidx_col) = column.blind_index_column.as_deref() {
                    let bidx_qual = column.blind_index_qualified.as_deref().unwrap_or(bidx_col);
                    set_clauses.push(format!(
                        "{bidx_col} = CASE WHEN _v._ss_set{col_pos} THEN _v._ss_b{col_pos} ELSE {bidx_qual} END"
                    ));
                }
            } else {
                set_clauses.push(format!("{} = _v._ss_v{col_pos}", column.column));
                if let Some(bidx_col) = column.blind_index_column.as_deref() {
                    set_clauses.push(format!("{bidx_col} = _v._ss_b{col_pos}"));
                }
            }
        }
        self.stamp(&mut set_clauses, &Values::new(), &mut args)?;
        self.advance(&mut set_clauses);
        let tenant_and = match self.tenant_condition(self.table, &mut args)? {
            Some(cond) => format!(" AND {cond}"),
            None => String::new(),
        };
        let sql = if sqlite {
            format!(
                "WITH _v({}) AS (VALUES {}) UPDATE {} SET {} FROM _v WHERE {} = _v._ss_key{}{tenant_and} RETURNING {}",
                v_cols.join(", "),
                tuples.join(", "),
                self.table.table,
                set_clauses.join(", "),
                key_col.qualified,
                s.live,
                s.columns
            )
        } else {
            format!(
                "UPDATE {} SET {} FROM (VALUES {}) AS _v({}) WHERE {} = _v._ss_key{}{tenant_and} RETURNING {}",
                self.table.table,
                set_clauses.join(", "),
                tuples.join(", "),
                v_cols.join(", "),
                key_col.qualified,
                s.live,
                s.columns
            )
        };
        Ok(ResealChunk {
            statement: Statement { sql, args },
            expected,
        })
    }

    /// The upsert of `rows`, each a cell per column of `order`: the insert
    /// of the columns any row sets, DEFAULT for a cell one leaves unset,
    /// and on a conflict on `key` each of `fields` set from the row it
    /// would have inserted, with the stamps and the fences; or, when it
    /// sets none, an update that compares nothing, which leaves each row a
    /// key holds as it is. Its WHERE holds the live rows, and, only if
    /// changed, those whose `fields` differ from the row's.
    fn upsert_rows(
        &self,
        order: &[InsertCol<'a>],
        rows: &[&Vec<Option<Bound>>],
        key: &UniqueKey,
        fields: &[&'a Column],
        only_if_changed: bool,
        expr_sql: Option<&str>,
    ) -> Result<Statement, Error> {
        let tenant_id = self.require_tenant_id(self.table, true)?;
        let c = &self.definition.clauses;
        let inserted: Vec<bool> = (0..order.len())
            .map(|i| rows.iter().any(|row| row[i].is_some()))
            .collect();
        let tenant_col_name = self.table.tenant_column_name();
        let tenant_col_quoted = format!("\"{tenant_col_name}\"");
        let prepend_tenant = tenant_id.is_some()
            && !order
                .iter()
                .zip(&inserted)
                .any(|(column, ins)| *ins && column.unquoted() == tenant_col_name);
        let mut columns: Vec<&str> = Vec::with_capacity(order.len() + usize::from(prepend_tenant));
        if prepend_tenant {
            columns.push(tenant_col_quoted.as_str());
        }
        columns.extend(
            order
                .iter()
                .zip(&inserted)
                .filter(|(_, inserted)| **inserted)
                .map(|(column, _)| column.sql_column()),
        );
        let mut args = Vec::new();
        let mut tuples = Vec::with_capacity(rows.len());
        for row in rows {
            let mut cells = Vec::with_capacity(columns.len());
            if let Some(tid) = tenant_id.filter(|_| prepend_tenant) {
                args.push(self.tenant_bound(self.table, tid));
                cells.push(self.placeholder(args.len())?);
            }
            for (cell, inserted) in row.iter().zip(&inserted) {
                if !inserted {
                    continue;
                }
                match cell {
                    Some(bound) => {
                        args.push(bound.clone());
                        cells.push(self.placeholder(args.len())?);
                    }
                    None => cells.push(c.default.clone()),
                }
            }
            tuples.push(format!("({})", cells.join(", ")));
        }
        let mut assignments = Vec::with_capacity(fields.len() + 2);
        let mut current = Vec::with_capacity(fields.len());
        let mut next = Vec::with_capacity(fields.len());
        for column in fields {
            assignments.push(fill(&c.set_excluded, &[&column.column, &column.column])?);
            current.push(column.qualified.clone());
            next.push(fill(&c.excluded, &[&column.column])?);
        }
        let s = &self.table.statements;
        let mut conditions = Vec::new();
        if self.table.soft_delete {
            conditions.push(s.live_condition.clone());
        }
        if let Some(cond) = self.tenant_condition(self.table, &mut args)? {
            conditions.push(cond);
        }
        if assignments.is_empty() {
            assignments.push(key.keep.clone());
            conditions.push(c.never.clone());
        } else {
            self.stamp(&mut assignments, &Values::new(), &mut args)?;
            self.advance(&mut assignments);
            if only_if_changed {
                conditions.push(fill(&c.changed, &[&current.join(", "), &next.join(", ")])?);
            }
        }
        let mut sql = fill(
            &s.upsert,
            &[
                &columns.join(", "),
                &tuples.join(", "),
                &key.conflict,
                &assignments.join(", "),
                &self.where_of(&conditions),
            ],
        )?;
        if let Some(expr) = expr_sql {
            sql.push_str(&format!(", CAST(({expr}) AS TEXT) AS _upsert_key"));
        }
        Ok(Statement { sql, args })
    }

    /// The read of the rows that hold the keys of `keys`, each the cells
    /// of a unique key's columns, among the rows the key's index holds;
    /// none for no key.
    pub(crate) fn rows_of_keys<'k>(
        &self,
        key: &UniqueKey,
        keys: impl Iterator<Item = &'k Vec<Bound>>,
    ) -> Result<Option<Statement>, Error> {
        let tenant_id = self.require_tenant_id(self.table, false)?;
        let in_tuple = tenant_id.is_some() && self.unique_key_has_tenant_column(self.table, key);
        let mut args = Vec::new();
        let mut tuples = Vec::new();
        for cells in keys {
            let mut placeholders = Vec::with_capacity(cells.len() + usize::from(in_tuple));
            if let Some(tid) = tenant_id.filter(|_| in_tuple) {
                args.push(self.tenant_bound(self.table, tid));
                placeholders.push(self.placeholder(args.len())?);
            }
            for cell in cells {
                args.push(cell.clone());
                placeholders.push(self.placeholder(args.len())?);
            }
            tuples.push(format!("({})", placeholders.join(", ")));
        }
        if tuples.is_empty() {
            return Ok(None);
        }
        let mut sql = fill(&key.rows, &[&tuples.join(", ")])?;
        if !in_tuple {
            self.append_tenant_and(self.table, &mut sql, &mut args)?;
        }
        Ok(Some(Statement { sql, args }))
    }

    /// A delete of the live row whose key is `key`: a soft-deletable
    /// table's stamped, any other's removed.
    pub(crate) fn delete_one(
        &self,
        key: &Value,
        options: &WriteOptions,
    ) -> Result<DeletePlan, Error> {
        self.refuse_expected_fences(options, "delete_one")?;
        let _ = self.require_tenant_id(self.table, false)?;
        if !self.table.soft_delete {
            return self.hard_delete_one(key, options);
        }
        let user = self.require_user()?;
        let key = self.key(key)?;
        let s = &self.table.statements;
        let mut args = vec![Bound {
            value: Value::String(self.session.now()),
            marks: Marks::TIMESTAMP,
        }];
        if let Some(deleted_by) = self.table.audit("deletedBy") {
            args.push(self.bind(&Value::String(user), deleted_by, "deletedBy")?);
        }
        args.push(key);
        let mut sql = match self.version(options)? {
            Some(version) => {
                args.push(version);
                s.soft_delete_if_version.clone()
            }
            None => s.soft_delete.clone(),
        };
        self.append_tenant_and(self.table, &mut sql, &mut args)?;
        Ok(DeletePlan {
            statement: Statement { sql, args },
            clear: None,
        })
    }

    /// A restore of the deleted row whose key is `key` (#1042, #1360): its
    /// deletedAt and deletedBy cleared, and `patch`'s own fields set, in one
    /// statement, held as an update's are. One that failed on a unique key
    /// another live row took could not be patched past it in two. It asks
    /// for an acting user, as the delete does.
    pub(crate) fn restore_one(
        &self,
        key: &Value,
        patch: &Values,
        options: &WriteOptions,
    ) -> Result<Statement, Error> {
        self.refuse_expected_fences(options, "restore")?;
        let table = self.table;
        let s = &table.statements;
        self.deleted_condition("restore")?;
        self.require_user()?;
        let key_bound = self.key(key)?;
        let version = self.version(options)?;
        self.check_restore_members(patch)?;
        let patch = self.sealed_update(patch.clone(), key, "restore")?;
        let mut args = Vec::new();
        let mut sets = self.set_clauses(&patch, &mut args, None)?;
        // A restore that sets nothing leaves the row as its delete found
        // it, so only one with a patch stamps who updated it.
        if !sets.is_empty() {
            self.stamp(&mut sets, &patch, &mut args)?;
        }
        for role in ["deletedAt", "deletedBy"] {
            if let Some(column) = table.audit(role) {
                sets.push(fill(&self.definition.clauses.set_null, &[&column.column])?);
            }
        }
        self.advance(&mut sets);
        args.push(key_bound);
        let mut sql = fill(&s.update, &[&sets.join(", "), &args.len()])?;
        if let Some(version) = version {
            args.push(version);
            sql.push_str(&fill(&s.version_fence, &[&args.len()])?);
        }
        sql.push_str(&s.deleted);
        self.append_tenant_and(table, &mut sql, &mut args)?;
        sql.push_str(&s.returning);
        Ok(Statement { sql, args })
    }

    /// Refuses a restore's patch a member an update takes none of, and a
    /// change of a list, which an update alone takes.
    fn check_restore_members(&self, patch: &Values) -> Result<(), Error> {
        self.check_update_members(patch)?;
        let table = self.table;
        for (member, value) in patch {
            let delta = value.is_object()
                && table
                    .column(member)
                    .is_some_and(|column| !column.json && !column.point);
            if delta {
                return Err(invalid(format!(
                    "restore {}: {member} takes a list, not a change of one, which update_one takes",
                    table.name
                )));
            }
        }
        Ok(())
    }

    /// The read of the `_version` of the row whose key is `key`, deleted,
    /// which tells a fenced restore's miss from a conflict.
    pub(crate) fn deleted_version_of(&self, key: &Value) -> Result<Statement, Error> {
        let table = self.table;
        let mut sql = format!(
            "SELECT _version FROM {} WHERE {}{}",
            table.table,
            fill(
                &self.definition.clauses.eq,
                &[&table.key_column().column, &1]
            )?,
            table.statements.deleted
        );
        let mut args = vec![self.key(key)?];
        self.append_tenant_and(table, &mut sql, &mut args)?;
        Ok(Statement { sql, args })
    }

    /// A removal of the row whose key is `key`, deleted or not. A
    /// versioned table with an actor column's follows the statement that
    /// sets the transaction's history actor, whose parameter is the acting
    /// user, which the history trigger reads the tombstone's actor from.
    pub(crate) fn hard_delete_one(
        &self,
        key: &Value,
        options: &WriteOptions,
    ) -> Result<DeletePlan, Error> {
        self.refuse_expected_fences(options, "hard_delete_one")?;
        let s = &self.table.statements;
        let mut args = Vec::new();
        let mut prefix = "";
        let mut clear = None;
        if self.table.history_actor {
            args.push(Bound {
                value: self.user().map_or(Value::Null, Value::String),
                marks: Marks::TEXT,
            });
            prefix = &self.definition.history_actor_cte;
            clear = Some(Statement {
                sql: self.definition.clear_history_actor.clone(),
                args: Vec::new(),
            });
        }
        args.push(self.key(key)?);
        let delete = match self.version(options)? {
            Some(version) => {
                args.push(version);
                &s.delete_if_version
            }
            None => &s.delete,
        };
        let mut sql = format!("{prefix}{delete}");
        self.append_tenant_and(self.table, &mut sql, &mut args)?;
        Ok(DeletePlan {
            statement: Statement { sql, args },
            clear,
        })
    }

    /// The read of the live row whose key is `key`.
    pub(crate) fn get_one(&self, key: &Value) -> Result<Statement, Error> {
        let s = &self.table.statements;
        let mut sql = format!("{}{}", s.get_one, s.live);
        let mut args = vec![self.key(key)?];
        self.append_tenant_and(self.table, &mut sql, &mut args)?;
        Ok(Statement { sql, args })
    }

    // ---- Behaviors (D103) ----

    /// An upsert of a table that composes behaviors (D103, D116): the read
    /// of the rows that hold the input's value of the unique key `on`, after
    /// which the repository runs the core's create of the input, or the
    /// core's update of the row that holds it. The input and the update are
    /// checked before anything is read: a member the table has no column
    /// for, a field the update sets that a behavior owns, which only the
    /// behavior's operations change, and a value its column refuses.
    pub(crate) fn core_upsert(
        &self,
        input: &Values,
        on: &[&str],
        update: &Values,
    ) -> Result<CoreUpsertPlan, Error> {
        let table = self.table;
        if table.behaviors.as_ref().is_some_and(|b| b.no_upsert) {
            return Err(invalid(format!(
                "upsert_one of {}: the table's behaviors keep sub-tables or arm deadlines, so the table has no upserts in any language (D103); create the row with create_one",
                table.name
            )));
        }
        self.known_members(input, "upsert")?;
        if let Some(member) = update.keys().find(|member| self.owned().contains(member)) {
            return Err(invalid(format!(
                "upsert_one of {} sets the fields an update sets, not {member}, which a behavior owns (D103): only its operations change it",
                table.name
            )));
        }
        let name = on.join(",");
        let key = self.unique_key(&name)?;
        let sets = self.set_clauses(update, &mut Vec::new(), None)?;
        Ok(CoreUpsertPlan {
            held: self.held(&name, key, &self.stamped(input)?)?,
            sets: !sets.is_empty(),
        })
    }

    /// The read of the live row whose key is `key` when a column `update`
    /// sets holds another value than the one it sets, as the database
    /// compares them, for an upsert only if changed (D89): none when the
    /// update sets no column the database can compare, an encrypted one's
    /// envelope being bound to its row.
    pub(crate) fn changed(&self, key: &Value, update: &Values) -> Result<Option<Statement>, Error> {
        let mut plain = update.clone();
        for column in self.table.encrypted() {
            plain.remove(&column.name);
        }
        let c = &self.definition.clauses;
        let key_column = self.table.key_column();
        let mut args = vec![self.key(key)?];
        let mut compared = (Vec::new(), Vec::new());
        self.set_clauses(&plain, &mut args, Some(&mut compared))?;
        if compared.0.is_empty() {
            return Ok(None);
        }
        let mut conditions = vec![
            fill(&c.eq, &[&key_column.qualified, &1])?,
            fill(
                &c.changed,
                &[&compared.0.join(", "), &compared.1.join(", ")],
            )?,
        ];
        if let Some(cond) = self.tenant_condition(self.table, &mut args)? {
            conditions.push(cond);
        }
        let where_ = self.live_where(self.where_of(&conditions), false);
        let s = &self.table.statements;
        Ok(Some(Statement {
            sql: fill(&s.find_one, &[&s.columns, &where_, &""])?,
            args,
        }))
    }

    /// The read of the live rows `filter` finds, in the key's order, every
    /// one of them: the rows an update of many of a table that composes
    /// behaviors updates through the core, a row at a time (D103, D116).
    pub(crate) fn rows_of(&self, filter: Option<&Values>) -> Result<Statement, Error> {
        let mut args = Vec::new();
        let conditions = self.conditions_for(self.table, filter, &mut args, true)?;
        let where_ = self.live_where(self.where_of(&conditions), false);
        let s = &self.table.statements;
        let order = self.order_by(&[OrderBy::asc(self.table.key.clone())])?;
        let sql = fill(&s.find_many, &[&s.qualified_columns, &where_, &order, &""])?;
        Ok(Statement { sql, args })
    }

    /// The members of the columns the table's behaviors own.
    fn owned(&self) -> &[String] {
        self.table
            .behaviors
            .as_ref()
            .map_or(&[], |behaviors| behaviors.owned.as_slice())
    }

    /// The fields of `input` as the core reads them, by unquoted column:
    /// each column's member the input names but an encrypted one, whose
    /// plaintext the core has no use for, as the TypeScript repositories
    /// hand it an input's.
    fn core_fields(&self, input: &Values) -> Values {
        let mut fields = Values::new();
        for column in &self.table.columns {
            if column.encrypted {
                continue;
            }
            if let Some(value) = input.get(&column.name) {
                fields.insert(column.unquoted().to_owned(), value.clone());
            }
        }
        fields
    }

    /// A create of a row through the core: its fields, and its own
    /// columns as the insert binds them, every column a create writes but
    /// the key, which the command names, and the owned columns, which the
    /// core sets.
    pub(crate) fn core_create(&self, input: &Values) -> Result<CoreCreate<'a>, Error> {
        let tenant_id = self.require_tenant_id(self.table, true)?;
        self.known_members(input, "create")?;
        let sealed = self.sealed(self.stamped(input)?, "create")?;
        let table = self.table;
        let owned = self.owned();
        let mut columns = Vec::new();
        if let Some(tid) = tenant_id {
            let tenant_col = table.tenant_column_name();
            if !table.columns.iter().any(|c| c.unquoted() == tenant_col) {
                columns.push((tenant_col.to_owned(), Some(self.tenant_bound(table, tid))));
            }
        }
        for column in &table.columns {
            if column.key || !Self::insertable(column) || owned.contains(&column.name) {
                continue;
            }
            if let Some(bound) = self.insert_value(&sealed, column)? {
                columns.push((column.unquoted().to_owned(), Some(bound)));
            }
        }
        let key = match sealed.get(&table.key) {
            None | Some(Value::Null) => None,
            Some(Value::String(text)) if text.is_empty() => None,
            Some(key) => Some(self.wire_key(key)?),
        };
        Ok(CoreCreate {
            table,
            key,
            fields: self.core_fields(&sealed),
            columns,
            caller: self.session.caller(),
            params: Values::new(),
            session: self.session,
        })
    }

    /// What a write of a row through the core sets of its own: `sealed`'s
    /// fields as the core reads them, its columns as the write binds them, an
    /// owned column left to the core, which refuses it, and its changes of
    /// lists. `what` names the write in a refusal.
    fn core_sets(&self, sealed: &Values, what: &str) -> Result<CoreSets, Error> {
        let owned = self.owned();
        let table = self.table;
        let mut columns = Vec::new();
        let mut list_ops = BTreeMap::new();
        let mut list_op_unquoted: Vec<&str> = Vec::new();
        for column in &self.table.columns {
            if column.key
                || column.audit.is_some()
                || column.internal
                || owned.contains(&column.name)
            {
                continue;
            }
            let Some(value) = sealed.get(&column.name) else {
                continue;
            };
            if let Value::Object(map) = value {
                if !column.json && !column.point {
                    let op = parse_list_op(&table.name, column, map)?;
                    list_ops.insert(
                        column.field.clone(),
                        ListOp {
                            add: op.add,
                            remove: op.remove,
                            max: op.max,
                        },
                    );
                    list_op_unquoted.push(column.unquoted());
                    continue;
                }
            }
            if value.is_null() && !column.json_null() {
                if column.required {
                    return Err(invalid(format!(
                        "{what} {}: {} cannot be null",
                        table.name, column.name
                    )));
                }
                columns.push((column.unquoted().to_owned(), None));
                continue;
            }
            columns.push((
                column.unquoted().to_owned(),
                Some(self.bind(value, column, what)?),
            ));
        }
        let mut fields = self.core_fields(sealed);
        for unquoted in list_op_unquoted {
            fields.remove(unquoted);
        }
        Ok(CoreSets {
            fields,
            columns,
            list_ops,
        })
    }

    /// An update of a row through the core: the fields it sets, its own
    /// columns as the update binds them, with updatedBy, and updatedAt,
    /// which takes the database's clock; an owned column is left to the
    /// core, which refuses it.
    pub(crate) fn core_update<'p>(
        &self,
        key: &Value,
        update: &Values,
        options: &'p WriteOptions,
    ) -> Result<CoreUpdate<'p>, Error>
    where
        'a: 'p,
    {
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        let expected_fences = self.resolve_expected_fences(options, update)?;
        let sealed = self.sealed_update(update.clone(), key, "update")?;
        let CoreSets {
            fields,
            mut columns,
            list_ops,
        } = self.core_sets(&sealed, "update")?;
        if fields.is_empty() && columns.is_empty() && list_ops.is_empty() {
            return Err(invalid(format!(
                "update {}: no fields to update",
                table.name
            )));
        }
        for (_, column, expected) in expected_fences {
            columns.push((
                column.unquoted().to_owned(),
                Some(self.bind(&Value::from(expected + 1), column, "expected_fences")?),
            ));
        }
        if let Some(updated_by) = table.audit("updatedBy") {
            let by = match sealed
                .get(&updated_by.name)
                .filter(|value| !value.is_null())
            {
                Some(by) => Some(by.clone()),
                None => self.user().map(Value::String),
            };
            match by {
                Some(by) => columns.push((
                    updated_by.unquoted().to_owned(),
                    Some(self.bind(&by, updated_by, "updatedBy")?),
                )),
                None if self.definition.require_updated_by => return Err(Error::NoUser),
                None => {}
            }
        }
        Ok(CoreUpdate {
            table,
            key: self.wire_key(key)?,
            fields,
            columns,
            list_ops,
            now: self.now_columns(),
            preconditions: options.preconditions.as_ref(),
            caller: self.session.caller(),
            session: self.session,
        })
    }

    /// A restore of the deleted row whose key is `key` through the core
    /// (#1360), `patch` checked and bound as [`Self::restore_one`] checks and
    /// binds it: the row's stamp of an update is apart, since a behavior's
    /// own patch may change a field where the caller's changes none.
    pub(crate) fn core_restore<'p>(
        &self,
        key: &Value,
        patch: &Values,
        options: &'p WriteOptions,
    ) -> Result<CoreRestore<'p>, Error>
    where
        'a: 'p,
    {
        self.refuse_expected_fences(options, "restore")?;
        self.deleted_condition("restore")?;
        let user = self.require_user()?;
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        self.check_restore_members(patch)?;
        // The version is checked here as any fenced write's is, and the core
        // compares it with the row it reads.
        let _ = self.version(options)?;
        let sealed = self.sealed_update(patch.clone(), key, "restore")?;
        let CoreSets {
            fields, columns, ..
        } = self.core_sets(&sealed, "restore")?;
        let mut stamps = Vec::new();
        if let Some(updated_by) = table.audit("updatedBy") {
            let by = sealed
                .get(&updated_by.name)
                .filter(|value| !value.is_null())
                .cloned()
                .unwrap_or(Value::String(user));
            stamps.push((
                updated_by.unquoted().to_owned(),
                Some(self.bind(&by, updated_by, "updatedBy")?),
            ));
        }
        let clear = table.audit("deletedBy").map(|by| by.unquoted().to_owned());
        Ok(CoreRestore {
            table,
            key: self.wire_key(key)?,
            fields,
            columns,
            clear: clear.into_iter().collect(),
            stamps,
            now: self.now_columns(),
            expected_version: options.expected_version,
            preconditions: options.preconditions.as_ref(),
            caller: self.session.caller(),
            session: self.session,
        })
    }

    /// A delete of a row through the core: a soft-deletable table's live
    /// row stamped deleted in place of deleted, unless `hard`, which removes
    /// the row whatever the table.
    pub(crate) fn core_delete<'p>(
        &self,
        key: &Value,
        options: &'p WriteOptions,
        hard: bool,
    ) -> Result<CoreDelete<'p>, Error>
    where
        'a: 'p,
    {
        self.refuse_expected_fences(options, "delete_one")?;
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        let soft_delete = if table.soft_delete && !hard {
            let user = self.require_user()?;
            let mut stamps = Vec::new();
            if let Some(deleted_at) = table.audit("deletedAt") {
                stamps.push((
                    deleted_at.unquoted().to_owned(),
                    Some(Bound {
                        value: Value::String(self.session.now()),
                        marks: Marks::TIMESTAMP,
                    }),
                ));
            }
            if let Some(deleted_by) = table.audit("deletedBy") {
                stamps.push((
                    deleted_by.unquoted().to_owned(),
                    Some(self.bind(&Value::String(user), deleted_by, "deletedBy")?),
                ));
            }
            Some(stamps)
        } else {
            None
        };
        Ok(CoreDelete {
            table,
            key: self.wire_key(key)?,
            soft_delete,
            preconditions: options.preconditions.as_ref(),
            caller: self.session.caller(),
            session: self.session,
        })
    }

    /// An operation of one of the table's behaviors on a row, through the
    /// core: its parameters, and the stamps its write of the row sets,
    /// updatedAt and, when the repositories act as a user, updatedBy, as
    /// the TypeScript repositories' operations stamp them.
    pub(crate) fn core_operation<'p>(
        &self,
        member: &'p str,
        operation: &'p str,
        key: &Value,
        params: &Value,
        options: &'p WriteOptions,
    ) -> Result<CoreOperation<'p>, Error>
    where
        'a: 'p,
    {
        self.refuse_expected_fences(options, "operation")?;
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        if table.behaviors.is_none() {
            return Err(invalid(format!(
                "{} composes no behaviors (D103), so it has no operation {member}.{operation}",
                table.name
            )));
        }
        let mut columns = Vec::new();
        if let (Some(updated_by), Some(user)) = (table.audit("updatedBy"), self.user()) {
            columns.push((
                updated_by.unquoted().to_owned(),
                Some(self.bind(&Value::String(user), updated_by, "updatedBy")?),
            ));
        }
        let mut created_columns = columns.clone();
        if let (Some(created_by), Some(user)) = (table.audit("createdBy"), self.user()) {
            created_columns.push((
                created_by.unquoted().to_owned(),
                Some(self.bind(&Value::String(user), created_by, "createdBy")?),
            ));
        }
        Ok(CoreOperation {
            table,
            key: self.wire_key(key)?,
            member,
            operation,
            params: match params {
                Value::Null => Value::Object(Values::new()),
                params => params.clone(),
            },
            columns,
            created_columns,
            created: Arc::default(),
            now: self.now_columns(),
            preconditions: options.preconditions.as_ref(),
            caller: self.session.caller(),
            session: self.session,
        })
    }

    /// The columns the core's write of a row sets to the database's
    /// clock, as an update's statement stamps them: `updated_at`.
    fn now_columns(&self) -> Vec<String> {
        self.table
            .audit("updatedAt")
            .map(|updated_at| vec![updated_at.unquoted().to_owned()])
            .unwrap_or_default()
    }

    /// A read of a row through the core as the caller (#713): the fields of
    /// the use under `member` each reader reads its own of.
    pub(crate) fn core_read<'p>(&self, member: &'p str, key: &Value) -> Result<CoreRead<'p>, Error>
    where
        'a: 'p,
    {
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        if table.behaviors.is_none() {
            return Err(invalid(format!(
                "{} composes no behaviors (D103), so it has no view under {member}",
                table.name
            )));
        }
        Ok(CoreRead {
            table,
            key: self.wire_key(key)?,
            member,
            caller: self.session.caller(),
            session: self.session,
        })
    }

    /// An operation of one of the table's behaviors on the table as a
    /// whole (D104), through the core: its parameters, and who it runs as.
    pub(crate) fn core_table_operation<'p>(
        &self,
        member: &'p str,
        operation: &'p str,
        params: &Value,
    ) -> Result<CoreTableOperation<'p>, Error>
    where
        'a: 'p,
    {
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        if table.behaviors.is_none() {
            return Err(invalid(format!(
                "{} composes no behaviors (D103), so it has no operation {member}.{operation}",
                table.name
            )));
        }
        Ok(CoreTableOperation {
            table,
            member,
            operation,
            params: match params {
                Value::Null => Value::Object(Values::new()),
                params => params.clone(),
            },
            caller: self.session.caller(),
            session: self.session,
        })
    }

    /// A due deadline of a row of the table, through the behaviors' core (#622).
    pub(crate) fn core_deadline(
        &self,
        deadline: &Value,
        claim: Option<DeadlineClaim>,
    ) -> Result<CoreDeadline<'a>, Error> {
        let table = self.table;
        let _ = self.require_tenant_id(table, false)?;
        if table.behaviors.is_none() {
            return Err(invalid(format!(
                "{} composes no behaviors (D103), so it has no deadlines",
                table.name
            )));
        }
        let Some(fields) = deadline.as_object() else {
            return Err(invalid(format!(
                "deadline of {}: message is no object",
                table.name
            )));
        };
        let key_value = fields
            .get("rowKey")
            .or_else(|| fields.get("key"))
            .filter(|v| !v.is_null())
            .ok_or_else(|| invalid(format!("deadline of {}: message has no rowKey", table.name)))?;
        let key = self.wire_key(key_value)?;
        let use_id = fields
            .get("useId")
            .or_else(|| fields.get("use_id"))
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| invalid(format!("deadline of {}: message has no useId", table.name)))?
            .to_owned();
        let name = fields
            .get("name")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| invalid(format!("deadline of {}: message has no name", table.name)))?
            .to_owned();
        let at = fields
            .get("at")
            .and_then(|v| {
                v.as_i64()
                    .or_else(|| v.as_str().and_then(|s| s.parse::<i64>().ok()))
            })
            .ok_or_else(|| invalid(format!("deadline of {}: message has no at", table.name)))?;
        let payload = fields.get("payload").cloned().unwrap_or(Value::Null);
        Ok(CoreDeadline {
            table,
            key,
            use_id,
            name,
            at,
            payload,
            caller: self.session.caller(),
            claim,
            session: self.session,
        })
    }

    /// The key a command names, in its wire form: a UUID in base62, which
    /// the core names a row by, in whichever form the caller wrote it.
    fn wire_key(&self, key: &Value) -> Result<String, Error> {
        let refused = || {
            invalid(format!(
                "{} is keyed by {}, not {key}",
                self.table.name, self.table.key
            ))
        };
        match key {
            Value::String(text) if self.table.key_column().uuid => {
                parse_uuid(text).map(uuid_to_base62).ok_or_else(refused)
            }
            Value::String(text) if !text.is_empty() => Ok(text.clone()),
            Value::Number(number) => Ok(number.to_string()),
            _ => Err(refused()),
        }
    }

    /// Whether the message of a not_found of the core's is of the row a
    /// command names, `{type} {key} ...`, or of no row by its key.
    pub(crate) fn names(&self, message: &str, key: &Value) -> bool {
        let table = format!("{} ", self.table.name);
        message.strip_prefix(&table).is_none_or(|rest| {
            self.wire_key(key).is_ok_and(|key| {
                rest.strip_prefix(&key)
                    .is_some_and(|rest| rest.starts_with(' '))
            })
        })
    }

    /// The statements a delete through the core of a versioned table's row
    /// runs around it, when it removes the row (`hard`, or a table that
    /// keeps no deleted rows): the one that sets the transaction's history
    /// actor to the acting user, which the history trigger reads the
    /// tombstone's actor from, and the one that clears it (D17, D32), as a
    /// hard delete's do. None for any other table.
    pub(crate) fn core_delete_actor(&self, hard: bool) -> Option<(Statement, Statement)> {
        if (self.table.soft_delete && !hard) || !self.table.history_actor {
            return None;
        }
        let set = Statement {
            sql: format!(
                "{}SELECT _history_actor FROM history_actor",
                self.definition.history_actor_cte
            ),
            args: vec![Bound {
                value: self.user().map_or(Value::Null, Value::String),
                marks: Marks::TEXT,
            }],
        };
        let clear = Statement {
            sql: self.definition.clear_history_actor.clone(),
            args: Vec::new(),
        };
        Some((set, clear))
    }
}

/// A key value formatted as text for matching batched reseal rows back to their inputs.
fn text_of_value(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        other => other.to_string(),
    }
}

/// Parses and normalizes `{ "add"?: [...], "remove"?: [...], "max"?: N }` on
/// a UUID-list column (#814): deduplicates `add` preserving order, computes
/// disjoint `effective_remove = remove \ add`, and refuses non-ID-list columns
/// or invalid shapes.
fn parse_list_op(
    table_name: &str,
    column: &Column,
    map: &Map<String, Value>,
) -> Result<PlannedListOp, Error> {
    if !column.is_id_list() {
        return Err(invalid(format!(
            "update {table_name}: {} is not a UUID list column and does not support list operations",
            column.name
        )));
    }
    for key in map.keys() {
        if !matches!(key.as_str(), "add" | "remove" | "max") {
            return Err(invalid(format!(
                "update {table_name}.{}: unknown list operation key {key:?}",
                column.name
            )));
        }
    }
    let has_add = map.contains_key("add");
    let has_remove = map.contains_key("remove");
    if !has_add && !has_remove {
        return Err(invalid(format!(
            "update {table_name}.{}: list operation must specify add or remove",
            column.name
        )));
    }
    let parse_ids = |key: &str| -> Result<Vec<String>, Error> {
        let Some(value) = map.get(key) else {
            return Ok(Vec::new());
        };
        let Some(items) = value.as_array() else {
            return Err(invalid(format!(
                "update {table_name}.{}: list operation {key} must be an array of UUIDs",
                column.name
            )));
        };
        let mut out = Vec::with_capacity(items.len());
        for (i, item) in items.iter().enumerate() {
            let Some(text) = item.as_str() else {
                return Err(invalid(format!(
                    "update {table_name}.{}: {key}[{i}] must be a UUID string",
                    column.name
                )));
            };
            let Some(uuid) = parse_uuid(text) else {
                return Err(invalid(format!(
                    "update {table_name}.{}: {key}[{i}] {text:?} is no UUID",
                    column.name
                )));
            };
            let wire = uuid_to_base62(uuid);
            if !out.contains(&wire) {
                out.push(wire);
            }
        }
        Ok(out)
    };
    let add = parse_ids("add")?;
    let remove: Vec<String> = parse_ids("remove")?
        .into_iter()
        .filter(|id| !add.contains(id))
        .collect();
    let max = match map.get("max") {
        None | Some(Value::Null) => None,
        Some(value) => {
            let Some(n) = value.as_u64() else {
                return Err(invalid(format!(
                    "update {table_name}.{}: list operation max must be a non-negative integer",
                    column.name
                )));
            };
            let max = usize::try_from(n)
                .ok()
                .filter(|&m| i64::try_from(m).is_ok());
            let Some(max) = max else {
                return Err(invalid(format!(
                    "update {table_name}.{}: list operation max {n} is out of range",
                    column.name
                )));
            };
            Some(max)
        }
    };
    Ok(PlannedListOp {
        name: column.name.clone(),
        field: column.field.clone(),
        add,
        remove,
        max,
    })
}

/// Holds `value` to what `column` holds, as far as its JSON form says: a
/// UUID that reads as one, a boolean that is one. The dialect's client
/// refuses the rest as it writes the value.
fn check(value: &Value, column: &Column) -> Result<(), String> {
    if column.json || value.is_null() {
        return Ok(());
    }
    if column.list {
        if !value.is_array() {
            return Err(format!("{value} is no list"));
        }
        return Ok(());
    }
    match value {
        Value::String(text) if column.uuid && parse_uuid(text).is_none() => {
            Err(format!("{text:?} is no UUID"))
        }
        Value::Array(_) | Value::Object(_) => Err(format!("{value} is no value of the column")),
        _ if column.boolean && !value.is_boolean() => Err(format!("{value} is no boolean")),
        _ => Ok(()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn fill_reads_the_verbs_sqlutil_writes() {
        assert_eq!(
            fill("SELECT %s FROM t%s LIMIT %d", &[&"a, b", &" WHERE x", &5]).unwrap(),
            "SELECT a, b FROM t WHERE x LIMIT 5"
        );
        assert_eq!(fill("LIKE '100%%' %s", &[&"x"]).unwrap(), "LIKE '100%' x");
        assert!(fill("%s %s", &[&"a"]).is_err());
        assert!(fill("%v", &[&"a"]).is_err());
    }

    /// The fences of fixture-fenced-db's tables, as its types crate's
    /// definition holds them (D119); rustgen's tests run the repositories
    /// over them on SQLite and on Postgres.
    #[test]
    fn an_update_advances_each_fence_that_covers_a_column_it_sets() {
        let fence = |column: &str, covers: &[&str], table: &str| Fence {
            field: column.to_owned(),
            column: column.to_owned(),
            covers: covers.iter().map(|&covered| covered.to_owned()).collect(),
            bump: format!("{column} = {table}.{column} + 1"),
            constraint: format!("{table}_{column}_fence"),
        };
        let delivery = [
            fence("plan_version", &["address", "courier_id"], "delivery"),
            fence("run_version", &["attempts", "proof"], "delivery"),
        ];
        let parcel = [fence("version", &[], "parcel")];
        let depot = [fence("revision", &["\"name\"", "deleted_at"], "depot")];
        let plan = "plan_version = delivery.plan_version + 1";
        let run = "run_version = delivery.run_version + 1";
        let cases: [(&[Fence], &[&str], &[&str]); 14] = [
            (
                &delivery,
                &[
                    "address = ?1",
                    "updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
                ],
                &[plan],
            ),
            (&delivery, &["courier_id = NULL"], &[plan]),
            (&delivery, &["proof = $1", "address = $2"], &[plan, run]),
            (&delivery, &["attempts = $1", "proof = $2"], &[run]),
            (
                &delivery,
                &["note = $1", "updated_at = statement_timestamp()"],
                &[],
            ),
            // The caller drives planVersion; runVersion is still advanced.
            (
                &delivery,
                &["address = $1", "plan_version = $2", "attempts = $3"],
                &[run],
            ),
            (&delivery, &["plan_version = $1"], &[]),
            (&delivery, &[], &[]),
            (&parcel, &["note = NULL"], &["version = parcel.version + 1"]),
            (&parcel, &["note = $1", "version = $2"], &[]),
            (&parcel, &[], &[]),
            (&depot, &["capacity = $1"], &[]),
            (
                &depot,
                &["\"name\" = $1"],
                &["revision = depot.revision + 1"],
            ),
            // A column is read whole: name_note is no write of name.
            (&depot, &["\"name_note\" = $1", "name = $2"], &[]),
        ];
        for (fences, sets, want) in cases {
            let sets: Vec<String> = sets.iter().map(|&set| set.to_owned()).collect();
            assert_eq!(fence_bumps(fences, &sets), want, "a write of {sets:?}");
        }
    }

    #[test]
    fn list_filters_compile_postgres_predicates_and_point_list_is_null() {
        use crate::orm::List;
        let json = r#"{
          "dialect": "postgres",
          "clauses": {
            "eq": "%s = $%d", "ne": "%s IS DISTINCT FROM $%d", "gt": "%s > $%d", "gte": "%s >= $%d",
            "lt": "%s < $%d", "lte": "%s <= $%d", "ilike": "%s ILIKE $%d", "in": "%s IN (%s)",
            "noneOf": "(%s IN (%s)) IS NOT TRUE",
            "listContains": "%s @> $%d", "listOverlaps": "%s && $%d", "listEq": "%s = $%d",
            "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
            "search": "%s ILIKE $%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
            "set": "%s = $%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "$%d",
            "default": "DEFAULT", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
            "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
            "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
          },
          "defaultLimit": 100,
          "tables": [{
            "name": "Item",
            "table": "item",
            "key": "id",
            "columns": [
              {"name": "id", "column": "id", "field": "id", "qualified": "item.id", "key": true, "required": true},
              {"name": "tags", "column": "tags", "field": "tags", "qualified": "item.tags", "list": true, "filter": ["contains", "overlaps", "eq", "isNull"]},
              {"name": "stops", "column": "stops", "field": "stops", "qualified": "item.stops", "list": true, "point": true, "filter": ["isNull"]}
            ],
            "statements": {
              "columns": "\"id\", \"tags\", \"stops\"",
              "qualifiedColumns": "item.id, item.tags, item.stops",
              "findMany": "SELECT %s FROM item%s%s%s",
              "count": "SELECT COUNT(*) FROM item%s"
            }
          }]
        }"#;
        let definition = Definition::parse(json).expect("definition");
        let table = definition.table("Item").expect("table");
        let session = Session::default();
        let plan = Plan::new(&definition, table, &session).expect("plan");
        let filter = serde_json::json!({
            "tags": List {
                contains: Some(vec!["a", "b"]),
                overlaps: Some(vec!["c"]),
                eq: Some(vec![]),
                is_null: Some(false),
            },
            "stops": { "isNull": true }
        });
        let mut args = Vec::new();
        let conditions = plan
            .filter_conditions(table, filter.as_object(), &mut args, false)
            .expect("conditions");
        assert_eq!(
            conditions,
            vec![
                "item.tags @> $1",
                "item.tags && $2",
                "item.tags = $3",
                "item.tags IS NOT NULL",
                "item.stops IS NULL",
            ]
        );
        assert_eq!(args.len(), 3);
        assert!(args[0].marks.list);
        assert_eq!(args[0].value, serde_json::json!(["a", "b"]));
        assert_eq!(args[1].value, serde_json::json!(["c"]));
        assert_eq!(args[2].value, serde_json::json!([]));

        // Non-array argument to contains is refused.
        let bad = serde_json::json!({ "tags": { "contains": "not-a-list" } });
        assert!(plan
            .filter_conditions(table, bad.as_object(), &mut Vec::new(), false)
            .is_err());

        // POINT[] rejects contains because its filter ops allow isNull alone.
        let bad_point = serde_json::json!({ "stops": { "contains": [] } });
        assert!(plan
            .filter_conditions(table, bad_point.as_object(), &mut Vec::new(), false)
            .is_err());

        // not keeps the rows its filter does not find (#811), one whose
        // conditions compare a null among them; a not of no condition
        // keeps no row.
        let not = serde_json::json!({
            "tags": { "isNull": false },
            "not": { "tags": { "contains": ["a"] }, "stops": { "isNull": true } }
        });
        let mut args = Vec::new();
        let conditions = plan
            .filter_conditions(table, not.as_object(), &mut args, false)
            .expect("conditions");
        assert_eq!(
            conditions,
            vec![
                "item.tags IS NOT NULL",
                "NOT COALESCE((item.tags @> $1 AND item.stops IS NULL), FALSE)",
            ]
        );
        assert_eq!(args.len(), 1);
        let empty = serde_json::json!({ "not": {} });
        assert_eq!(
            plan.filter_conditions(table, empty.as_object(), &mut Vec::new(), false)
                .expect("conditions"),
            vec!["FALSE"]
        );
        let not_a_filter = serde_json::json!({ "not": [] });
        assert!(plan
            .filter_conditions(table, not_a_filter.as_object(), &mut Vec::new(), false)
            .is_err());
    }

    fn postgres_upsert_definition(max_parameters: usize) -> Definition {
        let json = format!(
            r#"{{
              "dialect": "postgres",
              "maxParameters": {max_parameters},
              "clauses": {{
                "eq": "%s = $%d", "ne": "%s IS DISTINCT FROM $%d", "gt": "%s > $%d", "gte": "%s >= $%d",
                "lt": "%s < $%d", "lte": "%s <= $%d", "ilike": "%s ILIKE $%d", "in": "%s IN (%s)",
                "noneOf": "(%s IN (%s)) IS NOT TRUE",
                "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                "search": "%s ILIKE $%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                "set": "%s = $%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "$%d",
                "default": "DEFAULT", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
                "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
                "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL",
                "setExcluded": "%s = EXCLUDED.%s", "excluded": "EXCLUDED.%s"
              }},
              "defaultLimit": 100,
              "tables": [{{
                "name": "Category",
                "table": "category",
                "key": "id",
                "fences": [{{
                  "field": "rotation",
                  "column": "rotation",
                  "covers": ["secret"],
                  "bump": "rotation = category.rotation + 1",
                  "constraint": "category_rotation_fence"
                }}],
                "columns": [
                  {{"name": "id", "column": "id", "field": "id", "qualified": "category.id", "key": true, "required": true}},
                  {{"name": "label", "column": "label", "field": "label", "qualified": "category.label", "required": true}},
                  {{"name": "kind", "column": "kind", "field": "kind", "qualified": "category.kind", "required": true}},
                  {{"name": "secret", "column": "secret", "field": "secret", "qualified": "category.secret", "encrypted": true}},
                  {{"name": "rotation", "column": "rotation", "field": "rotation", "qualified": "category.rotation", "required": true}}
                ],
                "uniqueKeys": {{
                  "id": {{
                    "conflict": "(id)",
                    "keep": "id = category.id",
                    "rows": "SELECT \"id\", \"label\", \"kind\", \"secret\", \"rotation\" FROM category WHERE (id) IN (%s)"
                  }},
                  "label": {{
                    "conflict": "((lower(label)))",
                    "keep": "label = category.label",
                    "held": "SELECT \"id\", \"label\", \"kind\", \"secret\", \"rotation\" FROM category WHERE (lower(label)) = (SELECT (lower(label)) FROM (VALUES (CAST($1 AS TEXT))) AS category (label))"
                  }}
                }},
                "statements": {{
                  "columns": "\"id\", \"label\", \"kind\", \"secret\", \"rotation\"",
                  "qualifiedColumns": "category.id, category.label, category.kind, category.secret, category.rotation",
                  "insert": "INSERT INTO category (%s) VALUES (%s) RETURNING %s",
                  "insertMany": "INSERT INTO category (%s) VALUES %s RETURNING %s",
                  "upsert": "INSERT INTO category (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING \"id\", \"label\", \"kind\", \"secret\", \"rotation\", (xmax = 0) AS _upsert_inserted"
                }}
              }}]
            }}"#
        );
        Definition::parse(&json).expect("definition")
    }

    /// A create leaves only a UUID key to the database. Without any other, the
    /// NOT NULL of the key's column answered a 500 (#1260).
    #[test]
    fn a_create_needs_a_key_that_is_no_uuid() {
        let mut definition = postgres_upsert_definition(65_535);
        let input = serde_json::json!({ "label": "L", "kind": "personal", "rotation": 0 });
        let input = input.as_object().unwrap();
        for uuid in [false, true] {
            definition.tables[0].columns[0].uuid = uuid;
            let session = Session::default();
            let plan = Plan::new(&definition, &definition.tables[0], &session).expect("plan");
            let refused = plan.insert_cells(input).err().map(|err| err.to_string());
            let want = (!uuid).then(|| "create Category: id is required".to_owned());
            assert_eq!(refused, want, "a key that is a UUID: {uuid}");
        }
    }

    #[test]
    fn create_many_chunks_past_max_parameters_on_postgres() {
        // 5 insertable columns, max_parameters = 12 => batch size = 12 / 5 = 2 rows/chunk.
        let definition = postgres_upsert_definition(12);
        let table = definition.table("Category").expect("table");
        let keys = crate::orm::FieldKeyring::parse("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
            .expect("keys");
        let session = Session {
            keys: Some(&keys),
            ..Session::default()
        };
        let plan = Plan::new(&definition, table, &session).expect("plan");
        let row = |i: usize| -> Values {
            serde_json::json!({
                "id": format!("c-{i}"),
                "label": format!("L{i}"),
                "kind": "personal",
                "secret": format!("s-{i}"),
                "rotation": 0
            })
            .as_object()
            .unwrap()
            .clone()
        };
        let two = plan.create_many(&[row(1), row(2)]).expect("two rows");
        assert_eq!(two.len(), 1);
        assert_eq!(two[0].args.len(), 10);

        let five = plan
            .create_many(&[row(1), row(2), row(3), row(4), row(5)])
            .expect("five rows");
        assert_eq!(five.len(), 3);
        assert_eq!(five[0].args.len(), 10);
        assert_eq!(five[1].args.len(), 10);
        assert_eq!(five[2].args.len(), 5);
    }

    #[test]
    fn expression_key_upsert_one_and_many_and_batched_reseal_on_postgres() {
        let definition = postgres_upsert_definition(65_535);
        let table = definition.table("Category").expect("table");
        let keys = crate::orm::FieldKeyring::parse("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
            .expect("keys");
        let session = Session {
            keys: Some(&keys),
            ..Session::default()
        };
        let plan = Plan::new(&definition, table, &session).expect("plan");

        // Expression-key upsert_one with only_if_changed succeeds and retains `held`.
        let input = serde_json::json!({
            "id": "c-1",
            "label": "GROCERIES",
            "kind": "business",
            "rotation": 0
        })
        .as_object()
        .unwrap()
        .clone();
        let update = serde_json::json!({ "kind": "business" })
            .as_object()
            .unwrap()
            .clone();
        let one = plan
            .upsert_one(&input, &["label"], &update, true)
            .expect("upsert_one with only_if_changed on expression key");
        assert!(one.held.is_some());
        assert!(one.statement.sql.contains("IS DISTINCT FROM"));

        // Expression-key upsert_many appends CAST((lower(label)) AS TEXT) AS _upsert_key
        // and derives batched eval/rows statements.
        let inputs = vec![
            serde_json::json!({ "id": "c-1", "label": "GROCERIES", "kind": "business", "secret": "new-1", "rotation": 0 })
                .as_object()
                .unwrap()
                .clone(),
            serde_json::json!({ "id": "c-2", "label": "UTILITIES", "kind": "home", "secret": "new-2", "rotation": 0 })
                .as_object()
                .unwrap()
                .clone(),
        ];
        let many = plan
            .upsert_many(
                &inputs,
                &["label"],
                &["kind", "secret"],
                crate::orm::UpsertManyOptions {
                    only_if_changed: true,
                    batch: None,
                },
            )
            .expect("expression-key upsert_many");
        let expr = many.expr.as_ref().expect("parsed expression key");
        assert_eq!(expr.expr_sql, "lower(label)");
        assert!(
            many.batches[0].statements[0]
                .0
                .sql
                .ends_with(", CAST((lower(label)) AS TEXT) AS _upsert_key"),
            "{}",
            many.batches[0].statements[0].0.sql
        );
        let eval_stmt = plan
            .eval_expr_keys(expr, many.batches[0].key_cells.iter().flatten())
            .expect("eval_expr_keys")
            .expect("non-empty eval");
        assert!(
            eval_stmt.sql.contains("SELECT _ss_ord, CAST((lower(label)) AS TEXT) AS _upsert_key FROM (VALUES (0, CAST($1 AS TEXT)), (1, CAST($2 AS TEXT))) AS category (_ss_ord, label)"),
            "{}",
            eval_stmt.sql
        );

        // Batched reseal_many plans one UPDATE ... FROM (VALUES ...) statement
        // advancing the fence covering `secret`.
        let matched = vec![
            Some(Upserted {
                row: serde_json::json!({ "id": "c-1", "label": "Groceries", "kind": "business", "secret": "old-1", "rotation": 0 })
                    .as_object()
                    .unwrap()
                    .clone(),
                status: UpsertStatus::Updated,
            }),
            Some(Upserted {
                row: serde_json::json!({ "id": "c-2", "label": "Utilities", "kind": "home", "secret": "old-2", "rotation": 0 })
                    .as_object()
                    .unwrap()
                    .clone(),
                status: UpsertStatus::Unchanged,
            }),
        ];
        let chunks = plan
            .reseal_many(&matched, &inputs, &[0, 1], &many.sealing)
            .expect("reseal_many");
        assert_eq!(chunks.len(), 1);
        let sql = &chunks[0].statement.sql;
        assert!(
            sql.starts_with("UPDATE category SET secret = _v._ss_v0, rotation = category.rotation + 1 FROM (VALUES (CAST($1 AS TEXT), CAST($2 AS TEXT)), (CAST($3 AS TEXT), CAST($4 AS TEXT))) AS _v(_ss_key, _ss_v0) WHERE category.id = _v._ss_key RETURNING "),
            "{sql}"
        );
        assert_eq!(
            chunks[0].expected,
            vec![(0, "c-1".to_owned()), (1, "c-2".to_owned())]
        );
    }

    #[test]
    fn seat_row_rule_plans_postgres_and_sqlite_with_and_without_from_field() {
        let make_def = |dialect: &str, placeholder: &str| {
            let eq = format!("%s = {placeholder}");
            let json = serde_json::json!({
                "dialect": dialect,
                "clauses": {
                    "eq": eq, "ne": "%s != $%d", "gt": "%s > $%d", "gte": "%s >= $%d",
                    "lt": "%s < $%d", "lte": "%s <= $%d", "ilike": "%s ILIKE $%d",
                    "in": "%s IN (%s)", "noneOf": "NOT (%s IN (%s))",
                    "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                    "search": "%s ILIKE $%d", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                    "set": eq, "setNull": "%s = NULL", "pageKey": "page_key.%s",
                    "placeholder": placeholder, "default": "DEFAULT",
                    "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
                    "orderBy": " ORDER BY ", "orderTerm": "%s %s",
                    "limit": " LIMIT %d", "offset": " OFFSET %d",
                    "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
                },
                "defaultLimit": 100,
                "tables": [{
                    "name": "Problem",
                    "table": "problem",
                    "key": "id",
                    "columns": [
                        {"name": "id", "column": "id", "field": "id", "qualified": "problem.id", "key": true, "required": true, "uuid": true, "filter": ["eq"]},
                        {"name": "agent", "column": "agent", "field": "agent", "qualified": "problem.agent", "uuid": true, "filter": ["eq"]},
                        {"name": "lead", "column": "lead", "field": "lead", "qualified": "problem.lead", "filter": ["eq"]}
                    ],
                    "statements": {
                        "columns": "\"id\", \"agent\", \"lead\"",
                        "qualifiedColumns": "problem.id, problem.agent, problem.lead",
                        "findMany": "SELECT %s FROM problem%s%s%s"
                    },
                    "seats": {
                        "table": "problem_seats_occupants",
                        "rowColumn": "problem_seats_occupants.problem_id",
                        "seatColumn": "problem_seats_occupants.seat",
                        "subjectColumn": "problem_seats_occupants.subject",
                        "seats": {
                            "commander": {},
                            "responsible": {"fromField": "agent"},
                            "lead": {"fromField": "lead"}
                        }
                    }
                }]
            });
            Definition::parse(&json.to_string()).expect("definition")
        };

        let uuid_hyphen = "00000000-0000-4000-8000-0000000000a2";
        let uuid_base62 = uuid_to_base62(parse_uuid(uuid_hyphen).unwrap());

        for (dialect, placeholder, p1, p2, p3, p4) in [
            ("postgres", "$%d", "$1", "$2", "$3", "$4"),
            ("sqlite", "?%d", "?1", "?2", "?3", "?4"),
        ] {
            let def = make_def(dialect, placeholder);
            let table = def.table("Problem").expect("table");
            let session = Session::default();
            let plan = Plan::new(&def, table, &session).expect("plan");

            // 1. Occupants-only seat canonicalizes hyphenated UUID to base62.
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "commander", "subject": uuid_hyphen.to_uppercase() }
            })
            .as_object()
            .unwrap()
            .clone();
            let (_, stmt) = plan
                .find_many(Some(&filter), &FindOptions::default())
                .expect("occupants seat");
            let want_exists = format!(
                "EXISTS (SELECT 1 FROM problem_seats_occupants WHERE problem_seats_occupants.problem_id = problem.id AND problem_seats_occupants.seat = {p1} AND problem_seats_occupants.subject = {p2})"
            );
            assert!(stmt.sql.contains(&want_exists), "{dialect}: {}", stmt.sql);
            assert_eq!(stmt.args.len(), 2);
            assert_eq!(stmt.args[0].value, Value::from("commander"));
            assert_eq!(stmt.args[1].value, Value::from(uuid_base62.as_str()));

            // 2. UUID fromField seat with UUID caller ORs EXISTS and problem.agent = $3.
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "responsible", "subject": uuid_base62 }
            })
            .as_object()
            .unwrap()
            .clone();
            let (_, stmt) = plan
                .find_many(Some(&filter), &FindOptions::default())
                .expect("uuid fromField seat");
            assert!(
                stmt.sql
                    .contains(&format!("({want_exists} OR problem.agent = {p3})")),
                "{dialect}: {}",
                stmt.sql
            );
            assert_eq!(stmt.args.len(), 3);
            assert_eq!(stmt.args[2].value, Value::from(uuid_hyphen));

            // 3. UUID fromField seat with non-UUID caller skips problem.agent and keeps EXISTS.
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "responsible", "subject": "svc:oncall" }
            })
            .as_object()
            .unwrap()
            .clone();
            let (_, stmt) = plan
                .find_many(Some(&filter), &FindOptions::default())
                .expect("non-uuid caller on uuid fromField seat");
            assert!(
                !stmt.sql.contains("problem.agent ="),
                "{dialect}: {}",
                stmt.sql
            );
            assert_eq!(stmt.args[1].value, Value::from("svc:oncall"));

            // 3b. Occupants subject keeps "07" distinct from "7" (never base62-normalized).
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "commander", "subject": "07" }
            })
            .as_object()
            .unwrap()
            .clone();
            let (_, stmt) = plan
                .find_many(Some(&filter), &FindOptions::default())
                .expect("leading-zero text subject");
            assert_eq!(stmt.args[1].value, Value::from("07"));

            // 4. String fromField seat with hyphenated UUID checks both canonical and raw.
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "lead", "subject": uuid_hyphen }
            })
            .as_object()
            .unwrap()
            .clone();
            let (_, stmt) = plan
                .find_many(Some(&filter), &FindOptions::default())
                .expect("string fromField seat");
            assert!(
                stmt.sql.contains(&format!(
                    "({want_exists} OR problem.lead = {p3} OR problem.lead = {p4})"
                )),
                "{dialect}: {}",
                stmt.sql
            );

            // 5. Empty subject produces FALSE.
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "commander", "subject": "" }
            })
            .as_object()
            .unwrap()
            .clone();
            let (_, stmt) = plan
                .find_many(Some(&filter), &FindOptions::default())
                .expect("empty subject");
            assert!(stmt.sql.contains("WHERE FALSE"), "{dialect}: {}", stmt.sql);

            // 6. Unknown seat returns Error::Invalid.
            let filter = serde_json::json!({
                ROW_RULE_SEAT: { "seat": "ghost", "subject": "alice" }
            })
            .as_object()
            .unwrap()
            .clone();
            assert!(matches!(
                plan.find_many(Some(&filter), &FindOptions::default()),
                Err(Error::Invalid(_))
            ));
        }
    }

    #[test]
    fn list_op_postgres_sql_and_core_update_list_ops() {
        let def_json = serde_json::json!({
            "dialect": "postgres",
            "clauses": {
                "eq": "%s = $%d", "ne": "%s IS DISTINCT FROM $%d", "gt": "%s > $%d",
                "gte": "%s >= $%d", "lt": "%s < $%d", "lte": "%s <= $%d",
                "ilike": "%s ILIKE $%d", "in": "%s IN (%s)", "noneOf": "(%s IN (%s)) IS NOT TRUE",
                "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                "search": "%s ILIKE $%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                "set": "%s = $%d", "setNull": "%s = NULL", "pageKey": "page_key.%s",
                "placeholder": "$%d", "default": "DEFAULT", "or": " OR ", "group": "(%s)",
                "where": " WHERE ", "and": " AND ", "orderBy": " ORDER BY ", "orderTerm": "%s %s",
                "limit": " LIMIT %d", "offset": " OFFSET %d", "changed": "(%s) IS DISTINCT FROM (%s)",
                "never": "FALSE", "null": "NULL",
                "listAddSet": "%s = COALESCE(%s, '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($%d::uuid[]) WITH ORDINALITY AS _u(_e, _o) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))) ORDER BY _o)",
                "listAddChanged": "EXISTS (SELECT 1 FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))",
                "listAddWithinMax": "(cardinality(COALESCE(%s, '{}'::uuid[])) + (SELECT count(*) FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))) <= $%d",
                "listRemoveSet": "%s = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(%s, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($%d::uuid[])) ORDER BY _o), '{}'::uuid[])",
                "listRemoveChanged": "COALESCE(%s, '{}'::uuid[]) && $%d::uuid[]",
                "listPatchSet": "%s = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(%s, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($%d::uuid[])) ORDER BY _o), '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($%d::uuid[]) WITH ORDINALITY AS _u(_e, _o) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))) ORDER BY _o)",
                "listPatchWithinMax": "(cardinality(COALESCE(%s, '{}'::uuid[])) - (SELECT count(*) FROM unnest(COALESCE(%s, '{}'::uuid[])) AS _t(_e) WHERE _e = ANY($%d::uuid[])) + (SELECT count(*) FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))) <= $%d"
            },
            "defaultLimit": 100,
            "tables": [{
                "name": "Issue",
                "table": "issue",
                "key": "id",
                "softDelete": true,
                "behaviors": { "owned": [] },
                "columns": [
                    {"name": "id", "column": "id", "field": "id", "qualified": "issue.id", "key": true, "required": true},
                    {"name": "title", "column": "title", "field": "title", "qualified": "issue.title", "required": true},
                    {"name": "watchers", "column": "watchers", "field": "watchers", "qualified": "issue.watchers", "list": true, "uuid": true},
                    {"name": "tags", "column": "tags", "field": "tags", "qualified": "issue.tags", "list": true},
                    {"name": "_version", "column": "_version", "field": "_version", "qualified": "issue._version", "internal": true}
                ],
                "statements": {
                    "columns": "id, title, watchers, tags, _version",
                    "qualifiedColumns": "issue.id, issue.title, issue.watchers, issue.tags, issue._version",
                    "getOne": "SELECT id, title, watchers, tags, _version FROM issue WHERE id = $1",
                    "live": " AND deleted_at IS NULL",
                    "update": "UPDATE issue SET %s, _version = _version + 1 WHERE id = $%d",
                    "versionFence": " AND _version = $%d",
                    "returning": " RETURNING id, title, watchers, tags, _version"
                }
            }]
        });
        let def = Definition::parse(&def_json.to_string()).unwrap();
        let table = def.table("Issue").unwrap();
        let session = Session::default();
        let plan = Plan::new(&def, table, &session).unwrap();
        let u1 = "11111111-1111-4111-8111-111111111111";
        let u2 = "22222222-2222-4222-8222-222222222222";
        let u1_b62 = uuid_to_base62(parse_uuid(u1).unwrap());
        let u2_b62 = uuid_to_base62(parse_uuid(u2).unwrap());

        // 1. Plain-table patch with max + expected_version: $1=remove, $2=add, $3=key, $4=version, $5=max.
        let update = serde_json::json!({
            "watchers": { "add": [u1, u1], "remove": [u1, u2], "max": 5 }
        })
        .as_object()
        .unwrap()
        .clone();
        let opts = WriteOptions {
            expected_version: Some(3),
            ..WriteOptions::default()
        };
        let UpdatePlan::Execute {
            statement,
            list_ops,
            only_list_ops,
            ..
        } = plan.update_one(&Value::from("i1"), &update, &opts).unwrap()
        else {
            panic!("expected Execute plan");
        };
        assert!(only_list_ops);
        assert_eq!(list_ops.len(), 1);
        assert_eq!(list_ops[0].add, vec![u1_b62.clone()]);
        assert_eq!(list_ops[0].remove, vec![u2_b62.clone()]);
        assert_eq!(list_ops[0].max, Some(5));
        assert_eq!(statement.args.len(), 5);
        assert_eq!(statement.args[0].value, serde_json::json!([u2_b62]));
        assert_eq!(statement.args[1].value, serde_json::json!([u1_b62]));
        assert_eq!(statement.args[2].value, Value::from("i1"));
        assert_eq!(statement.args[3].value, Value::from(3));
        assert_eq!(statement.args[4].value, Value::from(5));
        assert!(statement.sql.contains("WHERE id = $3 AND _version = $4"));
        assert!(statement.sql.contains("<= $5"));
        assert!(statement
            .sql
            .contains("COALESCE(watchers, '{}'::uuid[]) && $1::uuid[] OR EXISTS"));
        assert!(statement
            .sql
            .ends_with(" AND deleted_at IS NULL RETURNING id, title, watchers, tags, _version"));

        // 2. Mixed ordinary + list op omits changed guard but keeps withinMax guard.
        let mixed = serde_json::json!({
            "title": "New",
            "watchers": { "add": [u1], "max": 4 }
        })
        .as_object()
        .unwrap()
        .clone();
        let UpdatePlan::Execute {
            statement,
            only_list_ops,
            ..
        } = plan
            .update_one(&Value::from("i1"), &mixed, &WriteOptions::default())
            .unwrap()
        else {
            panic!("expected Execute plan");
        };
        assert!(!only_list_ops);
        assert!(statement.sql.contains("<= $4"));
        assert!(!statement.sql.contains("EXISTS (SELECT 1 FROM unnest"));

        // 3. Behavior-table core_update moves list ops out of columns & fields into core.list_ops.
        let default_opts = WriteOptions::default();
        let core = plan
            .core_update(&Value::from("i1"), &update, &default_opts)
            .unwrap();
        assert!(core.fields.is_empty());
        assert!(core.columns.is_empty());
        assert_eq!(
            core.list_ops.get("watchers"),
            Some(&ListOp {
                add: vec![u1_b62.clone()],
                remove: vec![u2_b62.clone()],
                max: Some(5),
            })
        );

        // 4. Non-ID-list column rejected in core_update too.
        let bad = serde_json::json!({ "tags": { "add": [u1] } })
            .as_object()
            .unwrap()
            .clone();
        assert!(matches!(
            plan.core_update(&Value::from("i1"), &bad, &WriteOptions::default()),
            Err(Error::Invalid(_))
        ));
    }

    #[test]
    fn order_by_through_to_one_relations_deduplicates_joins_and_qualifies_live() {
        let def_json = serde_json::json!({
            "dialect": "postgres",
            "defaultLimit": 100,
            "historyActorCTE": "",
            "clearHistoryActor": "",
            "clauses": {
                "eq": "%s = $%d",
                "ne": "%s IS DISTINCT FROM $%d",
                "gt": "%s > $%d",
                "gte": "%s >= $%d",
                "lt": "%s < $%d",
                "lte": "%s <= $%d",
                "ilike": "%s ILIKE $%d",
                "in": "%s IN (%s)",
                "noneOf": "(%s IN (%s)) IS NOT TRUE",
                "isNull": "%s IS NULL",
                "isNotNull": "%s IS NOT NULL",
                "search": "%s ILIKE $%d",
                "exists": "EXISTS (%s)",
                "notExists": "NOT EXISTS (%s)",
                "set": "%s = $%d",
                "setNull": "%s = NULL",
                "pageKey": "page_key.%s",
                "placeholder": "$%d",
                "default": "DEFAULT",
                "or": " OR ",
                "group": "(%s)",
                "where": " WHERE ",
                "and": " AND ",
                "orderBy": " ORDER BY ",
                "orderTerm": "%s %s",
                "limit": " LIMIT %d",
                "offset": " OFFSET %d",
                "setExcluded": "%s = EXCLUDED.%s",
                "excluded": "EXCLUDED.%s",
                "changed": "(%s) IS DISTINCT FROM (%s)",
                "never": "FALSE",
                "null": "NULL",
                "notIn": "%s NOT IN (%s)"
            },
            "tables": [
                {
                    "name": "Category",
                    "table": "category",
                    "key": "id",
                    "softDelete": true,
                    "columns": [
                        { "name": "id", "column": "id", "field": "id", "qualified": "category.id", "key": true, "required": true },
                        { "name": "name", "column": "name", "field": "name", "qualified": "category.name", "required": true },
                        { "name": "color", "column": "color", "field": "color", "qualified": "category.color", "required": true },
                        { "name": "parentId", "column": "parent_id", "field": "parent", "qualified": "category.parent_id", "relation": "Category" },
                        { "name": "deletedAt", "column": "deleted_at", "field": "deletedAt", "qualified": "category.deleted_at", "audit": "deletedAt" }
                    ],
                    "relations": [
                        { "field": "parent", "target": "Category", "probe": "category.parent_id IN (SELECT category.id FROM category%s)" }
                    ],
                    "statements": {
                        "columns": "id, name, color, parent_id, deleted_at",
                        "qualifiedColumns": "category.id, category.name, category.color, category.parent_id, category.deleted_at",
                        "live": " AND deleted_at IS NULL",
                        "liveWhere": " WHERE deleted_at IS NULL",
                        "liveCondition": "category.deleted_at IS NULL",
                        "findOne": "SELECT %s FROM category%s%s LIMIT 1",
                        "findMany": "SELECT %s FROM category%s%s%s",
                        "count": "SELECT COUNT(*) FROM category%s"
                    }
                },
                {
                    "name": "LineItem",
                    "table": "line_item",
                    "key": "id",
                    "softDelete": true,
                    "columns": [
                        { "name": "id", "column": "id", "field": "id", "qualified": "line_item.id", "key": true, "required": true },
                        { "name": "title", "column": "title", "field": "title", "qualified": "line_item.title", "required": true },
                        { "name": "categoryId", "column": "category_id", "field": "category", "qualified": "line_item.category_id", "relation": "Category" },
                        { "name": "deletedAt", "column": "deleted_at", "field": "deletedAt", "qualified": "line_item.deleted_at", "audit": "deletedAt" }
                    ],
                    "relations": [
                        { "field": "category", "target": "Category", "probe": "line_item.category_id IN (SELECT category.id FROM category%s)" }
                    ],
                    "statements": {
                        "columns": "id, title, category_id, deleted_at",
                        "qualifiedColumns": "line_item.id, line_item.title, line_item.category_id, line_item.deleted_at",
                        "live": " AND deleted_at IS NULL",
                        "liveWhere": " WHERE deleted_at IS NULL",
                        "liveCondition": "line_item.deleted_at IS NULL",
                        "findOne": "SELECT %s FROM line_item%s%s LIMIT 1",
                        "findMany": "SELECT %s FROM line_item%s%s%s",
                        "count": "SELECT COUNT(*) FROM line_item%s"
                    }
                }
            ]
        });
        let def = Definition::parse(&def_json.to_string()).unwrap();
        let table = def.table("LineItem").unwrap();
        let session = Session::default();
        let plan = Plan::new(&def, table, &session).unwrap();

        let opts = FindOptions {
            order_by: vec![
                OrderBy::asc("category.name"),
                OrderBy::desc("category.color"),
                OrderBy::asc("category.parent.name"),
            ],
            ..FindOptions::default()
        };
        let (count, query) = plan.find_many(None, &opts).unwrap();
        let count_sql = count.expect("expected count statement").sql;
        assert!(
            !count_sql.contains("LEFT JOIN"),
            "count must not join: {count_sql}"
        );
        assert_eq!(
            query.sql.matches("LEFT JOIN").count(),
            2,
            "dedupe shared prefix: {}",
            query.sql
        );
        assert!(query.sql.contains("LEFT JOIN category AS _ord_0 ON line_item.category_id = _ord_0.\"id\" AND _ord_0.\"deleted_at\" IS NULL"));
        assert!(query.sql.contains("LEFT JOIN category AS _ord_1 ON _ord_0.\"parent_id\" = _ord_1.\"id\" AND _ord_1.\"deleted_at\" IS NULL"));
        assert!(query.sql.contains(" WHERE line_item.deleted_at IS NULL"));
        assert!(query
            .sql
            .contains(" ORDER BY _ord_0.\"name\" ASC, _ord_0.\"color\" DESC, _ord_1.\"name\" ASC"));

        // find_one switches to qualifiedColumns and qualified liveCondition when joins are present.
        let one = plan.find_one(None, &opts).unwrap();
        assert!(one.sql.starts_with("SELECT line_item.id, line_item.title, line_item.category_id, line_item.deleted_at FROM line_item LEFT JOIN"));
        assert!(one.sql.contains(" WHERE line_item.deleted_at IS NULL"));

        // Invalid relation segment rejected.
        let bad = FindOptions {
            order_by: vec![OrderBy::asc("bogus.name")],
            ..FindOptions::default()
        };
        assert!(matches!(plan.find_many(None, &bad), Err(Error::Invalid(_))));
    }
}
