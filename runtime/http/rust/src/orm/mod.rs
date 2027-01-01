//! The repositories of a database's tables (D79, D116): what a generated
//! types crate's `orm` module runs its tables through.
//!
//! A types crate carries each table as data: its columns, what each holds,
//! and its statements, which `sqlutil` writes once for the Go ORM, the
//! TypeScript repositories and these, on Postgres and, for a database that
//! lists the sqlite dialect, on SQLite. This module parses that definition
//! ([`Definition::parse`]), fills the statements in the order the Go ORM
//! fills them, and runs them: on SQLite through a `rusqlite::Connection`
//! its caller holds ([`sqlite`]), synchronously, in the caller's
//! transaction; on Postgres through a tokio-postgres client
//! ([`postgres`]), asynchronously.
//!
//! A row is a JSON object in the wire form its Rust type serializes as: a
//! member per column, a to-one relation's key as `<field>Id`, a UUID in
//! base62, a timestamp in RFC 3339. A repository stamps the acting user
//! into `createdBy`, `updatedBy` and `deletedBy` (D87), leaves a
//! soft-deletable table's deleted rows out, fences a write on `_version`
//! when asked, pages a column that may be null with its nulls last and
//! negates a filter with a null kept (D112), seals and opens an
//! `Encrypted<T>` column with the keys it was given (D85), the
//! [`FieldKeyring`] of the DB service's key secret, whose envelopes are
//! the Go ORM's and the TypeScript repositories' byte for byte
//! ([`fieldcrypt`]), and writes a table that composes behaviors through
//! the behaviors' core (D103): a create, an update, a delete and an
//! operation of one of its behaviors, each run by the `Rules` of its
//! dialect, which a generated types crate binds to the core's adapter. An
//! upsert of such a table reads whether a row holds the key, then runs the
//! core's create or update; an update of many rows runs the core's update
//! of each; and a hard delete of a live row is the core's delete.
//!
//! Repositories opened for a caller ([`AccessCaller`], D156) keep every
//! read and write to what the caller sees, as the TypeScript repositories
//! do: an `@audience` table's rows whose effective audience holds the
//! caller ([`audience_conditions`]), and for a party or an agent run the
//! rows one of its grants reaches, through the relation paths its role
//! names. A row the caller does not see is the [`Error::NotFound`] of one
//! that is not there, and a create of a row its grants do not reach is
//! [`Error::AccessRefused`]. Repositories opened for no caller, a job's or
//! the system's, read every row.

pub mod agents;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod audience_resolve;
pub mod calendar;
pub mod fieldcrypt;
pub mod file_processing;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod inbound;
pub mod notify;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod parties;
mod plan;
#[cfg(feature = "postgres")]
pub mod postgres;
pub mod queries;
pub mod routes;
pub mod rowfeatures;
pub(crate) mod run;
pub mod search_tables;
#[cfg(feature = "sqlite")]
pub mod sqlite;
#[cfg(feature = "sqlite")]
mod sqlite_file;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod store;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod triage_routes;

use std::collections::BTreeMap;
use std::fmt;
use std::sync::{Arc, Mutex};
use std::time::SystemTime;

use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Map;

use crate::auth::{ActingFor, GrantReach, Principal, PrincipalKind};
use crate::civil;
use crate::schema::{check_rich_text, rich_text_messages, RichTextSpec};
use crate::uuid62::parse_uuid;

#[cfg(feature = "postgres")]
pub use audience_resolve::resolve_audience;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use audience_resolve::{AudienceResolving, AUDIENCE_RESOLVE_BATCH};
pub use fieldcrypt::FieldKeyring;
pub use plan::{access_read_filter, access_rows_filter, access_write_filter, fill};
// A value in its wire form, as a member of [`Values`] holds one, for a
// types crate's `orm` module to name without a serde_json of its own.
pub use serde_json::Value;

/// A row, a create's input, an update's and a filter, as the repositories
/// read them: a JSON object by member.
pub type Values = Map<String, Value>;

/// The dialect a definition's statements are written in.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Dialect {
    /// Postgres, whose parameters are `$n`.
    Postgres,
    /// SQLite, whose parameters are `?n`.
    Sqlite,
}

impl fmt::Display for Dialect {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Dialect::Postgres => "postgres",
            Dialect::Sqlite => "sqlite",
        })
    }
}

/// A database's tables and the clauses their statements are written with,
/// in one dialect: what a types crate's `orm` module holds as JSON, with
/// the members of the TypeScript `OrmDefinition`.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Definition {
    /// The dialect of every statement and clause.
    pub dialect: Dialect,
    /// The database service name that qualifies queue wake keys
    /// (`"<database>/<queue>"`, D145).
    #[serde(default)]
    pub database: Option<String>,
    /// The parts of statements written around a column.
    pub clauses: Clauses,
    /// The conditions of a JSON column's filter where they are not
    /// [`Clauses`]': SQLite's, which compare JSON values where its text
    /// would compare text (D116). Postgres's JSONB compares its values
    /// itself, and carries none.
    #[serde(default, rename = "jsonClauses")]
    pub json_clauses: Option<JsonClauses>,
    /// The rows `find_many` and `find_page` read unless told.
    pub default_limit: u32,
    /// The rows a one-to-many or `@manyToMany` relation read loads at most
    /// (sqlutil.ManyLimit, D90, D107).
    #[serde(default, rename = "manyLimit")]
    pub many_limit: Option<u64>,
    /// The most parameters one statement binds in the dialect, by which
    /// `upsert_many` batches its rows (D89): 65535 on Postgres, 32766 on
    /// SQLite. Zero in a definition a compiler before it wrote.
    #[serde(default)]
    pub max_parameters: usize,
    /// Who a repository opened as the system acts as (D87): the DB
    /// service's `outputs.sql.systemActor`, [`DEFAULT_SYSTEM_ACTOR`] unless
    /// set.
    #[serde(default)]
    pub system_actor: Option<SystemActor>,
    /// An update of a table with `updatedBy` needs an acting user, as a
    /// create of a table with `createdBy` does (D87).
    #[serde(default)]
    pub require_updated_by: bool,
    /// The statement a hard delete of a versioned table follows, which
    /// sets the transaction's history actor to its first parameter, and
    /// the statement that clears it (D17, D32); Postgres's alone.
    #[serde(default, rename = "historyActorCTE")]
    pub history_actor_cte: String,
    #[serde(default)]
    pub clear_history_actor: String,
    /// The tables, in the schema's order.
    pub tables: Vec<Table>,
    /// The declared queries (`@query`, D86), in query name order.
    #[serde(default)]
    pub queries: Vec<queries::Query>,
    /// The references of the database (D154): its `@references` tables,
    /// the tables a reference may point at, and the conversations whose
    /// ref blocks are references; none for a database with neither.
    #[serde(default)]
    pub references: Option<rowfeatures::RowReferencesDefinition>,
    /// The attachments of the database (D154): its `@attachments` tables;
    /// none for a database with none.
    #[serde(default)]
    pub attachments: Option<rowfeatures::AttachmentsDefinition>,
    /// The share links, the invitations and the people mentioned of the
    /// database (#1360): none for a database with none of them.
    #[serde(default)]
    pub share: Option<crate::share::ShareDefinition>,
    /// The tables that say what a person is (#1360), who may be another
    /// than the caller: none for a database with no guests, no share links,
    /// no public rows and no mentions.
    #[serde(default)]
    pub people: Option<crate::share::PeopleDefinition>,
    /// The environment's search index a search database holds (#740), on
    /// Postgres alone; none for any other database.
    #[serde(default)]
    pub environment_search: Option<search_tables::EnvironmentSearchDefinition>,
}

/// A database's system actor (D87): a user's id and the name an app shows
/// for it.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
pub struct SystemActor {
    /// The id, hyphenated.
    pub id: String,
    /// The name.
    pub name: String,
}

/// The system actor of a database whose DB service names none: the fixed
/// id the generated Go APIs export as `SystemUserID`.
pub const DEFAULT_SYSTEM_ACTOR: &str = "00000000-0000-4000-8000-000000000000";

impl Definition {
    /// Reads a definition from the JSON a types crate holds.
    pub fn parse(json: &str) -> Result<Self, Error> {
        let mut definition: Definition = serde_json::from_str(json)
            .map_err(|err| Error::Definition(format!("the ORM's definition: {err}")))?;
        let checks: Vec<(String, RowCheck)> = definition
            .tables
            .iter()
            .flat_map(|table| {
                let of = |check: &RowCheck| (table.name.clone(), check.clone());
                table.checks.iter().map(of)
            })
            .collect();
        let checks = Arc::new(checks);
        for table in &mut definition.tables {
            table.check()?;
            table.all_checks = Arc::clone(&checks);
        }
        Ok(definition)
    }

    /// The table of the type `name`.
    pub fn table(&self, name: &str) -> Result<&Table, Error> {
        self.tables
            .iter()
            .find(|table| table.name == name)
            .ok_or_else(|| Error::Definition(format!("the ORM has no table {name}")))
    }

    /// The declared query named `name`.
    pub fn query(&self, name: &str) -> Result<&queries::Query, Error> {
        self.queries
            .iter()
            .find(|query| query.name == name)
            .ok_or_else(|| Error::Definition(format!("the ORM has no query {name}")))
    }

    /// The table that is `access` to per-record access (D156):
    /// [`ACCESS_GRANTS`], [`ACCESS_LOG`] or [`ACCESS_ROLES`].
    pub fn access_table(&self, access: &str) -> Option<&Table> {
        self.tables
            .iter()
            .find(|table| table.access.as_deref() == Some(access))
    }

    /// The id the system acts as, hyphenated.
    pub fn system_actor_id(&self) -> &str {
        self.system_actor
            .as_ref()
            .map_or(DEFAULT_SYSTEM_ACTOR, |actor| actor.id.as_str())
    }
}

/// Best-effort post-write wake for a `@searchable` indexing queue (D155, #604).
#[cfg(feature = "postgres")]
pub(crate) fn wake_search_queue(definition: &Definition, queue: Option<&str>) {
    if let Some(queue) = queue.filter(|q| !q.is_empty()) {
        crate::wake::enqueued(
            &crate::wake::key(definition.database.as_deref(), queue),
            std::time::Duration::ZERO,
        );
    }
}

/// No-op when the `postgres` feature (and its `wake` module) is not enabled.
#[cfg(not(feature = "postgres"))]
pub(crate) fn wake_search_queue(_definition: &Definition, _queue: Option<&str>) {}

/// The parts of statements written around a column, `sqlutil.Clauses`:
/// format strings whose first `%s` is the column.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct Clauses {
    pub eq: String,
    pub ne: String,
    pub gt: String,
    pub gte: String,
    pub lt: String,
    pub lte: String,
    pub ilike: String,
    #[serde(rename = "in")]
    pub in_: String,
    pub none_of: String,
    /// A list filter's contains, overlaps and eq on a native array column;
    /// empty in a definition a compiler before list filters wrote, which
    /// refuses them.
    #[serde(default)]
    pub list_contains: String,
    #[serde(default)]
    pub list_overlaps: String,
    #[serde(default)]
    pub list_eq: String,
    pub is_null: String,
    pub is_not_null: String,
    pub search: String,
    pub exists: String,
    pub not_exists: String,
    pub set: String,
    pub set_null: String,
    pub page_key: String,
    pub placeholder: String,
    /// The value of a column a row of a batch insert leaves unset; empty
    /// on SQLite, whose VALUES take none, where a batch is inserted a row
    /// at a time.
    #[serde(default)]
    pub default: String,
    pub or: String,
    pub group: String,
    #[serde(rename = "where")]
    pub where_: String,
    pub and: String,
    pub order_by: String,
    pub order_term: String,
    pub limit: String,
    pub offset: String,
    pub changed: String,
    pub never: String,
    pub null: String,
    /// An upsert of many rows' assignment of the column `%s` from the
    /// value the row it would have inserted holds in the column `%s`, and
    /// that value (D89); empty in a definition a compiler before
    /// `upsert_many` wrote, which refuses it.
    #[serde(default)]
    pub set_excluded: String,
    #[serde(default)]
    pub excluded: String,
    /// Concurrent-safe ID-list (`UUID[]`) update and guard clauses (#814);
    /// empty in a definition written before list operations, which refuses
    /// them.
    #[serde(default)]
    pub list_add_set: String,
    #[serde(default)]
    pub list_add_changed: String,
    #[serde(default)]
    pub list_add_within_max: String,
    #[serde(default)]
    pub list_remove_set: String,
    #[serde(default)]
    pub list_remove_changed: String,
    #[serde(default)]
    pub list_patch_set: String,
    #[serde(default)]
    pub list_patch_within_max: String,
}

/// The conditions of a JSON column's filter, `sqlutil.JSONClauses`: `eq`
/// and `ne` of the column `%s` and its parameter's number `%d`, `in` and
/// `noneOf` of the column `%s` and the list `%s` of its parameters, each a
/// `value` of the parameter numbered `%d`.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct JsonClauses {
    pub eq: String,
    pub ne: String,
    #[serde(rename = "in")]
    pub in_: String,
    pub none_of: String,
    pub value: String,
}

/// A table's statements, `sqlutil.TableStatements`: format strings of `%s`
/// and `%d` alone. One a table has none of is empty.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
#[allow(missing_docs)]
pub struct Statements {
    pub columns: String,
    pub qualified_columns: String,
    pub get_one: String,
    pub live: String,
    pub live_where: String,
    pub live_condition: String,
    pub find_one: String,
    pub find_many: String,
    pub count: String,
    pub page: String,
    pub page_after_key: String,
    pub page_after: String,
    pub page_after_nulls: String,
    pub page_order: String,
    pub page_order_nulls: String,
    pub page_tiebreak: String,
    pub page_key_exists: String,
    pub insert: String,
    pub insert_many: String,
    pub update: String,
    pub version_fence: String,
    pub returning: String,
    pub update_many: String,
    pub updated_at: String,
    pub updated_by: String,
    pub upsert: String,
    pub soft_delete: String,
    pub soft_delete_if_version: String,
    /// A soft-deletable table's: what keeps a statement that names a row by
    /// its key to a deleted one, as `live` keeps it to a live one, and the
    /// condition of a list of deleted rows (#1360).
    pub deleted: String,
    pub deleted_condition: String,
    pub delete: String,
    pub delete_if_version: String,
    pub version: String,
    /// A table with an Encrypted<T> column's: the read of the rows another
    /// key sealed, and their reseal under the current one (D85).
    pub stale: String,
    pub reseal: String,
    /// Multi-tenancy SQL fragments for `@tenantScoped` tables (#923).
    #[serde(default)]
    pub tenant_column: String,
    #[serde(default)]
    pub tenant_condition: String,
    #[serde(default)]
    pub tenant_and: String,
    #[serde(default)]
    pub tenant_set_local: String,
    #[serde(default)]
    pub tenant_bypass_local: String,
    /// Refresh statements for materialized projection views (#664).
    #[serde(default)]
    pub refresh: String,
    #[serde(default)]
    pub refresh_concurrently: String,
}

/// A term of a table's own order ([`Table::table_order`]), in the
/// definition's dialect.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OrderTerm {
    /// The term, qualified by its table: a column, or a column of text as
    /// code points order it.
    pub sql: String,
    /// The same of the row a page key names.
    pub page_key: String,
    /// A column that may be null, whose nulls a page orders last.
    #[serde(default)]
    pub nulls: bool,
}

/// A table, as a types crate's `orm` module describes it.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Table {
    /// The table type.
    pub name: String,
    /// The table, quoted for SQL where it must be.
    pub table: String,
    /// The primary key's member.
    pub key: String,
    /// The columns, in the order every statement lists them.
    pub columns: Vec<Column>,
    /// The table's statements in the definition's dialect.
    pub statements: Statements,
    /// A table with `deletedAt`, which a delete stamps.
    #[serde(default)]
    pub soft_delete: bool,
    /// A @versioned table whose hard deletes set the history actor.
    #[serde(default)]
    pub history_actor: bool,
    /// The table's @fenced fields, in the order declared (D119); none for
    /// most tables.
    #[serde(default)]
    pub fences: Vec<Fence>,
    /// The @check declarations the database holds the table's rows to, in
    /// the order declared; none for most tables.
    #[serde(default)]
    pub checks: Vec<RowCheck>,
    /// The @check declarations of every table of the definition, each with its
    /// table's type: a delete that empties the link of another table's row may
    /// break one of that table's.
    #[serde(skip)]
    pub(crate) all_checks: Arc<Vec<(String, RowCheck)>>,
    /// The members that a link of another row holds the value of: the one
    /// that a plain ID refers to (value), and those that a link holds equal on
    /// both rows (within). The database refuses a write that changes one while
    /// such a row names this one.
    #[serde(default)]
    pub linked: Vec<String>,
    /// The order a person sets the rows of a table that composes Ordered
    /// in (#1316): what the use's `within` holds, when it names a field,
    /// then the row's position. A `find_page` that names no sort orders by
    /// its terms, then by the key, as a list with no sort reads in
    /// development and runtime mode. Its columns are not sort fields: no
    /// caller names them. Empty for every other table, whose pages read in
    /// key order.
    #[serde(default)]
    pub table_order: Vec<OrderTerm>,
    /// The search column, qualified, of a table with search fields (D62).
    #[serde(default)]
    pub search: Option<String>,
    /// A projection's search probe over its source table (D99): holds the
    /// view's rows to those whose source row matches the search words.
    #[serde(default)]
    pub search_probe: Option<String>,
    /// The unique keys by name, their fields joined by `,`.
    #[serde(default)]
    pub unique_keys: BTreeMap<String, UniqueKey>,
    /// The to-one relations of other tables that point at this one.
    #[serde(default)]
    pub referenced_by: Vec<Reference>,
    /// The to-one relations a filter reaches through, in column order.
    #[serde(default)]
    pub relations: Vec<Relation>,
    /// Why the table has no repository in this dialect: a column SQLite's
    /// repositories do not hold, or a name SQLite reserves. A table with
    /// one carries no statements.
    #[serde(default)]
    pub unsupported: Option<String>,
    /// The table composes behaviors (D103): a create, an update and a
    /// delete of a row go through the behaviors' core, which the
    /// repository's `Rules` runs.
    #[serde(default)]
    pub behaviors: Option<Behaviors>,
    /// What `merge_into` runs, for a table that implements Mergeable
    /// (D147); none for any other.
    #[serde(default)]
    pub merge: Option<Merge>,
    /// The one-to-many relations of the table (D90): a filter reaches
    /// through one to the rows that point back at the row, as a row rule's
    /// path and a grant's do (D156).
    #[serde(default)]
    pub many: Vec<Many>,
    /// An `@audience` table's resolved columns (D156), which a read for a
    /// caller compares the caller with.
    #[serde(default)]
    pub audience: Option<Audience>,
    /// What the table is to per-record access (D156): `grants`, the table
    /// of grants; `log`, the access log; `roles`, the UserRole table whose
    /// rows a grant's role names; `teamMembers`, the membership of the
    /// `@team` table's teams (#735). None for every other.
    #[serde(default)]
    pub access: Option<String>,
    /// On the `@teamMembers` table (#735), the statement that reads the
    /// teams the ids of its one parameter are members of, through every
    /// nesting, in the definition's dialect: on Postgres a `UUID[]`, on
    /// SQLite a JSON array of their text. [`crate::access::teams_of`] runs it.
    #[serde(default)]
    pub teams: Option<String>,
    /// The table's `@calendarSource` declarations (D152), which
    /// [`calendar::read_calendar`] merges; none for most tables, and on
    /// Postgres alone (D188).
    #[serde(default)]
    pub calendar: Vec<calendar::CalendarSource>,
    /// A `@searchable` table's index (D155), which
    /// [`search_tables::search_tables`] ranks and
    /// [`search_tables::index_search`] writes; Postgres alone (D188).
    #[serde(default)]
    pub searchable: Option<search_tables::SearchableDefinition>,
    /// The indexing queue woken on writes to `@accessGrants` when the
    /// database exports its search index to the environment (D155, #604).
    #[serde(default)]
    pub search_queue: Option<String>,
    /// The table's `@event` declarations (D153), which
    /// [`notify::Notifier::raise`] holds an event to and whose payload and
    /// title it reads; none for most tables, and on Postgres alone (D191).
    #[serde(default)]
    pub events: Vec<EventDefinition>,
    /// What the table is to the notifier (D153): its `@notifier` part
    /// (`inbox`, `deliveries`, `routes`, `preferences`, `subscriptions`,
    /// `channelTrust`, `replies`, `dispatch`), or `channelIdentities` for
    /// the table of channel identities; none for every other.
    #[serde(default)]
    pub notifier: Option<String>,
    /// A `@party` table (D157), whose rows are principals of kind party:
    /// the field a party is named by. None for every other table.
    #[serde(default)]
    pub party: Option<PartyDefinition>,
    /// What the table is to the conversations (D157): `conversations` or
    /// `messages`; none for every other.
    #[serde(default)]
    pub conversations: Option<String>,
    /// What the table is to the agent orchestration (D158): `definitions`,
    /// `runs`, `requests`, `policies`, `approvals` or `controls`; none for
    /// every other.
    #[serde(default)]
    pub agents: Option<String>,
    /// The table's `Seats` behavior metadata for row-rule filtering (D104,
    /// D108); none for a table that does not implement `Seats`.
    #[serde(default)]
    pub seats: Option<SeatsDefinition>,
    /// Whether this table is scoped per tenant (`@tenantScoped`, #923).
    #[serde(default)]
    pub tenant_scoped: bool,
    /// SQL column name holding the tenant id when `tenant_scoped` is true;
    /// defaults to `"tenant_id"`.
    #[serde(default)]
    pub tenant_column: Option<String>,
    /// Schema field names governed by `@stateMachine` on this table (#928).
    #[serde(default)]
    pub state_machines: Vec<String>,
    /// Whether this definition backs a PostgreSQL materialized projection view (#664).
    #[serde(default)]
    pub materialized: bool,
}

/// One declared seat of a table's `Seats` behavior (D104, D108).
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SeatDefinition {
    /// When set, the table's own column that holds an occupant of this seat
    /// instead of the occupants sub-table.
    #[serde(default)]
    pub from_field: Option<String>,
}

/// A table's `Seats` behavior metadata for row-rule filtering (D104, D108).
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SeatsDefinition {
    /// The occupants sub-table, quoted for SQL where it must be.
    pub table: String,
    /// The occupants sub-table's FK column pointing at the parent row's key, qualified.
    pub row_column: String,
    /// The occupants sub-table's seat column, qualified.
    pub seat_column: String,
    /// The occupants sub-table's subject column, qualified.
    pub subject_column: String,
    /// Declared seats by name.
    #[serde(default)]
    pub seats: BTreeMap<String, SeatDefinition>,
}

/// What a `@party` table says of its parties (D157).
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
pub struct PartyDefinition {
    /// The field a party is named by; none when it names none.
    #[serde(default)]
    pub title: Option<String>,
}

/// One `@event` of a table (D153): its kind, its default urgency, the
/// member a notice is titled by and the members its payload carries.
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
pub struct EventDefinition {
    /// Dotted lower-camel words: `ticket.overdue`.
    pub kind: String,
    /// `urgent`, `normal`, `digest` or `record`.
    pub urgency: String,
    /// The member a notice of it is titled by; the kind and the key unless
    /// set.
    #[serde(default)]
    pub title: Option<String>,
    /// The members of the row its payload carries.
    #[serde(default)]
    pub payload: Vec<String>,
}

/// What `merge_into` of a table that implements Mergeable runs (D147),
/// written at build time from the schema's relations and unique indexes,
/// in the definition's dialect (sqlutil's `MergePlan`): each statement
/// takes the key of the row merged away first and the key of the row that
/// stays second, and one with an actor the acting user third.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Merge {
    /// Reads the two rows, locked where the dialect locks a read: a row
    /// per one it finds, true for the row merged away.
    pub lock: String,
    /// A step deletes rows of a @versioned table, whose tombstone records
    /// the acting user (Postgres alone).
    #[serde(default)]
    pub history_actor: bool,
    /// The merge stamps a row deleted, so it needs an acting user before it
    /// writes, as a soft delete does.
    #[serde(default)]
    pub requires_user: bool,
    /// The links that hold fields equal on both of their rows (within) and
    /// that the merge could part: it refuses, before it writes, when one of
    /// them finds a row.
    #[serde(default)]
    pub parts: Vec<MergePart>,
    /// Has the constraints of the links whose rows and fields both move wait
    /// until the last step.
    #[serde(default)]
    pub defer: Option<String>,
    /// Holds the constraints that `defer` had wait again. SQLite's wait until
    /// the commit, and it has none.
    #[serde(default)]
    pub settle: Option<String>,
    /// The relations that reference the table, by source and field.
    #[serde(default)]
    pub steps: Vec<MergeStep>,
}

/// A link that holds fields equal on both of its rows (within), which a merge
/// could part.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct MergePart {
    /// Finds a row whose fields the merge would part, taking the key of the
    /// row merged away first and the key of the row that stays second.
    pub parted: String,
    /// Says what the merge would part.
    pub why: String,
}

/// The code of [`Error::Merge`] for a merge that would part the fields a link
/// holds equal on both of its rows.
pub const MERGE_PARTED: &str = "parted";

/// One relation that references a Mergeable table (D147).
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct MergeStep {
    /// What the counts name the step's rows by.
    pub source: String,
    /// What holds the reference.
    pub field: String,
    /// On a relation of the table to itself, reads whether the row that
    /// stays sits under the row merged away through it, at any depth.
    #[serde(default)]
    pub self_reference: Option<String>,
    /// Run first, counted nowhere: an Aliased use's insert of the name of
    /// the row merged away as an alias of the row that stays.
    #[serde(default)]
    pub before: Vec<MergeStatement>,
    /// The rows of a Collaborative table whose documents name the row
    /// merged away (#1348), each written through the core before the step's
    /// statements and counted by the step's source.
    #[serde(default)]
    pub documents: Option<MergeDocuments>,
    /// Each deletes the rows a unique key would refuse once repointed.
    #[serde(default)]
    pub collisions: Vec<MergeStatement>,
    /// Repoints every row that references the row merged away; empty for a
    /// delete-only step such as clearing outgoing `@references`.
    #[serde(default)]
    pub repoint: MergeStatement,
    /// The rows the step writes as per-record access holds them (D156);
    /// none for a step whose rows are the merged rows' own (an Aliased
    /// use's, and the pairs of a `@manyToMany` the table declares).
    #[serde(default)]
    pub reach: Option<MergeReach>,
}

/// The rows of a Collaborative table a merge writes the documents of (D147,
/// #1348): the editors' draft holds them too, so the behavior's own
/// operation names the row that stays, in both.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct MergeDocuments {
    /// The table's type.
    #[serde(rename = "type")]
    pub type_name: String,
    /// The member the behavior's operations sit under.
    pub member: String,
    /// The operation, whose parameters are `table`, `from` and `into`.
    pub operation: String,
    /// The type of the rows merged, as a document names it.
    pub table: String,
    /// Reads the keys of the rows, as text, by the key of the row merged
    /// away.
    pub rows: String,
}

/// The code of [`Error::Merge`] for a merge opened for a caller (D156)
/// that would repoint or delete a row of another table the caller may not
/// write.
pub const MERGE_OUT_OF_REACH: &str = "out_of_reach";

/// The rows a merge's step writes as per-record access holds them (D156):
/// a merge opened for a caller refuses, before it writes, when one of them
/// is a row the caller may not write.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct MergeReach {
    /// The table type whose access holds the rows.
    #[serde(rename = "type")]
    pub table: String,
    /// Reads one of them, `SELECT 1 FROM` the table `WHERE` a condition
    /// that takes the key of the row merged away first, which the
    /// conditions of the caller's write of the table's rows are added to.
    pub rows: String,
    /// `rows` takes the key of the row that stays second: the step removes
    /// deleted rows that reference it.
    #[serde(default)]
    pub into: bool,
}

/// One statement of a merge (D147): its SQL, and how it takes the acting
/// user, `uuid` for a uuid column, `text` for another, none when it takes
/// none.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct MergeStatement {
    /// The statement.
    pub sql: String,
    /// How it takes the acting user.
    #[serde(default)]
    pub actor: Option<String>,
}

/// What a merge did to the tables that referenced the row merged away
/// (D147), each by its type's name: the rows it repointed to the row that
/// stays, and the rows it deleted because a unique index of their table
/// would have refused them once repointed. No row is in both. The row
/// merged away is in neither.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize)]
pub struct MergeResult {
    /// The rows repointed, by table.
    pub repointed: BTreeMap<String, u64>,
    /// The rows deleted, by table.
    pub deleted: BTreeMap<String, u64>,
}

/// Join-table metadata for a `@manyToMany` relation (D107).
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ManyJoin {
    /// The join table, quoted where needed.
    pub table: String,
    /// The join table's owner key column, unquoted.
    pub owner_column: String,
    /// The join table's target key column, unquoted.
    pub target_column: String,
    /// Whether the join table carries a `tenant_id` column.
    #[serde(default)]
    pub tenant_scoped: bool,
    /// Reads `(owner_id, target_id)` pairs for owner keys in `IN (%s)`, with
    /// an optional extra WHERE suffix `%s`, bounded by `many_limit`.
    pub pairs: String,
    /// Filter probe: `owner.key IN (SELECT join.owner_col FROM join INNER JOIN target ON ...%s)`.
    pub probe: String,
}

/// A one-to-many or many-to-many relation of a table (D90, D107, D156):
/// the rows of another table whose to-one relation points back at the row,
/// or whose keys are linked through a `@manyToMany` join table.
#[derive(Clone, Debug, Deserialize)]
pub struct Many {
    /// The relation's member, which a filter reaches through or a relation read loads.
    pub name: String,
    /// The other table's type.
    pub target: String,
    /// The other table's member that holds the foreign key, `<field>Id`; empty
    /// for a `@manyToMany` join relation.
    #[serde(default)]
    pub column: String,
    /// Join-table metadata for a `@manyToMany` relation.
    #[serde(default)]
    pub join: Option<ManyJoin>,
}

/// What a read of an `@audience` table compares its caller with (D156):
/// the row's effective audience, null for everyone or the ids of the
/// principals it is visible to, and its effective agent access, each a
/// column qualified by its table. On a projection, `probe` is the view's
/// key in the keys of its source's rows of the WHERE `%s`.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct Audience {
    /// The effective audience's column: a `UUID[]` on Postgres, a JSON
    /// array of the ids' text on SQLite.
    pub effective: String,
    /// The effective agent access's column: `followRole`, `readOnly` or
    /// `none`.
    pub agents: String,
    /// A projection's probe of its source's rows.
    #[serde(default)]
    pub probe: Option<String>,
    /// Whether [`crate::share::MEMBERS_PRINCIPAL`] among `effective`'s ids is
    /// everyone, as on a table with `public` or `links` (#1360).
    #[serde(default)]
    pub members: bool,
    /// Whether the table's rows may be public, a null `effective` (#1360).
    #[serde(default)]
    pub public: bool,
    /// Whether a share link may open a row of the table (#1360).
    #[serde(default)]
    pub links: bool,
    /// The statement that resolves again a batch of the table's rows that
    /// inherit from one parent, on a table whose `@audience` names a queue
    /// (#734): [`resolve_audience`] runs it.
    #[serde(default)]
    pub resolve: Option<String>,
    /// The to-one relation the audience is inherited through: a create
    /// that names a row by it, and an update that moves the row under
    /// another, needs the caller to be able to write that row.
    #[serde(default)]
    pub parent: Option<AudienceParent>,
    /// The levels of a table whose `@audience` lists some (#1324), in
    /// order, the first [`AudienceLevel::Read`]. None on any other, where
    /// whoever sees a row may write it.
    #[serde(default)]
    pub levels: Vec<LevelColumn>,
    /// Who may change whom a row of a table with levels is shared with
    /// (#1324).
    #[serde(default)]
    pub sharing: Option<AudienceSharing>,
}

impl Audience {
    /// The level `need` asks for: the first the table lists at it or above,
    /// or its last when it lists none that high; none for a table with no
    /// levels, whose readers are its writers.
    pub fn needed_level(&self, need: AudienceNeed) -> Option<&LevelColumn> {
        match need {
            AudienceNeed::Read => self.levels.first(),
            AudienceNeed::Write => self.levels.last(),
            AudienceNeed::Level(level) => self
                .levels
                .iter()
                .find(|listed| listed.level >= level)
                .or(self.levels.last()),
        }
    }
}

/// The to-one relation an `@audience` is inherited through
/// ([`Audience::parent`]).
#[derive(Clone, Debug, Deserialize)]
pub struct AudienceParent {
    /// The member that holds its key, `<field>Id`.
    pub member: String,
    /// The type of the table it names.
    #[serde(rename = "type")]
    pub table: String,
}

/// What a caller may do with a row of an `@audience` table that lists
/// levels (#1324), from the least: each includes the ones before it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum AudienceLevel {
    /// Sees the row.
    Read,
    /// Also runs the operations that write beside the row: a comment on
    /// it, a change proposed to it.
    Comment,
    /// Also changes the row and deletes it.
    Edit,
}

impl AudienceLevel {
    /// The level's name: `read`, `comment` or `edit`.
    pub fn as_str(self) -> &'static str {
        match self {
            AudienceLevel::Read => "read",
            AudienceLevel::Comment => "comment",
            AudienceLevel::Edit => "edit",
        }
    }
}

/// What a caller may do with a row of a table whose `@audience` lists levels
/// (#1400).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct RowAccess {
    /// The last of the table's levels the caller holds on the row.
    pub level: AudienceLevel,
    /// Whether the caller may change whom the row is shared with.
    pub shares: bool,
}

/// One level of an `@audience` table (#1324) and its resolved column: the
/// principals who hold it or a later one, null for everyone.
#[derive(Clone, Debug, Deserialize)]
pub struct LevelColumn {
    /// The level.
    pub level: AudienceLevel,
    /// Its column, qualified by its table, in the form of
    /// [`Audience::effective`].
    pub effective: String,
}

/// Who may change whom a row is shared with (#1324): its owner, and a
/// caller who holds `permission`, when the table's `@audience` names one.
#[derive(Clone, Debug, Deserialize)]
pub struct AudienceSharing {
    /// The column of the row's owner, qualified by its table.
    pub owner: String,
    /// The permission.
    #[serde(default)]
    pub permission: Option<String>,
    /// The members that say whom a row is shared with, the owner's among
    /// them when a write may set it.
    pub members: Vec<String>,
}

impl AudienceSharing {
    /// Who changes whom a row is shared with, as a refusal says it.
    fn rule(&self) -> String {
        let holder = self
            .permission
            .as_ref()
            .map(|permission| format!(", or a caller with permission {permission},"))
            .unwrap_or_default();
        format!("its owner{holder} changes whom it is shared with")
    }
}

/// What a caller needs of a row (D156, #1324): `false` and `true` are a
/// read and a write.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AudienceNeed {
    /// To see it.
    Read,
    /// To write it: on a table with levels, its last.
    Write,
    /// One level of a table with levels; on any other, `Read` is a read and
    /// a later one a write.
    Level(AudienceLevel),
}

impl AudienceNeed {
    /// What a behavior's operation needs of its row: the level the build
    /// gives it on a table with levels, else whether it writes. A level
    /// this runtime does not know is a write's.
    pub fn of_operation(level: Option<&str>, writes: bool) -> Self {
        match level {
            None => writes.into(),
            Some("read") => AudienceNeed::Level(AudienceLevel::Read),
            Some("comment") => AudienceNeed::Level(AudienceLevel::Comment),
            Some("edit") => AudienceNeed::Level(AudienceLevel::Edit),
            Some(_) => AudienceNeed::Write,
        }
    }

    /// Whether seeing the row is enough.
    fn reads(self) -> bool {
        matches!(
            self,
            AudienceNeed::Read | AudienceNeed::Level(AudienceLevel::Read)
        )
    }

    /// Whether it changes the row itself, which neither seeing the row nor
    /// commenting on it lets a caller do.
    fn edits(self) -> bool {
        matches!(
            self,
            AudienceNeed::Write | AudienceNeed::Level(AudienceLevel::Edit)
        )
    }
}

impl From<bool> for AudienceNeed {
    fn from(write: bool) -> Self {
        if write {
            AudienceNeed::Write
        } else {
            AudienceNeed::Read
        }
    }
}

impl From<AudienceLevel> for AudienceNeed {
    fn from(level: AudienceLevel) -> Self {
        AudienceNeed::Level(level)
    }
}

/// What [`Table::access`] names: the table of grants (D156).
pub const ACCESS_GRANTS: &str = "grants";
/// What [`Table::access`] names: the access log (D156).
pub const ACCESS_LOG: &str = "log";
/// What [`Table::access`] names: the UserRole table a grant's role is a
/// row of (D156).
pub const ACCESS_ROLES: &str = "roles";
/// What [`Table::access`] names: the membership of the `@team` table's
/// teams (#735), whose [`Table::teams`] reads a caller's teams.
pub const ACCESS_TEAM_MEMBERS: &str = "teamMembers";

/// A fence of a table, a @fenced field (D119): a counter every write of a
/// column it covers sets to the stored value plus one, which a trigger
/// holds every writer to. An update, an update of many rows and an
/// upsert's update add its bump to their assignments
/// (`plan::fence_bumps`); a soft delete carries it in its statement.
#[derive(Clone, Debug, Deserialize)]
pub struct Fence {
    /// The fence's schema field (e.g. `planVersion`), as `expected_fences`
    /// and 409 responses name it.
    #[serde(default)]
    pub field: String,
    /// The fence's column, as a statement names it.
    pub column: String,
    /// The columns a write of which advances the fence, as a statement
    /// names them; none for a fence that counts every update of the row.
    #[serde(default)]
    pub covers: Vec<String>,
    /// The assignment that advances the fence by one.
    pub bump: String,
    /// The constraint name the fence's database trigger raises
    /// (`<table>_<column>_fence`).
    #[serde(default)]
    pub constraint: String,
}

/// A @check of a table's type, as a route answers the database's refusal
/// of a row it does not allow.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
pub struct RowCheck {
    /// The constraint that holds a row to it (`ck_<table>_<name>`).
    pub constraint: String,
    /// Its name, which an error gives as its validator.
    pub name: String,
    /// What a refusal says.
    pub message: String,
    /// The members of a body the error stands under.
    pub under: Vec<String>,
}

/// What a repository reads of the behaviors a table composes (D103): the
/// columns their fields own, which only their operations change.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Behaviors {
    /// The members of the columns the table's behaviors own.
    #[serde(default)]
    pub owned: Vec<String>,
    /// The behaviors keep sub-tables or arm deadlines, which an upsert's
    /// insert would leave unwritten, so the table has no upserts.
    #[serde(default)]
    pub no_upsert: bool,
    /// The operations on a row that ask only to read it, by the member they
    /// sit under, as the core declares them: those that write nothing
    /// (`comments`: `listMessages`) and those that write beside the row and
    /// ask to read it (`markRead`, Tree's `copy`, #1360). A
    /// caller who sees the row may run one of them, and every other
    /// operation needs a caller who may write it (D156).
    #[serde(default)]
    pub reads: BTreeMap<String, Vec<String>>,
    /// The operations of the table as a whole whose answer names one of
    /// its rows (Aliased's `resolve`), which the repositories keep to their
    /// caller (D156): the core reads every row.
    #[serde(default)]
    pub answers: Vec<AnsweredRow>,
    /// The uses whose behavior takes create parameters (#729), by the
    /// member a create's behaviors name them by: their use ids.
    #[serde(default)]
    pub creates: BTreeMap<String, String>,
    /// On a table whose `@audience` lists levels (#1324), the level each
    /// operation on a row needs, by the member it sits under. Empty on any
    /// other.
    #[serde(default)]
    pub levels: BTreeMap<String, BTreeMap<String, AudienceLevel>>,
    /// On a table whose `@audience` holds a write of some of its members to
    /// more than writing the row (a parent to inherit from, or sharing),
    /// the member its Revisions use's operations sit under: a change it
    /// proposes is held as an update that makes it.
    #[serde(default)]
    pub proposals: Option<String>,
}

/// An operation of a table as a whole whose answer names one of the
/// table's rows (D156): under `row`, an object whose `key` is the row's
/// key in its wire form, or null for none. Opened for a caller, the
/// repositories answer null there for a row the caller does not see, as
/// for an answer of no row.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct AnsweredRow {
    /// The member the use's operations sit under.
    pub member: String,
    /// The operation.
    pub operation: String,
    /// The member of the answer that holds the row.
    pub row: String,
}

impl Behaviors {
    /// Whether `operation` under `member` writes: every operation the
    /// definition does not name a read, so one written before it named
    /// them needs a caller who may write the row.
    pub fn writes(&self, member: &str, operation: &str) -> bool {
        !self
            .reads
            .get(member)
            .is_some_and(|reads| reads.iter().any(|read| read == operation))
    }

    /// What `operation` under `member` needs of its row: its level on a
    /// table with levels (#1324), else whether it writes.
    pub fn needs(&self, member: &str, operation: &str) -> AudienceNeed {
        self.levels
            .get(member)
            .and_then(|levels| levels.get(operation))
            .map_or_else(
                || self.writes(member, operation).into(),
                |level| (*level).into(),
            )
    }
}

impl Table {
    /// The relation `name` of the table, to-one or one-to-many, and the
    /// type of the table it reaches.
    pub fn relation_target(&self, name: &str) -> Option<&str> {
        self.relations
            .iter()
            .find(|relation| relation.field == name)
            .map(|relation| relation.target.as_str())
            .or_else(|| {
                self.many
                    .iter()
                    .find(|many| many.name == name)
                    .map(|many| many.target.as_str())
            })
    }

    /// The indexing queue woken on writes to this table: a `@searchable`
    /// table's own queue, or the first searchable table's queue for an
    /// `@accessGrants` table on an environment-search database (D155, #604).
    pub(crate) fn search_queue(&self) -> Option<&str> {
        self.searchable
            .as_ref()
            .and_then(|s| s.queue.as_deref())
            .or(self.search_queue.as_deref())
            .filter(|q| !q.is_empty())
    }

    fn check(&self) -> Result<(), Error> {
        if self.columns.iter().all(|column| column.name != self.key) {
            return Err(Error::Definition(format!(
                "table {} has no column for its key {}",
                self.name, self.key
            )));
        }
        Ok(())
    }

    /// The column of the member `name`.
    pub fn column(&self, name: &str) -> Option<&Column> {
        self.columns.iter().find(|column| column.name == name)
    }

    /// The key's column.
    pub fn key_column(&self) -> &Column {
        // `check` held the definition to having one.
        self.column(&self.key).unwrap_or(&self.columns[0])
    }

    /// The column that is the audit field `name`.
    pub fn audit(&self, name: &str) -> Option<&Column> {
        self.columns
            .iter()
            .find(|column| column.audit.as_deref() == Some(name))
    }

    /// The table's Encrypted<T> columns.
    pub fn encrypted(&self) -> impl Iterator<Item = &Column> {
        self.columns.iter().filter(|column| column.encrypted)
    }

    /// Whether the table's rows hold `_version`.
    pub fn versioned(&self) -> bool {
        self.columns.iter().any(|column| column.name == VERSION)
    }

    /// The SQL column name holding the tenant id for a `@tenantScoped` table;
    /// defaults to `"tenant_id"`.
    pub fn tenant_column_name(&self) -> &str {
        self.tenant_column
            .as_deref()
            .filter(|name| !name.is_empty())
            .or_else(|| {
                (!self.statements.tenant_column.is_empty())
                    .then_some(self.statements.tenant_column.as_str())
            })
            .unwrap_or("tenant_id")
    }
}

/// The member a row holds its version under, on an `@optimistic` table.
pub const VERSION: &str = "_version";

/// What the foreign key of a column names, by the members of the two rows.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct ColumnLink {
    /// The table type the column names a row of.
    #[serde(rename = "type")]
    pub table: String,
    /// The member of that row whose value the column holds, when it is not
    /// the key.
    pub value: Option<String>,
    /// The members that hold the same value on both rows: one of this row, by
    /// that of the row named.
    pub within: BTreeMap<String, String>,
    /// The constraint of a link that says within, and of one whose column
    /// another row's link holds the value of: by it a refusal is told to be
    /// this link's.
    pub constraint: Option<String>,
}

/// A column of a table and what the repositories write and filter.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Column {
    /// The row's member: the field, or `<field>Id` for a to-one relation's
    /// foreign key.
    pub name: String,
    /// The column, quoted for SQL where it must be.
    pub column: String,
    /// The schema field the column stores.
    pub field: String,
    /// The column qualified by its table, as a condition names it.
    pub qualified: String,
    /// The column holds its value as JSON.
    pub json: bool,
    /// The one kind of JSON value a JSON column holds, `array` or `object`,
    /// which its CHECK holds it to: null is no value of it. `None` for a
    /// column of any JSON value.
    pub json_kind: Option<String>,
    /// A RichText field's documents (#1348), which a create and an update
    /// are held to. Its null is SQL NULL, no document.
    pub rich_text: Option<RichTextColumn>,
    /// The column holds a list.
    pub list: bool,
    /// The column, or each element of its list, holds a UUID.
    pub uuid: bool,
    /// The column, or each element, holds a timestamp.
    pub timestamp: bool,
    /// The column, or each element, holds a date.
    pub date: bool,
    /// The column, or each element, holds a NUMERIC, a decimal's text in a
    /// row.
    pub numeric: bool,
    /// The column holds a location.
    pub point: bool,
    /// The column holds a duration.
    pub interval: bool,
    /// The column, or each element, holds a boolean.
    pub boolean: bool,
    /// The column, or each element, holds a BYTEA (BLOB on SQLite), canonical
    /// standard base64 text in JSON.
    pub binary: bool,
    /// The primary key.
    pub key: bool,
    /// A column the database fills unless a write sets it.
    pub auto: bool,
    /// 7 for a key whose new values are version 7 UUIDs, which begin with
    /// the time; `None` for version 4.
    pub uuid_version: Option<u8>,
    /// A column that takes no NULL.
    pub required: bool,
    /// Internal metadata, such as `_version`, which no write sets.
    pub internal: bool,
    /// An Encrypted<T> field's column, which holds its envelope (D85, #661).
    pub encrypted: bool,
    /// The v2 envelope type tag for a non-string Encrypted<T> column (#661);
    /// `None` for v1 strings.
    #[serde(default)]
    pub encrypted_tag: Option<String>,
    /// Companion `<col>_bidx` column (quoted) for a @blindIndex Encrypted<T> column (#661).
    #[serde(default)]
    pub blind_index_column: Option<String>,
    /// Companion `<col>_bidx` column qualified by table for equality filters (#661).
    #[serde(default)]
    pub blind_index_qualified: Option<String>,
    /// The audit field the column is: `createdAt`, `updatedAt`,
    /// `createdBy`, `updatedBy`, `deletedAt` or `deletedBy`.
    pub audit: Option<String>,
    /// The target type of a to-one relation, whose key the column holds.
    pub relation: Option<String>,
    /// The foreign key of a plain ID (ForeignKey), and of a relation that
    /// holds members equal on both rows (within).
    pub link: Option<ColumnLink>,
    /// The schema's default, which a create that leaves the member unset
    /// writes.
    pub default: Option<Value>,
    /// The operations of the column's filter, in the order their
    /// conditions are written.
    pub filter: Vec<String>,
    /// A column `find_page` orders by.
    pub sortable: bool,
}

/// What a RichText column's documents are checked against: the field's JSON
/// Schema.
#[derive(Clone)]
pub struct RichTextColumn(Arc<RichTextSpec>);

impl fmt::Debug for RichTextColumn {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("RichTextColumn")
    }
}

impl<'de> Deserialize<'de> for RichTextColumn {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let schema = Value::deserialize(deserializer)?;
        RichTextSpec::from_value(&schema)
            .map(|spec| Self(Arc::new(spec)))
            .map_err(serde::de::Error::custom)
    }
}

impl RichTextColumn {
    /// Refuses a document the field may not hold, with each problem's place
    /// in it.
    fn check(&self, document: &Value) -> Result<(), String> {
        let problems = check_rich_text(document, Some(&self.0));
        if problems.is_empty() {
            return Ok(());
        }
        Err(rich_text_messages(&problems).join("; "))
    }
}

impl Column {
    /// Whether a null written to the column is the JSON null: a column of
    /// any JSON value that takes no NULL.
    fn json_null(&self) -> bool {
        self.json && self.required && self.rich_text.is_none() && self.json_kind.is_none()
    }

    /// Whether the column holds a list of UUIDs (not JSON or encrypted),
    /// eligible for concurrent-safe add/remove list operations (#814).
    pub(crate) fn is_id_list(&self) -> bool {
        self.list && self.uuid && !self.json && !self.encrypted
    }

    /// The column's name without the quotes SQL needs around it.
    pub fn unquoted(&self) -> &str {
        self.column.trim_matches('"')
    }

    /// The table type the column names a row of: a to-one relation's target,
    /// or that of a plain ID a foreign key holds.
    pub fn names(&self) -> Option<&str> {
        self.relation
            .as_deref()
            .or_else(|| self.link.as_ref().map(|link| link.table.as_str()))
    }

    /// The link of a column that holds members equal on both rows (within).
    pub(crate) fn paired(&self) -> Option<&ColumnLink> {
        self.link.as_ref().filter(|link| !link.within.is_empty())
    }
}

/// A unique key an upsert is keyed by.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct UniqueKey {
    /// The conflict target of an upsert on the key.
    pub conflict: String,
    /// The assignment of the update an upsert that sets nothing names.
    pub keep: String,
    /// The read of the rows that hold the keys of the tuples `%s`; empty
    /// for a key over an expression.
    pub rows: String,
    /// An expression key's read of the row that holds one input's value
    /// of it, its parameters the key's columns' values in order.
    pub held: String,
    /// A unique index with an expression among its keys.
    pub expression: bool,
    /// What an `upsert_many` asks about a batch of inputs on a key of
    /// several parts, one of them an expression; none for a key over one
    /// expression, whose `held` says it all.
    pub batch: Option<UniqueKeyBatch>,
}

/// The statements of an `upsert_many` on a key of several parts.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct UniqueKeyBatch {
    /// A text that holds a row's value of each part of the key, null when
    /// one is.
    pub key: String,
    /// That text of each tuple `%s`: an input's place, and its columns'
    /// values.
    pub eval: String,
    /// The row that holds each tuple's value of the key.
    pub rows: String,
    /// The type each value of a tuple is cast to; empty on SQLite.
    pub types: Vec<String>,
}

/// A to-one relation of another table that points at a table: the filter
/// member that probes for it.
#[derive(Clone, Debug, Deserialize)]
pub struct Reference {
    /// The filter's member, `referencedBy<Source><Field>`.
    pub filter: String,
    /// The probe, the rows of the source that point at the row.
    pub probe: String,
    /// What leaves the source's deleted rows out of the probe.
    #[serde(default)]
    pub live: String,
}

/// A to-one relation of a table to another of its database (D90).
#[derive(Clone, Debug, Deserialize)]
pub struct Relation {
    /// The relation field, the member a filter reaches through.
    pub field: String,
    /// The target's table type.
    pub target: String,
    /// A filter through the relation: the foreign key in the keys of the
    /// target's rows of the WHERE `%s`.
    pub probe: String,
}

/// What a repository's read or write failed with.
#[derive(Debug)]
pub enum Error {
    /// A read or a write that names no live row.
    NotFound(String),
    /// A declared query returning `one` or `optional` read more than one row (D95).
    TooManyRows(String),
    /// A write that stamps the acting user, with none (D87).
    NoUser,
    /// A read or write against a `@tenantScoped` table without a
    /// `TenantContext` (and without `system_bypass` on non-insert operations)
    /// (#923).
    NoTenant(String),
    /// `find_page`'s after key holds no key, or its row no longer exists
    /// in an order by another column (D60).
    PageKey(String),
    /// A write fenced on a version the row has moved from.
    VersionConflict(String),
    /// A list-mutation operation (`add`) would exceed the maximum number of
    /// entries allowed for the ID-list column (#814).
    ListLimit(String),
    /// What the caller passed is no input of the table: a filter of a
    /// member it has none of, a create without a required member.
    Invalid(String),
    /// The database refused a row: a unique key another row holds, a
    /// foreign key that names no row, a column that takes no null, or a
    /// check.
    Constraint(Constraint),
    /// The database refused a row that breaks a `@check` of its table.
    CheckViolation(Box<CheckViolation>),
    /// SQLite's writer was held past the busy timeout, or Postgres ended
    /// the transaction to break a deadlock or a serialization failure: the
    /// write may be tried again (D58, #819).
    Busy(String),
    /// The behaviors' core refused the command (D103), as its `Rules`
    /// says it. Boxed, so a result that may hold one stays small.
    Refused(Box<Refusal>),
    /// A merge the repository refuses before it writes (D147): of a row
    /// into itself (`self`), into a row that sits under the one merged
    /// away, at any depth, through a relation of the table to itself
    /// (`self_reference`),
    /// or, opened for a caller (D156), one that would repoint or delete a
    /// row of another table the caller may not write (`out_of_reach`),
    /// which a table operation answers 403.
    Merge {
        /// `self`, `self_reference`, `parted` or `out_of_reach`.
        code: &'static str,
        /// What it says.
        message: String,
    },
    /// A party's or an agent run's write that leaves a row its grants do
    /// not reach (D156): a create under a target no grant names; or a write
    /// of a row the caller reads and may not write so (#1324), with what it
    /// lacks. A table operation answers it 403, and its transaction keeps
    /// nothing.
    AccessRefused {
        /// What it says.
        message: String,
        /// What the caller lacks on a row it reads: a level of the table's
        /// `@audience`, `comment` or `edit`, or `share`.
        needs: Option<&'static str>,
    },
    /// A create or a move under a row to inherit an audience from that is
    /// not there for the caller: none holds the key, or the caller does not
    /// see the one that does. A table operation answers both as it answers
    /// a key no row holds.
    ParentNotFound {
        /// The member that holds the key.
        member: String,
        /// The type of the table it names.
        table: String,
        /// What it says.
        message: String,
    },
    /// An `Encrypted<T>` column's value could not be sealed or opened.
    Encryption(String),
    /// The definition, or a row the database holds, is not what the
    /// repository reads.
    Definition(String),
    /// Any other failure of the database.
    Database(String),
}

/// A refusal of the behaviors' core (D16, D103): its code, its status, its
/// message and the details a problem carries.
#[derive(Clone, Debug, PartialEq)]
pub struct Refusal {
    /// The refusal's code, `not_found`, `forbidden`, `vetoed`.
    pub code: String,
    /// The HTTP status the code answers with, the core's for each.
    pub status: u16,
    /// What it says.
    pub message: String,
    /// The details of the problem it is answered as.
    pub details: Value,
}

/// What kind of constraint refused a row.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ConstraintKind {
    /// A unique key another row holds.
    Unique,
    /// A foreign key that names no row, or a row others point at.
    ForeignKey,
    /// A column that takes no null.
    NotNull,
    /// A check constraint.
    Check,
}

/// A row the database refused.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Constraint {
    /// The kind of constraint.
    pub kind: ConstraintKind,
    /// The columns the database named, unquoted, when it named any.
    pub columns: Vec<String>,
    /// The constraint name the database reported, when it named one (e.g.
    /// a `@fenced` trigger's `<table>_<column>_fence`, a `@stateMachine`
    /// guard's `<table>_<column>_transition_guard` or a `@check`'s
    /// `ck_<table>_<name>`).
    pub constraint: Option<String>,
    /// The database's message.
    pub message: String,
}

/// A row the database refused because it breaks a `@check` of its table.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CheckViolation {
    /// The table's type.
    pub table: String,
    /// The check, which the validators of the same values name in an error.
    pub check: RowCheck,
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::NotFound(message)
            | Error::TooManyRows(message)
            | Error::NoTenant(message)
            | Error::PageKey(message)
            | Error::VersionConflict(message)
            | Error::ListLimit(message)
            | Error::Invalid(message)
            | Error::Busy(message)
            | Error::Encryption(message)
            | Error::Definition(message)
            | Error::Database(message) => f.write_str(message),
            Error::NoUser => f.write_str(
                "no acting user: the write stamps who made it; open the repositories as a user, or as the system",
            ),
            Error::Constraint(constraint) => f.write_str(&constraint.message),
            Error::CheckViolation(broken) => f.write_str(&broken.check.message),
            Error::Refused(refusal) => write!(f, "{}: {}", refusal.code, refusal.message),
            Error::Merge { message, .. }
            | Error::AccessRefused { message, .. }
            | Error::ParentNotFound { message, .. } => f.write_str(message),
        }
    }
}

impl std::error::Error for Error {}

impl Error {
    /// The error of a statement on `table`: a row, of it or of a table whose
    /// rows name its own, that breaks a `@check` is an
    /// [`Error::CheckViolation`], and any other error stays as it is.
    pub fn on(self, table: &Table) -> Self {
        let Error::Constraint(Constraint {
            kind: ConstraintKind::Check,
            constraint: Some(name),
            ..
        }) = &self
        else {
            return self;
        };
        let broken = table
            .all_checks
            .iter()
            .find(|(_, check)| check.constraint == *name);
        match broken {
            Some((of, check)) => Error::CheckViolation(Box::new(CheckViolation {
                table: of.clone(),
                check: check.clone(),
            })),
            None => self,
        }
    }

    /// A refusal of the behaviors' core (D103) as a repository's error:
    /// its code, the status the code answers with, its message and the
    /// details its problem carries. The core's `busy`, a row that kept
    /// moving or a writer held past its timeout, is [`Error::Busy`], which
    /// the caller may try again.
    pub fn refused(
        code: &str,
        status: u16,
        message: impl Into<String>,
        details: Option<Values>,
    ) -> Self {
        let message = message.into();
        if code == "busy" {
            return Error::Busy(message);
        }
        Error::Refused(Box::new(Refusal {
            code: code.to_owned(),
            status,
            message,
            details: details.map_or(Value::Null, Value::Object),
        }))
    }
}

fn invalid(message: impl Into<String>) -> Error {
    Error::Invalid(message.into())
}

/// The order of `find_one` and `find_many`: a column's member, ascending
/// or descending.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OrderBy {
    /// The member.
    pub field: String,
    /// Descending.
    pub desc: bool,
}

impl OrderBy {
    /// Ascending by `field`.
    pub fn asc(field: impl Into<String>) -> Self {
        Self {
            field: field.into(),
            desc: false,
        }
    }

    /// Descending by `field`.
    pub fn desc(field: impl Into<String>) -> Self {
        Self {
            field: field.into(),
            desc: true,
        }
    }
}

/// The options of `find_one` and `find_many`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct FindOptions {
    /// The order, by each column in turn.
    pub order_by: Vec<OrderBy>,
    /// At most this many rows, the definition's default unless set;
    /// `find_many` alone.
    pub limit: Option<u32>,
    /// Skips this many rows first; `find_many` alone.
    pub offset: Option<u32>,
    /// Reads soft-deleted rows too.
    pub include_deleted: bool,
    /// Reads soft-deleted rows alone (#1360), the last deleted first unless
    /// `order_by` orders them. On a table that composes `Tree` it leaves out
    /// the rows another row's delete took along. [`Error::Invalid`] on a
    /// table without `deletedAt`.
    pub deleted_only: bool,
    /// Reads the rows without counting them first: `find_many`'s total is
    /// then `None` (D89).
    pub skip_count: bool,
}

/// The rows `find_many` read, and how many its filter finds in all unless
/// the options skipped the count.
#[derive(Clone, Debug, PartialEq)]
pub struct Found<R> {
    /// The rows.
    pub rows: Vec<R>,
    /// How many rows the filter finds.
    pub total: Option<u64>,
}

/// The options of `find_page`.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct PageOptions {
    /// The sort field's member; the key unless set.
    pub sort: Option<String>,
    /// Descending.
    pub desc: bool,
    /// Multi-field sort terms (D60, amended). When non-empty, takes precedence
    /// over `sort` and `desc`.
    pub sorts: Vec<OrderBy>,
    /// The key of the last row of the page before, in its wire form; the
    /// first page without it.
    pub after: Option<Value>,
    /// The rows a page holds; the definition's default unless set.
    pub limit: Option<u32>,
    /// Reads soft-deleted rows too.
    pub include_deleted: bool,
    /// Reads soft-deleted rows alone (#1360), the last deleted first unless
    /// a sort orders them, as [`FindOptions::deleted_only`] does. A page
    /// after a key whose row was restored since is [`Error::PageKey`] in
    /// that order, which the row has no place in.
    pub deleted_only: bool,
}

/// A page of rows in `find_page`'s order, and the key of its last row when
/// more follow.
#[derive(Clone, Debug, PartialEq)]
pub struct RowPage<R> {
    /// The rows.
    pub rows: Vec<R>,
    /// The key of the last row, in its wire form, when more rows follow.
    pub next: Option<Value>,
}

/// What a write of one row takes beside its key and fields.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct WriteOptions {
    /// Fences the write on the row's `_version`: a row that has moved from
    /// it is [`Error::VersionConflict`].
    pub expected_version: Option<i64>,
    /// Fences `update_one` on one or more `@fenced` counters (D119): each
    /// entry names a `@fenced` field of the table and the counter value the
    /// caller read. The update writes only when every named counter still
    /// holds that value, advancing each by one, and returns
    /// [`Error::VersionConflict`] when the live row has moved or
    /// [`Error::NotFound`] when no live row holds the key.
    pub expected_fences: BTreeMap<String, i64>,
    /// The caller's preconditions (D16, D104), each use's entry by its use
    /// id, which the behaviors' core checks; a table that composes no
    /// behaviors refuses any.
    pub preconditions: Option<Values>,
}

impl WriteOptions {
    /// Adds an expected `@fenced` counter value to the write options (D119).
    #[must_use]
    pub fn with_fence(mut self, field: impl Into<String>, expected: i64) -> Self {
        self.expected_fences.insert(field.into(), expected);
        self
    }
}

/// What a create of one row takes beside its fields (#729): `behaviors`,
/// each use's create parameters by the use's member (`recurrence`), which
/// the behaviors' core checks and each use's initializer runs in the
/// create's command, so the row is inserted with what they set in one
/// transaction. A member the table has no use under that takes them is
/// [`Error::Invalid`], and a table that composes no behaviors refuses any.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct CreateOptions {
    pub behaviors: Values,
}

/// The options of `upsert_one`.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct UpsertOptions {
    /// Updates the row that holds the key only when a field the update
    /// sets differs from what the row holds (D89).
    pub only_if_changed: bool,
}

/// The options of `upsert_many` (D89).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct UpsertManyOptions {
    /// Updates a row that holds an input's key only when a field the
    /// update sets differs from what the row holds.
    pub only_if_changed: bool,
    /// The most rows one statement writes; none is as many as the
    /// dialect binds the parameters of. More rows than a batch take a
    /// statement each, in the caller's transaction.
    pub batch: Option<usize>,
}

/// What an upsert did with a row (D89).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum UpsertStatus {
    /// It inserted the row.
    Inserted,
    /// It updated the row that held the key.
    Updated,
    /// It left that row as it was.
    Unchanged,
}

/// A row an upsert wrote or found, and what it did with it.
#[derive(Clone, Debug, PartialEq)]
pub struct Upserted<R> {
    /// The row.
    pub row: R,
    /// What the upsert did.
    pub status: UpsertStatus,
}

/// The conditions of a `@blindIndex` `Encrypted<T>` column (#661): exact
/// equality (`eq`, `in_`) over its keyed HMAC-SHA256 digest and `is_null`.
/// Range, substring, and negated filters are refused by construction.
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct BlindIndex<T> {
    /// The encrypted field equals the value.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub eq: Option<T>,
    /// The encrypted field equals one of the values; no condition when empty.
    #[serde(rename = "in", skip_serializing_if = "Vec::is_empty")]
    pub in_: Vec<T>,
    /// The column is null, or is not.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub is_null: Option<bool>,
}

impl<T> Default for BlindIndex<T> {
    fn default() -> Self {
        Self {
            eq: None,
            in_: Vec::new(),
            is_null: None,
        }
    }
}

/// The conditions of a column that compares for equality alone: a UUID, a
/// boolean, JSON. Each member set is one condition, all of them ANDed.
/// `ne` and `not_in` keep the rows `eq` and `in_` leave out, a row whose
/// column is NULL among them (D112).
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Equals<T> {
    /// The column is the value.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub eq: Option<T>,
    /// The column is not the value, or is null.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ne: Option<T>,
    /// The column is one of the values; no condition when empty.
    #[serde(rename = "in", skip_serializing_if = "Vec::is_empty")]
    pub in_: Vec<T>,
    /// The column is none of the values, or is null; no condition when
    /// empty.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub not_in: Vec<T>,
    /// The column is null, or is not.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub is_null: Option<bool>,
}

/// The conditions of a column that orders: a number, a date, a timestamp,
/// a decimal. `between` is `[min, max]`, both included.
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct Ordered<T> {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub eq: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ne: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub gt: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub gte: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lt: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lte: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub between: Option<(T, T)>,
    #[serde(rename = "in", skip_serializing_if = "Vec::is_empty")]
    pub in_: Vec<T>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub not_in: Vec<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub is_null: Option<bool>,
}

/// The conditions of a column of text. `ilike` keeps the rows that contain
/// the text, in any case; the text is a LIKE pattern's, so the caller
/// escapes a `%`, a `_` and a backslash it means literally.
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct Text<T> {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub eq: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ne: Option<T>,
    #[serde(rename = "in", skip_serializing_if = "Vec::is_empty")]
    pub in_: Vec<T>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub not_in: Vec<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ilike: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub is_null: Option<bool>,
}

/// The conditions of a native array column: containment (`@>`), overlap
/// (`&&`), equality (`=`) and `IS NULL`. Each member set is one condition,
/// all of them ANDed. `Some(vec![])` compares against an empty array;
/// `None` adds no condition.
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct List<T> {
    /// The column holds every value in the list (`@>` on Postgres).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub contains: Option<Vec<T>>,
    /// The column holds at least one value in the list (`&&` on Postgres).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub overlaps: Option<Vec<T>>,
    /// The column equals the list (`=` on Postgres).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub eq: Option<Vec<T>>,
    /// The column is null, or is not.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub is_null: Option<bool>,
}

// Default by hand: a derive would ask it of T, which a filter holds none of
// until set.
impl<T> Default for Equals<T> {
    fn default() -> Self {
        Self {
            eq: None,
            ne: None,
            in_: Vec::new(),
            not_in: Vec::new(),
            is_null: None,
        }
    }
}

impl<T> Default for Ordered<T> {
    fn default() -> Self {
        Self {
            eq: None,
            ne: None,
            gt: None,
            gte: None,
            lt: None,
            lte: None,
            between: None,
            in_: Vec::new(),
            not_in: Vec::new(),
            is_null: None,
        }
    }
}

impl<T> Default for Text<T> {
    fn default() -> Self {
        Self {
            eq: None,
            ne: None,
            in_: Vec::new(),
            not_in: Vec::new(),
            ilike: None,
            is_null: None,
        }
    }
}

impl<T> Default for List<T> {
    fn default() -> Self {
        Self {
            contains: None,
            overlaps: None,
            eq: None,
            is_null: None,
        }
    }
}

impl<T> Equals<T> {
    /// The rows whose column is `value`.
    pub fn eq(value: T) -> Self {
        Self {
            eq: Some(value),
            ..Self::default()
        }
    }
}

impl<T> Ordered<T> {
    /// The rows whose column is `value`.
    pub fn eq(value: T) -> Self {
        Self {
            eq: Some(value),
            ..Self::default()
        }
    }
}

impl<T> Text<T> {
    /// The rows whose column is `value`.
    pub fn eq(value: T) -> Self {
        Self {
            eq: Some(value),
            ..Self::default()
        }
    }
}

impl<T> List<T> {
    /// The rows whose list holds every value in `values`.
    pub fn contains(values: Vec<T>) -> Self {
        Self {
            contains: Some(values),
            ..Self::default()
        }
    }

    /// The rows whose list shares at least one value with `values`.
    pub fn overlaps(values: Vec<T>) -> Self {
        Self {
            overlaps: Some(values),
            ..Self::default()
        }
    }

    /// The rows whose list equals `values`.
    pub fn eq(values: Vec<T>) -> Self {
        Self {
            eq: Some(values),
            ..Self::default()
        }
    }
}

// A route's typed filter (D106, D112) is a repository's: its `contains`,
// which matches the text itself, is `ilike` with the pattern's characters
// escaped.
impl<T> From<crate::filter::Equals<T>> for Equals<T> {
    fn from(filter: crate::filter::Equals<T>) -> Self {
        Self {
            eq: filter.eq,
            ne: filter.ne,
            in_: filter.in_,
            not_in: filter.not_in,
            is_null: filter.is_null,
        }
    }
}

impl<T> From<crate::filter::Equals<T>> for Ordered<T> {
    fn from(filter: crate::filter::Equals<T>) -> Self {
        Self {
            eq: filter.eq,
            ne: filter.ne,
            gt: None,
            gte: None,
            lt: None,
            lte: None,
            between: None,
            in_: filter.in_,
            not_in: filter.not_in,
            is_null: filter.is_null,
        }
    }
}

impl<T> From<crate::filter::Equals<T>> for Text<T> {
    fn from(filter: crate::filter::Equals<T>) -> Self {
        Self {
            eq: filter.eq,
            ne: filter.ne,
            in_: filter.in_,
            not_in: filter.not_in,
            ilike: None,
            is_null: filter.is_null,
        }
    }
}

impl<T> From<crate::filter::Ordered<T>> for Ordered<T> {
    fn from(filter: crate::filter::Ordered<T>) -> Self {
        Self {
            eq: filter.eq,
            ne: filter.ne,
            gt: filter.gt,
            gte: filter.gte,
            lt: filter.lt,
            lte: filter.lte,
            between: None,
            in_: filter.in_,
            not_in: filter.not_in,
            is_null: filter.is_null,
        }
    }
}

impl<T> From<crate::filter::Text<T>> for Text<T> {
    fn from(filter: crate::filter::Text<T>) -> Self {
        Self {
            eq: filter.eq,
            ne: filter.ne,
            in_: filter.in_,
            not_in: filter.not_in,
            ilike: filter.contains.as_deref().map(escape_like),
            is_null: filter.is_null,
        }
    }
}

/// Parts of a repository filter split for relation-path lowering (#811, D112):
/// positive operators (evaluated on the related row), `ne`, `not_in`, and
/// `is_null` (evaluated via `not` on the outer filter).
pub type PathFilterParts<F, T> = (Option<F>, Option<T>, Option<Vec<T>>, Option<bool>);

impl<T> Equals<T> {
    /// Splits this filter into positive operators, `ne`, `not_in`, and `is_null`.
    #[must_use]
    pub fn into_path_parts(mut self) -> PathFilterParts<Self, T> {
        let ne = self.ne.take();
        let not_in = std::mem::take(&mut self.not_in);
        let is_null = self.is_null.take();
        let has_positive = self.eq.is_some() || !self.in_.is_empty();
        let not_in = (!not_in.is_empty()).then_some(not_in);
        (has_positive.then_some(self), ne, not_in, is_null)
    }
}

impl<T> Ordered<T> {
    /// Splits this filter into positive operators, `ne`, `not_in`, and `is_null`.
    #[must_use]
    pub fn into_path_parts(mut self) -> PathFilterParts<Self, T> {
        let ne = self.ne.take();
        let not_in = std::mem::take(&mut self.not_in);
        let is_null = self.is_null.take();
        let has_positive = self.eq.is_some()
            || self.gt.is_some()
            || self.gte.is_some()
            || self.lt.is_some()
            || self.lte.is_some()
            || self.between.is_some()
            || !self.in_.is_empty();
        let not_in = (!not_in.is_empty()).then_some(not_in);
        (has_positive.then_some(self), ne, not_in, is_null)
    }
}

impl<T> Text<T> {
    /// Splits this filter into positive operators, `ne`, `not_in`, and `is_null`.
    #[must_use]
    pub fn into_path_parts(mut self) -> PathFilterParts<Self, T> {
        let ne = self.ne.take();
        let not_in = std::mem::take(&mut self.not_in);
        let is_null = self.is_null.take();
        let has_positive = self.eq.is_some() || self.ilike.is_some() || !self.in_.is_empty();
        let not_in = (!not_in.is_empty()).then_some(not_in);
        (has_positive.then_some(self), ne, not_in, is_null)
    }
}

/// `text` with the characters a LIKE pattern reads, `%`, `_` and the
/// backslash that escapes them, escaped: the pattern of a filter's
/// `contains`, which matches the text itself.
pub fn escape_like(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for c in text.chars() {
        if matches!(c, '%' | '_' | '\\') {
            out.push('\\');
        }
        out.push(c);
    }
    out
}

/// A probe for the rows another table's relation points from.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ReferencedBy {
    /// Keeps the rows some row points at, or those none does.
    pub exists: bool,
    /// Counts soft-deleted rows of the other table too.
    pub include_deleted: bool,
}

/// The cell an `Encrypted<T>` column's envelope is bound to (D85): the
/// table type, the schema field and the row's key, a UUID hyphenated.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct FieldCell<'a> {
    /// The table type.
    pub table: &'a str,
    /// The schema field.
    pub field: &'a str,
    /// The row's key.
    pub row: &'a str,
}

/// The keys of a database's `Encrypted<T>` fields (D85): what seals a
/// value into the envelope its column holds, and opens one. A server's
/// are the [`FieldKeyring`] of the DB service's key secret.
pub trait FieldKeys: Send + Sync {
    /// The envelope of `plaintext` in `cell`, under the current key.
    fn seal(&self, cell: FieldCell<'_>, plaintext: &str) -> Result<String, String>;
    /// The plaintext of `envelope`, which a key of the ring sealed for
    /// `cell`.
    fn open(&self, cell: FieldCell<'_>, envelope: &str) -> Result<String, String>;
    /// The start of every envelope the current key seals, as a LIKE
    /// pattern, by which a reencrypt reads the rows another key sealed;
    /// none for keys that cannot say, which reseal nothing.
    fn current_prefix(&self) -> Option<String> {
        None
    }
    /// Whether `envelope` was sealed under the current key.
    fn is_current(&self, envelope: &str) -> bool {
        let _ = envelope;
        false
    }
    /// Whether `token` is a blind index token derived under the current key (#661).
    fn is_current_blind_index(&self, token: &str) -> bool {
        let _ = token;
        false
    }
    /// The v2 typed envelope of canonical JSON `payload` tagged with `type_tag` (#661).
    fn seal_value(
        &self,
        cell: FieldCell<'_>,
        type_tag: &str,
        payload: &str,
    ) -> Result<String, String> {
        let _ = (cell, type_tag, payload);
        Err("typed field envelopes are not supported by this keyring".to_owned())
    }
    /// Opens a v2 typed envelope, verifying `expected_type_tag` (#661).
    fn open_value(
        &self,
        cell: FieldCell<'_>,
        expected_type_tag: &str,
        envelope: &str,
    ) -> Result<String, String> {
        let _ = (cell, expected_type_tag, envelope);
        Err("typed field envelopes are not supported by this keyring".to_owned())
    }
    /// Opens either a v1 string envelope or a v2 typed envelope, returning
    /// `(payload, type_tag)` where `type_tag` is empty for v1 (#661).
    fn open_any(&self, cell: FieldCell<'_>, envelope: &str) -> Result<(String, String), String> {
        self.open(cell, envelope)
            .map(|plain| (plain, String::new()))
    }
    /// Computes the blind index token for a string field under the current key (#661).
    fn blind_index(&self, table: &str, field: &str, value: &str) -> Result<String, String> {
        let _ = (table, field, value);
        Err("blind indexes are not supported by this keyring".to_owned())
    }
    /// Computes the blind index tokens for a string field across every key in the keyring (#661).
    fn blind_index_all(
        &self,
        table: &str,
        field: &str,
        value: &str,
    ) -> Result<Vec<String>, String> {
        let _ = (table, field, value);
        Err("blind indexes are not supported by this keyring".to_owned())
    }
    /// Computes the blind index token for a typed field under the current key (#661).
    fn blind_index_value(
        &self,
        table: &str,
        field: &str,
        type_tag: &str,
        payload: &str,
    ) -> Result<String, String> {
        let _ = (table, field, type_tag, payload);
        Err("blind indexes are not supported by this keyring".to_owned())
    }
    /// Computes the blind index tokens for a typed field across every key in the keyring (#661).
    fn blind_index_value_all(
        &self,
        table: &str,
        field: &str,
        type_tag: &str,
        payload: &str,
    ) -> Result<Vec<String>, String> {
        let _ = (table, field, type_tag, payload);
        Err("blind indexes are not supported by this keyring".to_owned())
    }
}

/// Who a behavior's command runs as (D103): the subject and the
/// permissions the core's guards read.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Caller {
    /// The caller's subject.
    pub subject: String,
    /// The permissions the caller holds.
    pub permissions: Vec<String>,
    /// A service standing in for an end user (D37), which holds no
    /// permission.
    pub stands_in: bool,
    /// What the caller is (D156): `user`, `party`, `agent`, `extension` or
    /// `link` (#1360); `None` for a user.
    pub kind: Option<String>,
    /// The subject the caller acts for (D77, D156).
    pub acting_for: Option<String>,
    /// The kind of the subject it acts for; `None` for a user.
    pub acting_for_kind: Option<String>,
    /// The teams the caller belongs to, by their ids (#735), which whoever
    /// names the caller gives: [`Caller::of`] gives none.
    pub teams: Vec<String>,
    /// The Agent whose run the caller is (D158, D200).
    pub agent: Option<String>,
    /// How its authenticator verified it for the call (D200).
    pub assurance: Option<crate::auth::Assurance>,
    /// The channel kind the call came over (D157, #606): a reply's or an
    /// inbound message's, which Comments records as a message's via;
    /// `None` for a call over the API.
    pub channel: Option<String>,
    /// Whether the caller is a guest (#1360).
    pub guest: bool,
    /// The share links its request resolved (#1360), by their ids.
    pub links: Vec<String>,
}

impl Caller {
    /// The caller a route's principal is: its subject and the permissions
    /// it holds, each once, its kind and whom it acts for, each left out for
    /// a user, its run's Agent and its assurance (D200); no one, an empty
    /// subject, without one.
    pub fn of(principal: Option<&crate::auth::Principal>) -> Self {
        let Some(principal) = principal else {
            return Self::default();
        };
        let mut permissions: Vec<String> = Vec::new();
        for permission in &principal.permissions {
            if !permissions.contains(permission) {
                permissions.push(permission.clone());
            }
        }
        let named = |kind: crate::auth::PrincipalKind| {
            (kind != crate::auth::PrincipalKind::User).then(|| kind.as_str().to_owned())
        };
        Self {
            subject: principal.subject.clone(),
            permissions,
            stands_in: false,
            kind: named(principal.kind),
            acting_for: principal.acting_for.as_ref().map(|a| a.subject.clone()),
            acting_for_kind: principal
                .acting_for
                .as_ref()
                .and_then(|a| a.kind)
                .and_then(named),
            teams: Vec::new(),
            agent: principal.agent().map(str::to_owned),
            assurance: principal.assurance.clone(),
            channel: None,
            guest: principal.guest,
            links: principal.links.clone().unwrap_or_default(),
        }
    }

    /// Whether the caller is a share link with nobody signed in (#1360).
    pub fn is_link(&self) -> bool {
        self.kind.as_deref() == Some(crate::auth::PrincipalKind::Link.as_str())
    }

    /// A calling service standing in for an end user (D37), which holds no
    /// permission.
    pub fn standing_in(subject: impl Into<String>) -> Self {
        Self {
            subject: subject.into(),
            stands_in: true,
            ..Self::default()
        }
    }

    /// Whether the caller holds `permission`, itself or one it is nested
    /// under, as the behaviors' core asks it: a service standing in for an
    /// end user holds none.
    pub fn holds(&self, permission: &str) -> bool {
        !self.stands_in
            && self
                .permissions
                .iter()
                .any(|held| crate::auth::covers(held, permission))
    }

    /// The caller of a route: the principal when present, else a calling
    /// service standing in for an end user (D37), else no one.
    pub fn of_request(
        principal: Option<&crate::auth::Principal>,
        service_caller: Option<&crate::ServiceCaller>,
    ) -> Self {
        if principal.is_some() {
            return Self::of(principal);
        }
        if let Some(service) = service_caller {
            return Self::standing_in(service.deployable.clone());
        }
        Self::default()
    }
}

/// The columns a command through the core writes of its own row, each by
/// its unquoted name with the value its statement binds, `None` for NULL:
/// what the repository encoded of its input, its audit stamps among them,
/// which the core's write of the row binds in place of its own fields.
pub type CoreColumns = Vec<(String, Option<Bound>)>;

/// A create of a row of a table that composes behaviors, as the core takes
/// it (D103).
#[derive(Clone, Debug)]
pub struct CoreCreate<'a> {
    /// The table.
    pub table: &'a Table,
    /// The key the create names, in its wire form, when it names one.
    pub key: Option<String>,
    /// The fields the core reads, in their wire form, by unquoted column:
    /// every column the input names but an encrypted one, whose plaintext
    /// the core has no use for. What runs the command hands the core the
    /// ones the behaviors' layout names, the row's own and any owned field
    /// the input names, which the core refuses.
    pub fields: Values,
    /// The own columns as the insert binds them, by unquoted column.
    pub columns: CoreColumns,
    /// Who the command runs as.
    pub caller: Caller,
    /// Each use's create parameters, by use id (#729); none when the create
    /// gives none.
    pub params: Values,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// A concurrent-safe set-like delta on a `UUID[]` field (#814): deduplicated
/// base62 wire UUIDs to add and remove (disjoint: `remove` excludes anything
/// in `add`), plus an optional ceiling on resulting length when adding.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ListOp {
    /// Wire UUIDs (base62) to append if not already present, preserving order.
    pub add: Vec<String>,
    /// Wire UUIDs (base62) to remove if present (disjoint from `add`).
    pub remove: Vec<String>,
    /// Optional upper bound on resulting list length when adding new entries.
    pub max: Option<usize>,
}

/// An update of a row through the core (D103).
#[derive(Clone, Debug)]
pub struct CoreUpdate<'a> {
    /// The table.
    pub table: &'a Table,
    /// The row's key, in its wire form.
    pub key: String,
    /// The fields the update sets, in their wire form, by unquoted column,
    /// as a create's are.
    pub fields: Values,
    /// The own columns as the update binds them, by unquoted column, a
    /// `None` setting NULL, with `updated_by`.
    pub columns: CoreColumns,
    /// Concurrent-safe ID-list deltas by schema field name (#814), forwarded
    /// to the behaviors' core so guards and invariants see the post-delta list.
    pub list_ops: BTreeMap<String, ListOp>,
    /// The unquoted columns the core's update of the row sets to the
    /// database's clock: `updated_at`, which its insert's default stamped
    /// from that clock too.
    pub now: Vec<String>,
    /// The caller's preconditions.
    pub preconditions: Option<&'a Values>,
    /// Who the command runs as.
    pub caller: Caller,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// A delete of a row through the core (D103).
#[derive(Clone, Debug)]
pub struct CoreDelete<'a> {
    /// The table.
    pub table: &'a Table,
    /// The row's key, in its wire form.
    pub key: String,
    /// The stamps of a soft delete, by unquoted column, which the core
    /// writes in place of deleting the row; `None` for a table without
    /// `deletedAt`.
    pub soft_delete: Option<CoreColumns>,
    /// The caller's preconditions.
    pub preconditions: Option<&'a Values>,
    /// Who the command runs as.
    pub caller: Caller,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// A restore of a soft-deleted row through the core (#1360), with the rows
/// its behaviors bring back with it.
#[derive(Clone, Debug)]
pub struct CoreRestore<'a> {
    /// The table.
    pub table: &'a Table,
    /// The row's key, in its wire form.
    pub key: String,
    /// The fields the restore's patch sets, in their wire form, by unquoted
    /// column, as an update's are.
    pub fields: Values,
    /// The own columns as the restore binds them, by unquoted column, a
    /// `None` setting NULL.
    pub columns: CoreColumns,
    /// The unquoted columns of the delete's stamp cleared on every row that
    /// comes back beside `deleted_at`, which the behaviors' layout names:
    /// `deleted_by`.
    pub clear: Vec<String>,
    /// The stamps of an update, by unquoted column, that the row takes when
    /// the restore changes its own fields: `updated_by`.
    pub stamps: CoreColumns,
    /// The unquoted columns such a restore sets to the database's clock:
    /// `updated_at`.
    pub now: Vec<String>,
    /// The version the deleted row must be at, when the caller names one.
    pub expected_version: Option<i64>,
    /// The caller's preconditions.
    pub preconditions: Option<&'a Values>,
    /// Who the command runs as.
    pub caller: Caller,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// A field of a table as the behaviors' layout names it (D103): the name
/// the core gives it, its unquoted column, and whether the core holds it
/// as epoch milliseconds, a timestamp.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct CoreField<'a> {
    /// The field, as the core names it.
    pub field: &'a str,
    /// Its column, unquoted.
    pub column: &'a str,
    /// The core holds it as epoch milliseconds.
    pub epoch_millis: bool,
}

/// The fields of a command as the core reads them (D103), by the names
/// the layout gives them: each of `layout`'s fields, the table's own and
/// its behaviors' owned ones, that `fields` holds by its column, a
/// timestamp as epoch milliseconds and any other value as it is, as the
/// TypeScript repositories hand the core an input's.
pub fn core_own<'a>(
    table: &Table,
    fields: &Values,
    layout: impl IntoIterator<Item = CoreField<'a>>,
) -> Result<Values, Error> {
    let mut own = Values::new();
    for field in layout {
        let Some(value) = fields.get(field.column) else {
            continue;
        };
        let value = match value {
            Value::String(text) if field.epoch_millis => {
                Value::from(epoch_millis(text).ok_or_else(|| {
                    invalid(format!(
                        "{}.{}: {text:?} is no RFC 3339 timestamp",
                        table.name, field.field
                    ))
                })?)
            }
            other => other.clone(),
        };
        own.insert(field.field.to_owned(), value);
    }
    Ok(own)
}

/// An operation of one of a table's behaviors on a row, through the core
/// (D103): a Workflow's `transition`, a Timers' `set`.
#[derive(Clone, Debug)]
pub struct CoreOperation<'a> {
    /// The table.
    pub table: &'a Table,
    /// The row's key, in its wire form.
    pub key: String,
    /// The member the use's operations sit under: its field, or the
    /// behavior's own for a use the table implements (`timers`).
    pub member: &'a str,
    /// The operation, as the behavior declares it.
    pub operation: &'a str,
    /// The operation's parameters, in their wire form.
    pub params: Value,
    /// The stamps the operation's write of the row binds, by unquoted
    /// column: `updated_by` when the repositories act as a user.
    pub columns: CoreColumns,
    /// The stamps of a row of the table the operation makes (#1360), by
    /// unquoted column: those of `columns`, and `created_by`.
    pub created_columns: CoreColumns,
    /// Takes the keys, in their wire form, of the rows of the table the
    /// operation made.
    pub created: CreatedKeys,
    /// The unquoted columns the operation's write of the row sets to the
    /// database's clock: `updated_at`.
    pub now: Vec<String>,
    /// The caller's preconditions.
    pub preconditions: Option<&'a Values>,
    /// Who the command runs as.
    pub caller: Caller,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// Takes the keys, in their wire form, of the rows an operation made beside
/// its own (Tree's copy, #1360), once they are applied.
pub type CreatedKeys = Arc<Mutex<Vec<String>>>;

impl CoreOperation<'_> {
    /// Of `created`, [`Self::created_columns`] as a dialect's `core_columns`
    /// gives them, the stamps of the operation's own row: those of
    /// [`Self::columns`].
    pub fn own_columns(&self, created: &Values) -> Values {
        let mine = |column: &str| self.columns.iter().any(|(name, _)| name == column);
        created
            .iter()
            .filter(|(column, _)| mine(column))
            .map(|(column, value)| (column.clone(), value.clone()))
            .collect()
    }
}

/// An operation of one of a table's behaviors on the table as a whole
/// (D104), a command without a row, through the core: a Pool's `pick`. It
/// takes no preconditions, which are a row's.
#[derive(Clone, Debug)]
pub struct CoreTableOperation<'a> {
    /// The table.
    pub table: &'a Table,
    /// The member the use's operations sit under.
    pub member: &'a str,
    /// The operation, as the behavior declares it.
    pub operation: &'a str,
    /// The operation's parameters, in their wire form.
    pub params: Value,
    /// Who the command runs as.
    pub caller: Caller,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// A read of a row through the core as the caller (the core's read, #713):
/// the fields of the use under `member` that each reader reads its own of
/// (Comments' `unread`).
#[derive(Clone, Debug)]
pub struct CoreRead<'a> {
    /// The table.
    pub table: &'a Table,
    /// The row's key, in its wire form.
    pub key: String,
    /// The member the use's operations sit under.
    pub member: &'a str,
    /// Who the read runs as.
    pub caller: Caller,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// A worker's claim of a deadline message: its queue message id and claim
/// token, spent in the same transaction unit that applies the deadline's
/// change set (D103, #622).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DeadlineClaim {
    /// The claimed message's id.
    pub id: String,
    /// The claim's token.
    pub token: String,
}

/// A due deadline of a row, run through the behaviors' core (D103, #622).
#[derive(Clone, Debug)]
pub struct CoreDeadline<'a> {
    /// The table.
    pub table: &'a Table,
    /// The row's key, in its wire form.
    pub key: String,
    /// The id of the use that armed the deadline.
    pub use_id: String,
    /// The deadline's name.
    pub name: String,
    /// When the deadline was armed to fall due, in epoch milliseconds.
    pub at: i64,
    /// The deadline's payload, or `Value::Null` when none.
    pub payload: Value,
    /// Who the deadline runs as.
    pub caller: Caller,
    /// The worker's claim of the deadline queue message, if claimed.
    pub claim: Option<DeadlineClaim>,
    /// The repository session (active tenant, system bypass, access caller).
    pub session: &'a Session<'a>,
}

/// What running a due deadline came to (D103, #622).
#[derive(Clone, Debug, PartialEq)]
pub enum DeadlineRun {
    /// The deadline ran, its change set applied with its arming spent.
    Ran,
    /// Nothing ran: the claim's message was gone before the unit could spend
    /// it, or the deadline was armed or cleared since the claim.
    ClaimLost,
    /// Nothing ran: the row or the use is gone, and the arming was spent.
    Gone(Refusal),
    /// Nothing ran: a guard vetoed the fire, and the claimed message was
    /// released to retry later.
    Vetoed(Refusal),
}

impl DeadlineRun {
    /// Whether the deadline ran.
    pub fn ran(&self) -> bool {
        matches!(self, DeadlineRun::Ran)
    }

    /// Why nothing ran: `claim lost`, `gone`, or `vetoed`; empty when it ran.
    pub fn why(&self) -> &'static str {
        match self {
            DeadlineRun::Ran => "",
            DeadlineRun::ClaimLost => "claim lost",
            DeadlineRun::Gone(_) => "gone",
            DeadlineRun::Vetoed(_) => "vetoed",
        }
    }
}

/// The refusal of a deadline run by a dialect's `Rules` that run none (#622).
#[allow(dead_code)]
pub(crate) fn no_deadlines(deadline: &CoreDeadline<'_>) -> Error {
    Error::Definition(format!(
        "{}.{} has a deadline {}, and the repositories' rules run none: regenerate the types crate, whose rules do (#622)",
        deadline.table.name, deadline.use_id, deadline.name
    ))
}

/// The refusal of a restore by a dialect's `Rules` that run none: a binding
/// written before they could (#1360).
#[allow(dead_code)]
pub(crate) fn no_restores(restore: &CoreRestore<'_>) -> Error {
    Error::Definition(format!(
        "{} composes behaviors, and the repositories' rules restore no row through the core: regenerate the types crate, whose rules do (#1360)",
        restore.table.name
    ))
}

/// The refusal of a read through the core by a dialect's `Rules` that run
/// none: a binding written before they could (#713).
#[allow(dead_code)]
pub(crate) fn no_reads(read: &CoreRead<'_>) -> Error {
    Error::Definition(format!(
        "{}.{} has a view, and the repositories' rules read none through the core: regenerate the types crate, whose rules do (#713)",
        read.table.name, read.member
    ))
}

/// The refusal of an operation of a table as a whole by a dialect's
/// `Rules` that run none: a binding written before they could (D104).
#[allow(dead_code)]
pub(crate) fn no_table_operations(operation: &CoreTableOperation<'_>) -> Error {
    Error::Definition(format!(
        "{}.{}.{} is an operation of the table as a whole (D104), and the repositories' rules run none: regenerate the types crate, whose rules run them",
        operation.table.name, operation.member, operation.operation
    ))
}

/// A value a statement binds, and what its column holds: what a
/// repository hands its dialect's client, and the core its own columns.
#[derive(Clone, Debug, PartialEq)]
pub struct Bound {
    /// The value in its wire form.
    pub value: Value,
    /// What the column holds.
    pub marks: Marks,
}

/// What a column holds, as a value bound to it is written.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
#[allow(missing_docs)]
pub struct Marks {
    pub json: bool,
    pub list: bool,
    pub uuid: bool,
    pub timestamp: bool,
    pub interval: bool,
    pub boolean: bool,
    pub numeric: bool,
    pub binary: bool,
}

impl Marks {
    /// A text parameter, bound as it is: a pattern.
    pub const TEXT: Marks = Marks {
        json: false,
        list: false,
        uuid: false,
        timestamp: false,
        interval: false,
        boolean: false,
        numeric: false,
        binary: false,
    };

    /// A timestamp.
    pub const TIMESTAMP: Marks = Marks {
        timestamp: true,
        ..Marks::TEXT
    };

    fn of(column: &Column) -> Self {
        Marks {
            json: column.json,
            list: column.list,
            uuid: column.uuid,
            timestamp: column.timestamp,
            interval: column.interval,
            boolean: column.boolean,
            numeric: column.numeric,
            binary: column.binary,
        }
    }
}

/// Who a repository acts as, the keys of its encrypted fields, and the
/// clock it stamps with: what a database's repositories share.
#[derive(Clone, Default)]
pub struct Session<'a> {
    /// The acting user's id, in either form of a UUID, or none (D87).
    pub user: Option<String>,
    /// The keys of the database's `Encrypted<T>` fields (D85).
    pub keys: Option<&'a dyn FieldKeys>,
    /// Who a behavior's command runs as, the acting user holding no
    /// permissions unless set (D103).
    pub caller: Option<Caller>,
    /// The time a write stamps, the system's unless set: a test's clock.
    pub now: Option<SystemTime>,
    /// What is told each statement's text as it runs: a test that holds
    /// the repositories to the Go ORM's statements, or a log.
    pub trace: Option<&'a (dyn Fn(&str) + Sync)>,
    /// Whom the reads and writes keep to (D156): the caller of the
    /// operation the repositories serve, the anonymous one for a route
    /// with no principal. `None` reads every row, as a job and the system
    /// do; a behavior's read across a table as its command's caller (Pool's
    /// pick, #1260) then keeps to `caller`, or else `user`.
    pub access: Option<AccessCaller>,
    /// The active tenant for `@tenantScoped` tables (#923).
    pub tenant: Option<crate::tenancy::TenantContext>,
    /// Opt-in bypass for platform system operations (`as_system`) on Postgres
    /// (`app.tenant_bypass = 'on'`) and non-insert ORM reads/updates/deletes
    /// without a tenant (#923). Inserts and upserts on `@tenantScoped` tables
    /// still always require `tenant`.
    pub system_bypass: bool,
}

/// The caller of an operation as the reads hold it (D156): its subject,
/// its kind and whom it acts for, and the grants it calls through, or no
/// subject for an operation with no principal, which sees the rows
/// everyone may. The TypeScript runtime's `AccessCaller`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct AccessCaller {
    /// The caller's subject; none for an anonymous caller.
    pub subject: Option<String>,
    /// What the caller is.
    pub kind: PrincipalKind,
    /// Whom the caller acts for.
    pub acting_for: Option<ActingFor>,
    /// The grants the caller calls through: a caller with grants reaches,
    /// of a table, only the rows one of them reaches.
    pub grants: Option<Vec<GrantReach>>,
    /// The teams the caller belongs to, by their ids (#735): an audience
    /// that names one admits it.
    pub teams: Option<Vec<String>>,
    /// Whether the caller is a guest (#1360): no member, so what is
    /// everyone's is not its.
    pub guest: bool,
    /// The share links its request resolved (#1360), by their ids: an
    /// audience that names one admits it.
    pub links: Option<Vec<String>>,
}

impl AccessCaller {
    /// The anonymous caller: an operation with no principal.
    pub fn anonymous() -> Self {
        Self::default()
    }

    /// The access caller of a route's principal, or the anonymous one for
    /// none.
    pub fn of(principal: Option<&Principal>) -> Self {
        let Some(principal) = principal else {
            return Self::anonymous();
        };
        Self {
            subject: Some(principal.subject.clone()),
            kind: principal.kind,
            acting_for: principal.acting_for.clone(),
            grants: principal.grants.clone(),
            teams: principal.teams.clone(),
            guest: principal.guest,
            links: principal.links.clone(),
        }
    }

    /// Whether the caller is a share link with nobody signed in (#1360).
    /// It reads only tables with `links`, and writes no row.
    pub fn is_link(&self) -> bool {
        self.kind == PrincipalKind::Link
    }

    /// Whether the caller is a member (#1360): somebody signed in, no guest
    /// and no link, whatever its subject is. On a table whose definition
    /// says `members`, such a caller has
    /// [`crate::share::MEMBERS_PRINCIPAL`] among its ids.
    pub fn has_members(&self) -> bool {
        !self.guest
            && !self.is_link()
            && self.subject.as_deref().is_some_and(|subject| {
                !subject.is_empty() && !crate::share::is_members_principal(subject)
            })
    }

    /// The ids the caller has as itself (D156): its subject, for an agent
    /// run whom it acts for, and the teams it belongs to (#735), each a
    /// UUID, hyphenated; a subject that is no UUID is none. A share link
    /// with nobody signed in is nobody's own (#1360): everyone who holds it
    /// is one caller. [`crate::share::MEMBERS_PRINCIPAL`] is never one,
    /// wherever a principal came from.
    pub fn own_ids(&self) -> Vec<String> {
        if self.is_link() {
            return Vec::new();
        }
        let acting_for = match self.kind {
            PrincipalKind::Agent => self.acting_for.as_ref().map(|a| a.subject.as_str()),
            _ => None,
        };
        uuids(
            [self.subject.as_deref(), acting_for]
                .into_iter()
                .flatten()
                .chain(self.teams.iter().flatten().map(String::as_str)),
        )
        .collect()
    }

    /// The ids an audience admits the caller by (D156): its own
    /// ([`AccessCaller::own_ids`]) and the share links its request resolved
    /// (#1360), each once. A guest's agent run has no link: it is no request
    /// of whoever holds one.
    pub fn audience_ids(&self) -> Vec<String> {
        let mut ids = self.own_ids();
        if self.kind == PrincipalKind::Agent && self.guest {
            return ids;
        }
        for link in uuids(self.links.iter().flatten().map(String::as_str)) {
            if !ids.contains(&link) {
                ids.push(link);
            }
        }
        ids
    }
}

/// Each of `ids` that is a UUID, hyphenated, but the reserved id of every
/// member.
fn uuids<'i>(ids: impl Iterator<Item = &'i str> + 'i) -> impl Iterator<Item = String> + 'i {
    ids.filter_map(parse_uuid)
        .map(|uuid| uuid.hyphenated().to_string())
        .filter(|id| id != crate::share::MEMBERS_PRINCIPAL)
}

/// The conditions that keep a read, or with `write` a write, of an
/// `@audience` table to what `caller` may see (D156), each value appended
/// to `args`: the reusable audience predicate a read of rows across tables
/// (a search, a calendar's feed, references, notifications) applies as a
/// repository does, written as the TypeScript runtime's
/// `audienceConditions` writes it. The rows whose effective audience is
/// everyone or holds the caller's id, or for an agent run its own or the
/// id of whom it acts for, and whose agent access lets an agent run read
/// them, or with `write` write them. On a table with levels (#1324) `write`
/// may be one, and the audience compared is that level's beside the read's:
/// `false` asks the first, and `true` the last. A caller with no id, an anonymous one or one
/// whose subject is no UUID, sees the rows everyone may. A projection's
/// probe holds the view to its source's rows that do.
///
/// Whom an audience of everyone admits is the table's to say (#1360). On a
/// table with public rows or share links (`members`), everyone is
/// [`crate::share::MEMBERS_PRINCIPAL`] among the ids of a caller who is a
/// member ([`AccessCaller::has_members`]), and a null list is a public row
/// where the read is asked of a table with `public`; anywhere else it is a
/// row whose adoption is in progress, which members alone keep. On any other
/// table a null list is everyone but a guest and a share link. A share link
/// with nobody signed in has no row of a table without `links`. A caller no
/// part admits is held to `FALSE`, never to no condition.
/// On Postgres an audience is a `UUID[]` compared by array overlap; on
/// SQLite it is a JSON array of the ids' hyphenated text, which a trigger
/// keeps and `json_each` reads (D182, #611), sqlutil's
/// `SQLiteAudienceContains`.
pub fn audience_conditions(
    definition: &Definition,
    audience: &Audience,
    caller: &AccessCaller,
    args: &mut Vec<Bound>,
    write: impl Into<AudienceNeed>,
) -> Result<Vec<String>, Error> {
    let need = write.into();
    // A level after read asks read too, which whoever holds it has: a row
    // whose level a migration has yet to resolve holds a null there, and
    // stays with those who see it.
    let mut lists = vec![&audience.effective];
    if let Some(level) = audience.needed_level(need) {
        if level.effective != audience.effective {
            lists.push(&level.effective);
        }
    }
    if caller.is_link() && !audience.links {
        return Ok(vec![definition.clauses.never.clone()]);
    }
    let members = caller.has_members();
    let mut ids = caller.audience_ids();
    if audience.members && members {
        ids.push(crate::share::MEMBERS_PRINCIPAL.to_owned());
    }
    // Whether a null list admits the caller, of the read's list, the first,
    // or of a later level's.
    let open = |read: bool| {
        if !audience.members {
            return !caller.guest && !caller.is_link();
        }
        members || (read && audience.public)
    };
    let never = &definition.clauses.never;
    let mut parts = Vec::new();
    if ids.is_empty() {
        parts.extend(lists.iter().enumerate().map(|(at, list)| {
            if open(at == 0) {
                format!("{list} IS NULL")
            } else {
                never.clone()
            }
        }));
    } else {
        let mut placeholders = Vec::with_capacity(ids.len());
        for id in ids {
            args.push(Bound {
                value: Value::String(id),
                marks: Marks {
                    uuid: true,
                    ..Marks::TEXT
                },
            });
            placeholders.push(plan::fill(&definition.clauses.placeholder, &[&args.len()])?);
        }
        let ids = placeholders.join(", ");
        parts.extend(lists.iter().enumerate().map(|(at, list)| {
            let held = match definition.dialect {
                Dialect::Postgres => format!("{list} && ARRAY[{ids}]::uuid[]"),
                Dialect::Sqlite => format!(
                    "EXISTS (SELECT 1 FROM json_each({list}) WHERE json_each.value IN ({ids}))"
                ),
            };
            if open(at == 0) {
                format!("({list} IS NULL OR {held})")
            } else {
                held
            }
        }));
    }
    if caller.kind == PrincipalKind::Agent {
        parts.push(if need.reads() {
            format!("{} <> 'none'", audience.agents)
        } else {
            format!("{} = 'followRole'", audience.agents)
        });
    }
    let text = parts.join(" AND ");
    Ok(vec![match &audience.probe {
        Some(probe) => plan::fill(probe, &[&format!(" WHERE {text}")])?,
        None => text,
    }])
}

impl fmt::Debug for Session<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Session")
            .field("user", &self.user)
            .field("keys", &self.keys.is_some())
            .field("caller", &self.caller)
            .field("access", &self.access)
            .field("tenant", &self.tenant)
            .field("system_bypass", &self.system_bypass)
            .finish()
    }
}

impl Session<'_> {
    /// Attaches `tenant` to this session for `@tenantScoped` queries and
    /// Postgres `SET LOCAL app.tenant_id` (#923).
    pub fn with_tenant(mut self, tenant: crate::tenancy::TenantContext) -> Self {
        self.tenant = Some(tenant);
        self
    }

    /// Marks this session as a platform system-bypass session
    /// (`app.tenant_bypass = 'on'`) for cross-tenant non-insert operations.
    pub fn with_system_bypass(mut self, bypass: bool) -> Self {
        self.system_bypass = bypass;
        self
    }

    fn traced(&self, sql: &str) {
        if let Some(trace) = self.trace {
            trace(sql);
        }
    }

    fn now(&self) -> String {
        rfc3339_millis(self.now.unwrap_or_else(SystemTime::now))
    }

    fn caller(&self) -> Caller {
        self.caller.clone().unwrap_or_else(|| Caller {
            subject: self.user.clone().unwrap_or_default(),
            ..Caller::default()
        })
    }

    /// Whom a command's read across `table` keeps to (#1260, the members
    /// Pool's pick chooses among): the caller the repositories were opened
    /// for, and with none the one the command runs as, its behavior caller
    /// or else the acting user, held as a principal of its subject, its
    /// kind, whom it acts for and its teams is. It is a guest when it says
    /// so, by itself, by its kind or by whom it acts for (#1360). Nothing
    /// says it is a member, so it reads a table with public rows or share
    /// links, whose everyone is the members, as a guest does. `None`, every
    /// row, for a caller with no subject, no kind and no one it acts for, as
    /// a job's is, and for the system actor when no caller is named. A
    /// caller that names a behavior worker has the worker's name for a
    /// subject, so its reads keep to what everyone may see.
    fn ranges(&self, definition: &Definition, table: &Table) -> Option<AccessCaller> {
        if self.access.is_some() {
            return self.access.clone();
        }
        let caller = self.caller();
        if caller.subject.is_empty() && caller.kind.is_none() && caller.acting_for.is_none() {
            return None;
        }
        if self.caller.is_none() && caller.subject == definition.system_actor_id() {
            return None;
        }
        let guest = |kind: &Option<String>| kind.as_deref() == Some("guest");
        let kind = caller
            .kind
            .clone()
            .and_then(|kind| serde_json::from_value(Value::String(kind)).ok())
            .unwrap_or_default();
        Some(AccessCaller {
            guest: caller.guest
                || guest(&caller.kind)
                || guest(&caller.acting_for_kind)
                || table.audience.as_ref().is_some_and(|a| a.members),
            // A share link alone is admitted by its own id.
            links: (kind == PrincipalKind::Link).then(|| vec![caller.subject.clone()]),
            kind,
            acting_for: caller.acting_for.map(|subject| ActingFor {
                kind: None,
                subject,
            }),
            grants: None,
            teams: (!caller.teams.is_empty()).then_some(caller.teams),
            subject: Some(caller.subject),
        })
    }
}

/// The acting user as an audit column of a row holds it (`updatedBy`): the
/// hyphenated UUID of `subject`, in either form of one, on Postgres and on
/// SQLite alike; none for a subject that is no UUID, which no such column
/// holds, as the repositories' writes stamp none for one. A generated
/// server's behavior operations stamp it on the row they write as the
/// repositories' operation does (D103).
pub fn audit_user(subject: &str) -> Option<String> {
    crate::uuid62::parse_uuid(subject).map(|uuid| uuid.hyphenated().to_string())
}

/// A time in RFC 3339, in UTC, to the millisecond: the form a SQLite
/// column's default writes, so the times a repository stamps order with
/// the ones the database stamped.
pub fn rfc3339_millis(time: SystemTime) -> String {
    civil::format_rfc3339(civil::unix_millis(time).into(), civil::Precision::Millis)
}

/// A timestamp's RFC 3339 text as epoch milliseconds, the form the
/// behaviors' core holds one in (D103), a fraction past the millisecond
/// truncated; none for text that is no timestamp.
pub fn epoch_millis(text: &str) -> Option<i64> {
    civil::column_millis(text)
}

/// `value` as the JSON object a repository reads: a create's input, an
/// update or a filter.
pub fn values<T: Serialize + ?Sized>(value: &T) -> Result<Values, Error> {
    match serde_json::to_value(value) {
        Ok(Value::Object(members)) => Ok(members),
        Ok(other) => Err(invalid(format!("{other} is no object"))),
        Err(err) => Err(invalid(err.to_string())),
    }
}

/// A row as its Rust type.
pub fn row<T: DeserializeOwned>(row: Values) -> Result<T, Error> {
    serde_json::from_value(Value::Object(row))
        .map_err(|err| Error::Definition(format!("a row the database holds: {err}")))
}

/// A value in its wire form, as a key or a version a repository takes.
pub fn wire<T: Serialize + ?Sized>(value: &T) -> Result<Value, Error> {
    serde_json::to_value(value).map_err(|err| invalid(err.to_string()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    // D200: an agent run reaches the core as its kind, whom it acts for,
    // its Agent from its agent claim, and its authenticator's assurance; a
    // user's kind and an agent claim on a user are left out.
    #[test]
    fn a_caller_carries_its_kind_whom_it_acts_for_its_agent_and_its_assurance() {
        let mut run = Principal::new("run-7", ["changes.approve", "changes.approve"])
            .of_kind(crate::auth::PrincipalKind::Agent)
            .acting_for(ActingFor::user("ann"))
            .with_assurance(crate::auth::Assurance {
                signed_in_at: Some(1_000),
                user_verified: true,
            });
        run.claims
            .insert("agent".to_owned(), Value::from("reviewer"));
        let caller = Caller::of(Some(&run));
        assert_eq!(caller.permissions, ["changes.approve"]);
        assert_eq!(caller.kind.as_deref(), Some("agent"));
        assert_eq!(caller.acting_for.as_deref(), Some("ann"));
        assert_eq!(caller.acting_for_kind, None);
        assert_eq!(caller.agent.as_deref(), Some("reviewer"));
        assert_eq!(
            caller.assurance,
            Some(crate::auth::Assurance {
                signed_in_at: Some(1_000),
                user_verified: true
            })
        );
        let mut user = Principal::new("kim", Vec::<String>::new());
        user.claims.insert("agent".to_owned(), Value::from("x"));
        let caller = Caller::of(Some(&user));
        assert_eq!(
            (caller.kind, caller.agent, caller.acting_for),
            (None, None, None)
        );
    }

    #[test]
    fn an_audience_admits_a_caller_by_its_id_and_an_agent_run_by_whom_it_acts_for() {
        let user = "11111111-1111-4111-8111-111111111111";
        let owner = "22222222-2222-4222-8222-222222222222";
        let principal = Principal::new(user, Vec::<String>::new());
        assert_eq!(AccessCaller::of(Some(&principal)).audience_ids(), [user]);
        // A subject that is no UUID, and no caller, admit by none.
        let service = Principal::new("service:billing", Vec::<String>::new());
        assert!(AccessCaller::of(Some(&service)).audience_ids().is_empty());
        assert!(AccessCaller::of(None).audience_ids().is_empty());
        // An agent run by its own id and whom it acts for; any other kind
        // by its own alone.
        let run = principal
            .clone()
            .of_kind(PrincipalKind::Agent)
            .acting_for(ActingFor::user(owner));
        assert_eq!(AccessCaller::of(Some(&run)).audience_ids(), [user, owner]);
        let party = principal
            .of_kind(PrincipalKind::Party)
            .acting_for(ActingFor::user(owner));
        assert_eq!(AccessCaller::of(Some(&party)).audience_ids(), [user]);
    }

    #[test]
    fn an_audience_admits_a_caller_by_the_teams_it_belongs_to() {
        let user = "11111111-1111-4111-8111-111111111111";
        let team = "33333333-3333-4333-8333-333333333333";
        let outer = "44444444-4444-4444-8444-444444444444";
        let mut principal = Principal::new(user, Vec::<String>::new());
        principal.teams = Some(vec![team.to_owned(), outer.to_owned()]);
        assert_eq!(
            AccessCaller::of(Some(&principal)).audience_ids(),
            [user, team, outer]
        );
    }

    /// A definition of `dialect` with no table, its placeholders `mark` and
    /// their number.
    fn definition(dialect: &str, mark: &str) -> Definition {
        let json = r#"{
          "dialect": "@dialect",
          "clauses": {
            "eq": "%s = @%d", "ne": "%s IS DISTINCT FROM @%d", "gt": "%s > @%d", "gte": "%s >= @%d",
            "lt": "%s < @%d", "lte": "%s <= @%d", "ilike": "%s LIKE @%d", "in": "%s IN (%s)",
            "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
            "search": "%s LIKE @%d", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
            "set": "%s = @%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "@%d",
            "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
            "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
            "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
          },
          "defaultLimit": 100,
          "tables": []
        }"#;
        let json = json.replace("@dialect", dialect).replace('@', mark);
        Definition::parse(&json).expect("the definition")
    }

    /// A read across a table as its command's caller (#1260) keeps to the
    /// caller the session carries, and with none to the one the command runs
    /// as, by the conditions a principal of that identity reads by; every
    /// row for a job's caller and for the system actor no caller is named
    /// over. An ordinary read keeps to the session's caller alone.
    #[test]
    fn a_read_across_a_table_keeps_to_the_session_and_with_none_to_its_behavior_caller() {
        let user = "11111111-1111-4111-8111-111111111111";
        let owner = "22222222-2222-4222-8222-222222222222";
        let team = "33333333-3333-4333-8333-333333333333";
        let table = |name: &str, members: bool| -> Table {
            serde_json::from_value(serde_json::json!({
                "name": name, "table": "doc", "key": "id",
                "columns": [{"name": "id", "column": "id", "field": "id", "qualified": "doc.id", "key": true, "required": true}],
                "statements": {},
                "audience": {"effective": "doc.effective_audience", "agents": "doc.effective_agents", "members": members},
            }))
            .expect("the table")
        };
        let mut closed = definition("postgres", "$");
        closed.tables.push(table("Doc", false));
        let mut open = definition("postgres", "$");
        open.tables.push(table("Doc", true));
        let mut beside = definition("postgres", "$");
        beside.tables = vec![table("Doc", false), table("Open", true)];
        let named = |subject: &str, kind: Option<&str>| Caller {
            subject: subject.to_owned(),
            kind: kind.map(str::to_owned),
            ..Caller::default()
        };
        let person = |id: &str| Principal::new(id, Vec::<String>::new());
        let as_principal = |definition: &Definition, principal: &Principal| {
            let session = Session {
                access: Some(AccessCaller::of(Some(principal))),
                ..Session::default()
            };
            access_read_filter(definition, &session, "Doc", 2).expect("the read filter")
        };
        let ranged = |definition: &Definition, session: &Session<'_>| {
            access_rows_filter(definition, session, "Doc", 2).expect("the rows filter")
        };
        let every = (Vec::new(), Vec::new());

        let mut in_team = person(user);
        in_team.teams = Some(vec![team.to_owned()]);
        for (caller, principal) in [
            (named(user, None), person(user)),
            (named(user, Some("user")), person(user)),
            (
                Caller {
                    teams: vec![team.to_owned()],
                    ..named(user, None)
                },
                in_team,
            ),
            (
                Caller {
                    acting_for: Some(owner.to_owned()),
                    ..named(user, Some("agent"))
                },
                person(user)
                    .of_kind(PrincipalKind::Agent)
                    .acting_for(ActingFor::user(owner)),
            ),
            (
                named(user, Some("party")),
                person(user).of_kind(PrincipalKind::Party),
            ),
            // The system actor's id, named.
            (
                named(closed.system_actor_id(), None),
                person(closed.system_actor_id()),
            ),
        ] {
            let what = format!("{caller:?}");
            let session = Session {
                caller: Some(caller),
                user: Some(closed.system_actor_id().to_owned()),
                ..Session::default()
            };
            let (conditions, values) = ranged(&closed, &session);
            assert_eq!(
                (conditions.clone(), values),
                as_principal(&closed, &principal),
                "{what}"
            );
            assert!(!conditions.is_empty(), "{what}");
            // No read but the one across the table goes by it.
            assert_eq!(
                access_read_filter(&closed, &session, "Doc", 2).expect("the read filter"),
                every,
                "{what}"
            );
            // The session's own caller comes first.
            let session = Session {
                access: Some(AccessCaller::of(Some(&person(owner)))),
                ..session
            };
            assert_eq!(
                ranged(&closed, &session),
                as_principal(&closed, &person(owner)),
                "{what}"
            );
        }

        // A user alone is whom the command runs as, and the system actor,
        // no one and a caller that names no one are not.
        let acting = |user: Option<&str>, caller: Option<Caller>| Session {
            user: user.map(str::to_owned),
            caller,
            ..Session::default()
        };
        assert_eq!(
            ranged(&closed, &acting(Some(user), None)),
            as_principal(&closed, &person(user))
        );
        let job = Caller {
            permissions: vec!["jobs.run".to_owned()],
            teams: vec![team.to_owned()],
            ..Caller::default()
        };
        for session in [
            acting(None, None),
            acting(Some(closed.system_actor_id()), None),
            acting(None, Some(job)),
        ] {
            assert_eq!(ranged(&closed, &session), every);
        }

        // Nothing says a behavior caller is a member, so where everyone is
        // the members it reads as a guest does.
        let mut guest = person(user);
        guest.guest = true;
        let session = acting(None, Some(named(user, None)));
        assert_eq!(ranged(&open, &session), as_principal(&open, &guest));
        assert_ne!(ranged(&open, &session), as_principal(&open, &person(user)));
        // A table beside it is everyone's, in a database that marks its
        // guests too, whom a caller says it is one of.
        beside.people = Some(
            serde_json::from_value(
                serde_json::json!({"type": "Person", "guest": "guest", "credential": "Credential"}),
            )
            .expect("the people"),
        );
        assert_ne!(
            as_principal(&beside, &guest),
            as_principal(&beside, &person(user))
        );
        for session in [
            session,
            acting(Some(user), None),
            acting(None, Some(named(user, Some("user")))),
        ] {
            assert_eq!(
                ranged(&beside, &session),
                as_principal(&beside, &person(user))
            );
        }
        assert_eq!(
            ranged(
                &beside,
                &acting(None, Some(named("desk-api/RunnerPool", None)))
            ),
            as_principal(&beside, &person("desk-api/RunnerPool"))
        );
        for caller in [
            named(user, Some("guest")),
            Caller {
                guest: true,
                ..named(user, None)
            },
        ] {
            assert_eq!(
                ranged(&beside, &acting(None, Some(caller))),
                as_principal(&beside, &guest)
            );
        }
        let mut run = person(user)
            .of_kind(PrincipalKind::Agent)
            .acting_for(ActingFor::user(owner));
        run.guest = true;
        let caller = Caller {
            acting_for: Some(owner.to_owned()),
            acting_for_kind: Some("guest".to_owned()),
            ..named(user, Some("agent"))
        };
        assert_eq!(
            ranged(&beside, &acting(None, Some(caller))),
            as_principal(&beside, &run)
        );
    }

    fn levels_audience(levels: &[&str]) -> Audience {
        let levels: Vec<Value> = levels
            .iter()
            .map(|level| match *level {
                "read" => serde_json::json!({"level": level, "effective": "doc.effective_audience"}),
                _ => serde_json::json!({"level": level, "effective": format!("doc.effective_{level}")}),
            })
            .collect();
        serde_json::from_value(serde_json::json!({
            "effective": "doc.effective_audience",
            "agents": "doc.effective_agents",
            "levels": levels,
        }))
        .expect("the audience")
    }

    #[test]
    fn an_audience_with_levels_asks_the_levels_list_beside_the_reads() {
        let user = "11111111-1111-4111-8111-111111111111";
        let owner = "22222222-2222-4222-8222-222222222222";
        let postgres = definition("postgres", "$");
        let sqlite = definition("sqlite", "?");
        let audience = levels_audience(&["read", "comment", "edit"]);
        let caller = AccessCaller::of(Some(&Principal::new(user, Vec::<String>::new())));
        let conditions = |definition: &Definition,
                          audience: &Audience,
                          caller: &AccessCaller,
                          need: AudienceNeed| {
            // Placeholders are numbered after what the statement binds.
            let mut args = vec![Bound {
                value: Value::from("before"),
                marks: Marks::TEXT,
            }];
            let sql = audience_conditions(definition, audience, caller, &mut args, need)
                .expect("the conditions");
            let ids: Vec<Value> = args.into_iter().skip(1).map(|bound| bound.value).collect();
            (sql.join(" AND "), ids)
        };
        let read =
            "(doc.effective_audience IS NULL OR doc.effective_audience && ARRAY[$2]::uuid[])";
        let list = |level: &str| {
            format!("(doc.effective_{level} IS NULL OR doc.effective_{level} && ARRAY[$2]::uuid[])")
        };
        // Read is the read's list alone, whichever way it is asked.
        for need in [AudienceNeed::Read, AudienceLevel::Read.into(), false.into()] {
            assert_eq!(
                conditions(&postgres, &audience, &caller, need),
                (read.to_owned(), vec![Value::from(user)])
            );
        }
        // A later level is both, over one placeholder an id; a write is the
        // last level.
        for (need, level) in [
            (AudienceLevel::Comment.into(), "comment"),
            (AudienceLevel::Edit.into(), "edit"),
            (AudienceNeed::Write, "edit"),
        ] {
            assert_eq!(
                conditions(&postgres, &audience, &caller, need),
                (
                    format!("{read} AND {}", list(level)),
                    vec![Value::from(user)]
                )
            );
        }
        // A level the table does not list is the next one it does.
        let pair = levels_audience(&["read", "edit"]);
        assert_eq!(
            conditions(&postgres, &pair, &caller, AudienceLevel::Comment.into()).0,
            format!("{read} AND {}", list("edit"))
        );
        let on_sqlite = |list: &str| {
            format!("(doc.{list} IS NULL OR EXISTS (SELECT 1 FROM json_each(doc.{list}) WHERE json_each.value IN (?2)))")
        };
        assert_eq!(
            conditions(&sqlite, &audience, &caller, AudienceNeed::Write).0,
            format!(
                "{} AND {}",
                on_sqlite("effective_audience"),
                on_sqlite("effective_edit")
            )
        );
        // A caller with no id holds what everyone does.
        assert_eq!(
            conditions(
                &postgres,
                &audience,
                &AccessCaller::of(None),
                AudienceNeed::Write
            ),
            (
                "doc.effective_audience IS NULL AND doc.effective_edit IS NULL".to_owned(),
                vec![]
            )
        );
        // An agent run writes only where the row's agent access follows the
        // role of whom it acts for, and comments no less than it edits.
        let run = AccessCaller::of(Some(
            &Principal::new(user, Vec::<String>::new())
                .of_kind(PrincipalKind::Agent)
                .acting_for(ActingFor::user(owner)),
        ));
        let agents = |need: AudienceNeed| {
            let (sql, ids) = conditions(&postgres, &audience, &run, need);
            assert_eq!(ids, [Value::from(user), Value::from(owner)]);
            sql.rsplit(" AND ").next().unwrap_or_default().to_owned()
        };
        assert_eq!(
            agents(AudienceLevel::Read.into()),
            "doc.effective_agents <> 'none'"
        );
        for need in [AudienceLevel::Comment.into(), AudienceNeed::Write] {
            assert_eq!(agents(need), "doc.effective_agents = 'followRole'");
        }
        // A table with no levels asks its one list, of a read and a write.
        for need in [AudienceNeed::Read, AudienceNeed::Write] {
            assert_eq!(
                conditions(&postgres, &levels_audience(&[]), &caller, need).0,
                read
            );
        }
    }

    #[test]
    fn a_behavior_operation_needs_its_level_else_whether_it_writes() {
        let behaviors: Behaviors = serde_json::from_str(
            r#"{"owned": [], "reads": {"comments": ["listMessages"]}, "levels": {"comments": {"post": "comment", "markRead": "read"}}}"#,
        )
        .unwrap();
        assert_eq!(
            behaviors.needs("comments", "post"),
            AudienceNeed::Level(AudienceLevel::Comment)
        );
        assert_eq!(
            behaviors.needs("comments", "markRead"),
            AudienceNeed::Level(AudienceLevel::Read)
        );
        assert_eq!(
            behaviors.needs("comments", "listMessages"),
            AudienceNeed::Read
        );
        assert_eq!(behaviors.needs("status", "transition"), AudienceNeed::Write);
        // As a server's route reads it of the layout.
        assert_eq!(
            AudienceNeed::of_operation(Some("edit"), false),
            AudienceNeed::Level(AudienceLevel::Edit)
        );
        assert_eq!(AudienceNeed::of_operation(None, false), AudienceNeed::Read);
        assert_eq!(
            AudienceNeed::of_operation(Some("later"), false),
            AudienceNeed::Write
        );
    }

    #[test]
    fn a_caller_holds_a_permission_itself_or_one_it_is_nested_under() {
        let caller = |held: &str| Caller::of(Some(&Principal::new("kim", [held.to_owned()])));
        assert!(caller("library.share").holds("library.share"));
        assert!(caller("library").holds("library.share"));
        assert!(!caller("library.read").holds("library.share"));
        assert!(!Caller::default().holds("library.share"));
        // A service standing in for an end user holds none.
        let service = Caller {
            stands_in: true,
            ..caller("library")
        };
        assert!(!service.holds("library.share"));
    }

    #[test]
    fn a_behavior_operation_writes_unless_the_definition_names_it_a_read() {
        // A caller who sees a row runs a read; every other operation, and
        // every one of a definition that names none, needs write reach
        // (D156).
        let behaviors: Behaviors =
            serde_json::from_str(r#"{"owned": [], "reads": {"comments": ["listMessages"]}}"#)
                .unwrap();
        assert!(!behaviors.writes("comments", "listMessages"));
        assert!(behaviors.writes("comments", "post"));
        assert!(behaviors.writes("status", "listMessages"));
        let before: Behaviors = serde_json::from_str(r#"{"owned": []}"#).unwrap();
        assert!(before.writes("comments", "listMessages"));
    }

    #[test]
    fn a_time_is_rfc_3339_to_the_millisecond() {
        let at = SystemTime::UNIX_EPOCH + Duration::from_millis(1_791_979_200_125);
        assert_eq!(rfc3339_millis(at), "2026-10-14T12:00:00.125Z");
        assert_eq!(
            rfc3339_millis(SystemTime::UNIX_EPOCH),
            "1970-01-01T00:00:00.000Z"
        );
        let before = SystemTime::UNIX_EPOCH - Duration::from_millis(1);
        assert_eq!(rfc3339_millis(before), "1969-12-31T23:59:59.999Z");
    }

    #[test]
    fn a_timestamp_is_the_cores_epoch_milliseconds() {
        assert_eq!(
            epoch_millis("2026-10-14T12:00:00.125Z"),
            Some(1_791_979_200_125)
        );
        assert_eq!(
            epoch_millis("2026-10-14T14:00:00+02:00"),
            Some(1_791_979_200_000)
        );
        assert_eq!(epoch_millis("1969-12-31T23:59:59.999Z"), Some(-1));
        assert_eq!(epoch_millis("yesterday"), None);
    }

    #[test]
    fn a_contains_filter_matches_its_text_itself() {
        assert_eq!(escape_like(r"50%_off\"), r"50\%\_off\\");
        let text: Text<String> = crate::filter::Text {
            contains: Some("a_b".to_owned()),
            ..Default::default()
        }
        .into();
        assert_eq!(text.ilike.as_deref(), Some(r"a\_b"));
    }

    #[test]
    fn equals_filter_converts_to_text_and_ordered_and_splits_path_parts() {
        let eq_text: Text<String> = crate::filter::Equals {
            eq: Some("open".to_owned()),
            ne: Some("closed".to_owned()),
            not_in: vec!["archived".to_owned()],
            is_null: Some(false),
            ..Default::default()
        }
        .into();
        let (pos, ne, not_in, is_null) = eq_text.into_path_parts();
        assert_eq!(
            pos,
            Some(Text {
                eq: Some("open".to_owned()),
                ..Default::default()
            })
        );
        assert_eq!(ne.as_deref(), Some("closed"));
        assert_eq!(not_in, Some(vec!["archived".to_owned()]));
        assert_eq!(is_null, Some(false));

        let eq_ord: Ordered<i64> = crate::filter::Equals {
            eq: Some(7),
            ..Default::default()
        }
        .into();
        assert_eq!(eq_ord.eq, Some(7));
        assert_eq!(eq_ord.gt, None);
    }

    #[test]
    fn an_audit_user_is_a_uuid_subject_hyphenated() {
        let hyphenated = "123e4567-e89b-12d3-a456-426614174000";
        assert_eq!(audit_user(hyphenated).as_deref(), Some(hyphenated));
        let base62 = crate::uuid62::uuid_to_base62(uuid::Uuid::parse_str(hyphenated).unwrap());
        assert_eq!(audit_user(&base62).as_deref(), Some(hyphenated));
        assert_eq!(audit_user("sam@example.com"), None);
    }

    // Section 4 of the share contract (#1360): every caller, by what a row's
    // list holds, by what the table's audience takes, for the read and for a
    // later level.
    #[cfg(feature = "sqlite")]
    #[test]
    #[allow(clippy::too_many_lines)]
    fn a_list_admits_whom_its_table_says() {
        use crate::share::MEMBERS_PRINCIPAL;

        const ANN: &str = "11111111-1111-4111-8111-111111111111";
        const TEAM: &str = "33333333-3333-4333-8333-333333333333";
        const LINK: &str = "55555555-5555-4555-8555-555555555555";
        const RUN: &str = "66666666-6666-4666-8666-666666666666";

        let ann = || Principal::new(ANN, Vec::<String>::new());
        let with_link = |mut principal: Principal| {
            principal.links = Some(vec![LINK.to_owned()]);
            principal
        };
        let run = |guest: bool| {
            let mut run = with_link(
                Principal::new(RUN, Vec::<String>::new())
                    .of_kind(PrincipalKind::Agent)
                    .acting_for(ActingFor::user(ANN)),
            );
            run.guest = guest;
            run
        };
        // A caller, the ids a list may admit it by, whether it is a member,
        // and whether it is nobody, whom a list left empty still admits.
        type Asks<'a> = (&'a str, Option<Principal>, Vec<&'a str>, bool, bool);
        let callers: Vec<Asks> = vec![
            ("nobody", None, vec![], false, true),
            (
                "a link",
                Some(Principal::share_link(LINK)),
                vec![LINK],
                false,
                false,
            ),
            (
                "a guest",
                Some(with_link(ann().as_guest())),
                vec![ANN, LINK],
                false,
                false,
            ),
            (
                "a guest's run",
                Some(run(true)),
                vec![RUN, ANN],
                false,
                false,
            ),
            (
                "a member",
                Some(with_link(ann())),
                vec![ANN, LINK],
                true,
                true,
            ),
            (
                "a member's run",
                Some(run(false)),
                vec![RUN, ANN, LINK],
                true,
                true,
            ),
            (
                "a service",
                Some(Principal::new("service:billing", Vec::<String>::new())),
                vec![],
                true,
                true,
            ),
        ];
        let connection = rusqlite::Connection::open_in_memory().expect("a database");
        let definition = definition("sqlite", "?");
        for (name, principal, ids, member, open) in callers {
            let caller = AccessCaller::of(principal.as_ref());
            let link = principal.as_ref().is_some_and(Principal::is_link);
            for (members, public, links) in [
                (false, false, false),
                (true, true, false),
                (true, false, true),
                (true, true, true),
            ] {
                let mut audience = levels_audience(&["read", "edit"]);
                (audience.members, audience.public, audience.links) = (members, public, links);
                let holds = |list: Option<&[&str]>, read: bool| match list {
                    _ if link && !links => false,
                    None if !members => open,
                    None => member || (read && public),
                    Some(list) => list.iter().any(|id| {
                        ids.contains(id) || (members && member && *id == MEMBERS_PRINCIPAL)
                    }),
                };
                let lists: [Option<&[&str]>; 8] = [
                    None,
                    Some(&[]),
                    Some(&[MEMBERS_PRINCIPAL]),
                    Some(&[ANN]),
                    Some(&[RUN]),
                    Some(&[LINK]),
                    Some(&[TEAM]),
                    Some(&[TEAM, LINK]),
                ];
                for read in lists {
                    for edit in lists {
                        for need in [AudienceNeed::Read, AudienceNeed::Write] {
                            let mut args = Vec::new();
                            let sql = audience_conditions(
                                &definition,
                                &audience,
                                &caller,
                                &mut args,
                                need,
                            )
                            .expect("the conditions");
                            assert!(!sql.is_empty(), "{name}: a condition is never left out");
                            let text = |list: Option<&[&str]>| {
                                list.map(|ids| serde_json::json!(ids).to_string())
                            };
                            let found: bool = connection
                                .query_row(
                                    &format!(
                                        "WITH doc(effective_audience, effective_edit, effective_agents) AS (SELECT {}, {}, 'followRole') SELECT count(*) > 0 FROM doc WHERE {}",
                                        text(read).map_or("NULL".to_owned(), |t| format!("'{t}'")),
                                        text(edit).map_or("NULL".to_owned(), |t| format!("'{t}'")),
                                        sql.join(" AND ").replace("FALSE", "0")
                                    ),
                                    rusqlite::params_from_iter(
                                        args.iter().map(|arg| arg.value.as_str().unwrap_or_default()),
                                    ),
                                    |row| row.get(0),
                                )
                                .expect("the condition runs");
                            let wants = holds(read, true)
                                && (need == AudienceNeed::Read || holds(edit, false));
                            assert_eq!(
                                found, wants,
                                "{name}, members {members}, public {public}, links {links}, read {read:?}, edit {edit:?}, {need:?}: {sql:?}"
                            );
                        }
                    }
                }
            }
        }
    }

    // MEMBERS is no caller's own, wherever a principal had it from (#1360).
    #[test]
    fn the_id_of_every_member_is_nobodys_own() {
        let members = crate::share::MEMBERS_PRINCIPAL;
        let mut principal = Principal::new(members, Vec::<String>::new());
        principal.teams = Some(vec![members.to_owned()]);
        principal.links = Some(vec![members.to_owned()]);
        let caller = AccessCaller::of(Some(&principal));
        assert!(caller.audience_ids().is_empty() && !caller.has_members());
        assert_eq!(
            principal.checked().expect_err("it is refused").status,
            http::StatusCode::UNAUTHORIZED
        );
    }
}
