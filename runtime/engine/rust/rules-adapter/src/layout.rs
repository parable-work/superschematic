//! The layout document (D103): where the core's logical names of a
//! build-time project's rows live, as `internal/generator/behaviorlayout`
//! writes it and a generated ORM embeds it. Each table that composes
//! behaviors, by its type's name: the table, its key column and IR type,
//! the version column, a soft-deletable table's `deletedAt` column, its own
//! fields' columns and the audit columns read beside them (`createdBy`,
//! D104), each use's owned columns, operations and sub-tables, the
//! queue its deadlines are armed in, the queue its change trigger writes
//! its writes to, the queue its behaviors' events are written to (D104),
//! and the type as the core runs it.

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex, PoisonError};

use serde::{Deserialize, Serialize};
#[cfg(any(feature = "postgres", feature = "sqlite", test))]
use superschematic_rules::Core;
use superschematic_rules::{Refusal, TypeSpec};

/// A database's layout document: each table that composes behaviors, by
/// its type's name.
///
/// The adapter ignores a version graph's `members` (#1037), as the Go
/// adapter does. A Comments reference by entity key finds no row here.
/// The TypeScript adapter can resolve these references.
///
/// It also keeps the define check of every type's spec, made once per core
/// a command runs on over the layout, as `rules.ts` keeps it per core and
/// layout: a type whose uses or configs that core refuses is refused with
/// that refusal on every command on it.
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Layout {
    /// The database service name that qualifies queue wake keys
    /// (`"<database>/<queue>"`, D145).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub database: Option<String>,
    pub types: BTreeMap<String, Table>,
    /// The declaration files of the declarative behaviors (D103's step 5)
    /// the tables' uses name, each whole: a host builds its core with them
    /// (`superschematic_rules_behaviors::core_declaring`) before it runs a
    /// command over the layout. Empty for a layout whose uses name none.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub declarations: Vec<serde_json::Value>,
    /// Where the adapter answers the core's permissions read (D200): the
    /// database's identity tables; `None` for a layout that names none,
    /// whose reads answer no subject.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub permissions: Option<Permissions>,
    /// Every `@tenantScoped` SQL table and queue in the schema so the
    /// behaviors store enforces row-level tenant isolation (#923).
    #[serde(
        default,
        rename = "tenantTables",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub tenant_tables: Vec<String>,
    /// What runtime mode's handler reads of the features of the tables that
    /// are no behavior's (`rustgen.RuntimeFeatures`, #1325); `None` for a
    /// build's layout and for a schema with none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub features: Option<serde_json::Value>,
    /// What the tables point at of a service a build deploys in the same
    /// database (#1325); `None` for a build's layout, and for a published
    /// service that points at none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub borrowed: Option<Borrowed>,
    // Read by the host loop, which a build with no store leaves out.
    #[serde(skip)]
    #[cfg_attr(
        not(any(feature = "postgres", feature = "sqlite", test)),
        allow(dead_code)
    )]
    checked: Checks,
}

/// The tables of another service that a published one points at (#1325):
/// a build's, migrated by its own deploy in the same database. Runtime mode
/// reads their rows and writes none.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Borrowed {
    /// The service the tables are of, which keys its recorded model.
    pub service: String,
    /// The hash of the model of that service the layout was written for.
    pub model: String,
    /// Each table by its type's name: those the published types point at,
    /// and those these point at in turn.
    pub types: BTreeMap<String, Table>,
    /// The service's documents, reduced to what a read of `types` needs.
    pub documents: Vec<serde_json::Value>,
    /// What the database holds of each table of `types`, by its name.
    pub tables: BTreeMap<String, BorrowedTable>,
}

/// A borrowed table in the database, as the recorded model spells it.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct BorrowedTable {
    #[serde(rename = "type")]
    pub type_name: String,
    /// The SQL type of each column a read may name.
    pub columns: BTreeMap<String, String>,
    /// The columns the database itself needs for what the published service
    /// made: a foreign key's target, and what a trigger reads.
    #[serde(default)]
    pub pinned: Vec<String>,
    /// The published members that point at the table, each `Type.member`.
    #[serde(default)]
    pub by: Vec<String>,
}

/// How many cores' define checks a layout keeps; a check by one more
/// forgets them all, to be made again.
#[cfg_attr(
    not(any(feature = "postgres", feature = "sqlite", test)),
    allow(dead_code)
)]
const MAX_CHECKED_CORES: usize = 16;

/// The refusal of each type whose spec a core refused.
type Refusals = Arc<BTreeMap<String, Refusal>>;

/// A layout's define checks, each by the id of the core that made it
/// ([`Core::id`]). A clone of a layout makes its own.
#[derive(Default)]
struct Checks(Mutex<Vec<(u64, Refusals)>>);

impl Clone for Checks {
    fn clone(&self) -> Self {
        Checks::default()
    }
}

impl std::fmt::Debug for Checks {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let cores = self.0.lock().unwrap_or_else(PoisonError::into_inner).len();
        f.debug_struct("Checks").field("cores", &cores).finish()
    }
}

impl Layout {
    /// The row a signal is about (D77's primitive 2, #1169), as a change
    /// notice names it (#1078): its type's table, unquoted, and its key as
    /// the key column's text, a UUID key hyphenated, as the Go layout's
    /// `SignalRow` and the TypeScript repositories' `signalKey` name it.
    /// `None` for a signal about no row, or of a type the layout lacks.
    pub fn signal_row(&self, signal: &superschematic_rules::Signal) -> Option<(String, String)> {
        let table = self.types.get(&signal.row.type_name)?;
        let key = signal.row.key.as_deref()?;
        let key = match crate::convert::uuid_value(key) {
            Some(n) if crate::convert::is_uuid(&table.key) => crate::convert::hyphenate(n),
            _ => key.to_owned(),
        };
        Some((table.table.clone(), key))
    }

    /// A layout of tables, each by its type's name.
    pub fn new(tables: impl IntoIterator<Item = Table>) -> Self {
        Layout {
            database: None,
            types: tables
                .into_iter()
                .map(|table| (table.type_name.clone(), table))
                .collect(),
            declarations: Vec::new(),
            permissions: None,
            tenant_tables: Vec::new(),
            features: None,
            borrowed: None,
            checked: Checks::default(),
        }
    }

    /// The document as the generator writes it. One the Go and TypeScript
    /// adapters refuse is refused (#587): an entry whose type is not its
    /// key, one that names no table or key column, and one that composes
    /// behaviors and names no version column, which only a table the
    /// layout holds read-only may leave empty (D152).
    pub fn from_json(text: &str) -> Result<Layout, serde_json::Error> {
        use serde::de::Error as _;
        let layout: Layout = serde_json::from_str(text)?;
        let borrowed = layout.borrowed.iter().flat_map(|borrowed| &borrowed.types);
        for (name, table) in layout.types.iter().chain(borrowed) {
            if table.type_name != *name {
                return Err(serde_json::Error::custom(format!(
                    "rules: the behaviors' layout holds type {} under {name}",
                    table.type_name
                )));
            }
            if table.table.is_empty() || table.key.column.is_empty() {
                return Err(serde_json::Error::custom(format!(
                    "rules: the behaviors' layout's type {name} names no table or key column"
                )));
            }
            if table.version.is_empty() && !table.uses.is_empty() {
                return Err(serde_json::Error::custom(format!(
                    "rules: the behaviors' layout's type {name} composes behaviors and names no version column"
                )));
            }
        }
        Ok(layout)
    }

    /// A type's table.
    pub fn table(&self, type_name: &str) -> Option<&Table> {
        self.types.get(type_name)
    }

    /// The define check of each type by `core`, made once per core: the
    /// refusal of each type `check` refuses. A core is known by its id,
    /// which changes when it adds a behavior, so a core made where a
    /// dropped one was makes its own.
    #[cfg(any(feature = "postgres", feature = "sqlite", test))]
    pub(crate) fn checked(
        &self,
        core: &Core,
        check: impl FnOnce(&BTreeMap<String, Table>) -> BTreeMap<String, Refusal>,
    ) -> Refusals {
        let id = core.id();
        let mut checks = self
            .checked
            .0
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if let Some((_, refusals)) = checks.iter().find(|(by, _)| *by == id) {
            return refusals.clone();
        }
        let refusals = Arc::new(check(&self.types));
        if checks.len() >= MAX_CHECKED_CORES {
            checks.clear();
        }
        checks.push((id, refusals.clone()));
        refusals
    }
}

/// The layout of one table that composes behaviors.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Table {
    /// The type's name, as the core names it.
    #[serde(rename = "type")]
    pub type_name: String,
    /// The table, unquoted.
    pub table: String,
    /// The primary key. The core's key of a row is the key's wire form (a
    /// UUID's base62 text), which the adapter converts by its type.
    pub key: Column,
    /// The version column, `_version`, which `@optimistic`'s trigger bumps
    /// on every update.
    pub version: String,
    /// The condition a soft-deletable table's live rows meet; `None` for a
    /// table without `deletedAt`. The adapter reads and writes a live row
    /// alone, so the core refuses a command on a row the repository holds
    /// deleted as `not_found`, and a soft delete another makes under a
    /// command moves the row.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub live: Option<Live>,
    /// The own fields the core reads and a create and an update write, in
    /// column order.
    #[serde(default)]
    pub own: Vec<Column>,
    /// The audit fields the core reads beside the own fields and no command
    /// writes: `createdBy` (D87), a column the repositories stamp with an
    /// operation's caller, which a Workflow transition's `by` may name
    /// (D104). A row read holds each among its own fields, converted as an
    /// own column is; a change set that writes one is refused as internal,
    /// as one that names a field the layout has no own column for. Empty
    /// for a table without one, and in a document written before it was.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub audit: Vec<Column>,
    /// The `updatedAt` column an update of a row's own or owned fields sets
    /// to the database's clock when another row's command writes it (a
    /// Reactions set or move through a link, on each row that points at the
    /// row, or on hearing a linking row, #818; an operation of the row's
    /// Lease, Derived, Budget, Payments or Supply that a rule of another row
    /// calls, #587), as a repository's update of the row would; the
    /// command's own row takes its caller's
    /// [`crate::ExecuteOptions::now_columns`] instead. `None` for a table no
    /// rule writes so, or with no `updatedAt`.
    #[serde(rename = "updatedAt", default, skip_serializing_if = "Option::is_none")]
    pub updated_at: Option<String>,
    /// The uses on the table, field-anchored and implemented, in the
    /// type's list order.
    #[serde(default)]
    pub uses: Vec<Use>,
    /// The queue the table's deadlines are armed in, one message per row,
    /// use and deadline; `None` for a table whose behaviors arm none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub deadlines: Option<Deadlines>,
    /// The queue the table's change trigger writes a message of for each
    /// write its behaviors hear, whoever makes it (D103); `None` for a
    /// table nothing hears.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub changes: Option<Changes>,
    /// The queue the events its behaviors emit about its rows are messages
    /// of (D104); `None` for a table whose behaviors emit none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub events: Option<Events>,
    /// The indexing queue of a `@searchable` table (D155, #604); `None` for
    /// a table that is not `@searchable`.
    #[serde(
        default,
        rename = "searchQueue",
        skip_serializing_if = "Option::is_none"
    )]
    pub search_queue: Option<String>,
    /// The table's `@fenced` counters (D119), in declaration order, with
    /// unquoted column names; empty for a table with none.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub fences: Vec<Fence>,
    /// The type as the core runs it.
    pub spec: TypeSpec,
}

/// A `@fenced` counter of a behavior table (D119): `column` is the unquoted
/// counter column and `covers` are the unquoted covered columns (empty when
/// the fence covers every update of the row).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Fence {
    /// The fence's counter column, unquoted.
    pub column: String,
    /// The covered columns, unquoted; empty when the fence covers every update.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub covers: Vec<String>,
}

/// The deadline queue of a table whose behaviors arm deadlines (D103): a
/// queue of its database the loader adds (`<Type>Deadline`), whose live
/// message of a row, a use and a name is the deadline's arming, due when
/// it falls due. Each member is a column, unquoted, beside the queue's own
/// (`id`, `state`, `due_at`, `claim_token`).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Deadlines {
    /// The queue's name in the IR (`TicketDeadline`).
    pub queue: String,
    /// The queue's table.
    pub table: String,
    /// The row's key, bound as the row table's key binds.
    pub row_key: String,
    /// The use's id.
    #[serde(rename = "use")]
    pub use_id: String,
    /// The deadline's name.
    pub name: String,
    /// The time it was armed to fall due at, in epoch milliseconds.
    pub at: String,
    /// The payload it was armed with, as JSON.
    pub payload: String,
}

/// The change queue of a table whose writes its behaviors hear (D103): a
/// queue of its database the loader adds (`<Type>Change`), keyed by the
/// row's key and serialized, to which the table's trigger writes a message
/// for each insert, update and delete of a row, whoever makes it, and
/// which a behavior worker runs through the core's change command. Each
/// member is a column, unquoted, beside the queue's own (`id`, `state`,
/// `claim_token`).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Changes {
    /// The queue's name in the IR (`TicketChange`).
    pub queue: String,
    /// The queue's table.
    pub table: String,
    /// The row's key, as the row table's key column holds it.
    pub row_key: String,
    /// What the write did: `insert`, `update` or `delete`.
    pub write: String,
    /// When it was made, in epoch milliseconds, by the database's clock.
    pub at: String,
    /// The row's columns before the write, as JSON by column; NULL for an
    /// insert.
    pub before: String,
    /// The row's columns after the write, as JSON by column; NULL for a
    /// delete.
    pub after: String,
}

/// The event queue of a table whose behaviors emit events about its rows
/// (D104): a queue of its database the loader adds (`<Type>Event`), keyed
/// by the row's key and serialized, one message per event a behavior
/// emits, which the adapter writes in the command's transaction and a
/// behavior worker claims and hands to the project's handler. Each member
/// is a column, unquoted, beside the queue's own (`id`, `state`,
/// `due_at`, `created_at`, `claim_token`).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Events {
    /// The queue's name in the IR (`ProblemEvent`).
    pub queue: String,
    /// The queue's table.
    pub table: String,
    /// The row's key, bound as the row table's key binds.
    pub row_key: String,
    /// The id of the use that emitted it.
    #[serde(rename = "use")]
    pub use_id: String,
    /// The event's kind, as its behavior declares it.
    pub kind: String,
    /// The time of the command that emitted it, in epoch milliseconds.
    pub at: String,
    /// What it says, as JSON.
    pub payload: String,
}

/// What a live row of a soft-deletable table holds: NULL in its
/// `deletedAt` column.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Live {
    /// The `deletedAt` column, unquoted.
    pub column: String,
}

/// A field of a table and the column that holds it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Column {
    /// The field's name in the IR: the member a generated row holds it
    /// under, and the name the core gives an own field.
    pub field: String,
    /// Its column, unquoted.
    pub column: String,
    /// Its IR type's name: `string`, `number`, `boolean` or a scalar
    /// (`Temporal.DateTime`, `Identity.UUID`).
    #[serde(rename = "type")]
    pub type_name: String,
    /// How the adapter converts it; `None` for none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub convert: Option<Convert>,
    /// The field is a list of its type, a `UUID[]` of ids on Postgres and
    /// the JSON text of an array on SQLite (D156, D182), which the adapter
    /// reads and binds element by element.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub list: bool,
    /// 7 for a key of which a create that names none makes a version 7 UUID,
    /// which begins with the time in milliseconds; `None` for any other
    /// column, and for a key that is version 4, all random.
    #[serde(
        rename = "uuidVersion",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub uuid_version: Option<u8>,
}

impl Column {
    /// A column that holds the core's value as it is.
    pub fn new(
        field: impl Into<String>,
        column: impl Into<String>,
        type_name: impl Into<String>,
    ) -> Self {
        Column {
            field: field.into(),
            column: column.into(),
            type_name: type_name.into(),
            convert: None,
            list: false,
            uuid_version: None,
        }
    }

    /// The column converted as `convert` says.
    pub fn converted(mut self, convert: Convert) -> Self {
        self.convert = Some(convert);
        self
    }
}

/// How the adapter converts a value between the core's JSON and its column.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Convert {
    /// A timestamp the core holds as epoch milliseconds: bound as the text
    /// `Date.prototype.toISOString` writes, which a Postgres `TIMESTAMPTZ`
    /// parses and a SQLite `TEXT` holds, and read back from either.
    EpochMillis,
    /// A wall date-time (`Temporal.LocalDateTime`) the core holds as its
    /// canonical text, `2026-10-31T09:00:00`: bound as the text, which a
    /// Postgres `TIMESTAMP` parses and a SQLite `TEXT` holds, and read back
    /// as it from either, whichever form the cell has.
    LocalDateTime,
    /// A conversion this adapter does not know, from a newer generator: the
    /// value is bound and read as it is, as Go's and TypeScript's adapters
    /// read one, so the document still loads.
    #[serde(other)]
    Unknown,
}

/// A behavior's declared field and the column it takes.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct OwnedField {
    /// The declared name, as the core names it in a row's owned fields
    /// (`enteredAt`).
    pub name: String,
    #[serde(flatten)]
    pub column: Column,
    /// The use's value field, the anchor field itself.
    #[serde(default, skip_serializing_if = "is_false")]
    pub value: bool,
}

fn is_false(flag: &bool) -> bool {
    !*flag
}

/// One use of a behavior on a table: anchored on a field, or implemented
/// by the type (`implements Timers<Ticket, { ... }>`).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Use {
    /// The use's id: its anchor field's name, or the behavior's for a use
    /// the type implements.
    pub id: String,
    pub behavior: String,
    /// The member a repository and an SDK give the use's operations: its
    /// field, or the behavior's storage key in camel case (`timers`).
    /// Empty in a document written before it was, which then reads as the
    /// use's id.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub member: String,
    /// The anchor field; `None` for a type anchor.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub anchor: Option<String>,
    #[serde(default)]
    pub fields: Vec<OwnedField>,
    #[serde(default)]
    pub operations: Vec<Operation>,
    /// The sub-tables the behavior keeps per row, in its declaration's
    /// order.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tables: Vec<SubTable>,
    /// The tables the behavior keeps for the table as a whole (D103's step
    /// 4), in its declaration's order.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub shared: Vec<SharedTable>,
    /// The behavior's fields the core's read of a row computes, which the
    /// use's view serves (behaviorlayout's `View`: Rollups' values,
    /// Budget's meters, ...). The adapter reads them through the core and
    /// keeps the list only so a document reads back as it was written.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub view: Vec<String>,
}

impl Use {
    /// The anchor field, when the use is anchored on one.
    pub fn anchor(&self) -> Option<&str> {
        self.anchor.as_deref().filter(|anchor| !anchor.is_empty())
    }

    /// The member its operations sit under: `member`, or the id when the
    /// document names none.
    pub fn member(&self) -> &str {
        if self.member.is_empty() {
            &self.id
        } else {
            &self.member
        }
    }

    /// One of its sub-tables, by its declared name.
    pub fn table(&self, name: &str) -> Option<&SubTable> {
        self.tables.iter().find(|table| table.name == name)
    }
}

/// A sub-table a use keeps per row (D103): a child table of the row, with
/// a foreign key to it, each of its rows keyed within the row by its key
/// field, which only the behavior's operations write.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SubTable {
    /// The declared name, as the core names the table (`deadlines`).
    pub name: String,
    /// The table, unquoted.
    pub table: String,
    /// The column holding the row's key, bound as the row table's key
    /// binds.
    pub row: String,
    /// The declared key field and its column.
    pub key: OwnedField,
    /// The other declared fields, in the declaration's order, the key left
    /// out.
    #[serde(default)]
    pub fields: Vec<OwnedField>,
    /// The indexing queue of the parent `@searchable` table when writes to
    /// this sub-table affect search indexing (Comments messages, D155, #604).
    #[serde(
        default,
        rename = "searchQueue",
        skip_serializing_if = "Option::is_none"
    )]
    pub search_queue: Option<String>,
}

impl SubTable {
    /// A declared field other than the key, by its name.
    pub fn field(&self, name: &str) -> Option<&OwnedField> {
        self.fields.iter().find(|field| field.name == name)
    }
}

/// A table a use keeps for the type's table as a whole (D103's step 4), its
/// rows shared by every row of the type, as Numbering keeps its counts:
/// keyed by its declared key alone, with no column of a row's key, each row
/// held to a version of its own, which a row's delete leaves.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SharedTable {
    /// The declared name, as the core names the table (`counts`).
    pub name: String,
    /// The table, unquoted.
    pub table: String,
    /// The declared key field and its column, the table's primary key.
    pub key: OwnedField,
    /// The other declared fields, in the declaration's order, the key left
    /// out.
    #[serde(default)]
    pub fields: Vec<OwnedField>,
    /// The column its rows' versions are in.
    pub version: String,
}

impl SharedTable {
    /// A declared field other than the key, by its name.
    pub fn field(&self, name: &str) -> Option<&OwnedField> {
        self.fields.iter().find(|field| field.name == name)
    }
}

/// An operation a behavior declares on a row, or on the table as a whole.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Operation {
    pub name: String,
    #[serde(default)]
    pub writes: bool,
    /// True for an operation of the table as a whole (D104), a
    /// declaration's scope `schema`: a repository method that takes no
    /// key, which the adapter runs as a command without a row
    /// (`run_table_operation`).
    #[serde(default, skip_serializing_if = "is_false")]
    pub table: bool,
    /// Of an operation of the table as a whole, the member of its answer
    /// that names one of the table's rows (Aliased's `resolve`'s `row`,
    /// Pool's `pick`'s `member`), which a caller's repositories answer null
    /// for a row the caller does not see (D156); none for any other. The
    /// adapter answers what the core answers, which reads every row.
    #[serde(
        default,
        rename = "answersRow",
        skip_serializing_if = "Option::is_none"
    )]
    pub answers_row: Option<String>,
    /// On a table whose `@audience` lists levels (#1324), the level the
    /// operation's caller needs on the row: `read`, `comment` or `edit`.
    /// None on any other table, where `writes` says what it needs, and for
    /// an operation of the table as a whole. The adapter runs an operation
    /// whoever its caller is: what runs it holds the caller to the row.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    /// `read` for an operation that writes and asks only to read its row
    /// (Tree's copy, Comments' markRead, #1360), on a table with no levels,
    /// where `writes` would say that it asks to write it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub asks: Option<String>,
    /// True for an operation that makes rows of the table (Tree's copy,
    /// #1360).
    #[serde(default, skip_serializing_if = "is_false")]
    pub creates: bool,
}

impl Operation {
    /// Whether the operation's caller must be able to write its row, on a
    /// table with no levels: it writes, and not beside the row alone.
    pub fn asks_write(&self) -> bool {
        self.writes && self.asks.as_deref() != Some("read")
    }

    /// An operation of a row.
    pub fn new(name: impl Into<String>, writes: bool) -> Self {
        Operation {
            name: name.into(),
            writes,
            table: false,
            answers_row: None,
            level: None,
            asks: None,
            creates: false,
        }
    }

    /// An operation of the table as a whole (D104).
    pub fn of_table(name: impl Into<String>, writes: bool) -> Self {
        Operation {
            name: name.into(),
            writes,
            table: true,
            answers_row: None,
            level: None,
            asks: None,
            creates: false,
        }
    }

    /// The operation, its answer naming one of the table's rows under
    /// `member` (D156).
    #[must_use]
    pub fn answering(mut self, member: impl Into<String>) -> Self {
        self.answers_row = Some(member.into());
        self
    }
}

/// Where the adapter answers the core's permissions read (D200,
/// `ReadRequest::Permissions`): the identity tables of the layout's
/// database, each table and column unquoted, as
/// `behaviorlayout.Permissions` writes them.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Permissions {
    /// The user table, and its key column, which a subject binds as.
    pub users: String,
    pub user: Column,
    /// The UserCredential table, its user's column, and the columns that,
    /// set, hold the user to no permission.
    pub credentials: String,
    pub credential_user: String,
    pub disabled_at: String,
    pub pending_at: String,
    /// The UserRoleGrant table, and its user's and its role's columns.
    pub grants: String,
    pub grant_user: String,
    pub grant_role: String,
    /// The UserRole table, its key column, and its list of permissions.
    pub roles: String,
    pub role_key: String,
    pub role_permissions: String,
    /// The agents' definitions table (#625), its key column and the
    /// column of the role each acts with, which names a row of `roles` by
    /// `role_name`: where an Agent's permissions are read. Absent for a
    /// database with no agents.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agents: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<Column>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent_role: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub role_name: Option<String>,
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    // The generator's contract layout includes every optional member.
    // Round-tripping also checks flattened columns, which serde's
    // deny_unknown_fields cannot check alongside flatten.
    #[test]
    fn every_generated_layout_keeps_all_but_graph_members() {
        let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../../internal/generator/behaviorlayout/testdata");
        let mut contract = false;
        for entry in std::fs::read_dir(dir).unwrap() {
            let path = entry.unwrap().path();
            let Some(name) = path.file_name().and_then(|s| s.to_str()) else {
                continue;
            };
            if !name.ends_with(".layout.json") {
                continue;
            }
            contract |= name == "contract.layout.json";
            let text = std::fs::read_to_string(&path).unwrap();
            let layout = Layout::from_json(&text).unwrap_or_else(|e| panic!("{name}: {e}"));
            let mut expected: serde_json::Value = serde_json::from_str(&text).unwrap();
            expected.as_object_mut().unwrap().remove("members");
            assert_eq!(serde_json::to_value(&layout).unwrap(), expected, "{name}");
        }
        assert!(contract, "missing the generator's contract.layout.json");
    }

    /// An operation of a table whose `@audience` lists levels carries the
    /// one its caller needs (#1324), and reads back as it was written; any
    /// other carries none.
    #[test]
    fn an_operation_carries_the_level_its_caller_needs() {
        for (document, level) in [
            (
                json!({"name": "post", "writes": true, "level": "comment"}),
                Some("comment"),
            ),
            (json!({"name": "post", "writes": true}), None),
        ] {
            let read: Operation = serde_json::from_value(document.clone()).unwrap();
            assert_eq!(read.level.as_deref(), level);
            assert_eq!(serde_json::to_value(&read).unwrap(), document);
        }
        assert_eq!(Operation::new("post", true).level, None);
    }

    /// A document is refused where Go's ParseLayout refuses it (#587): an
    /// entry whose type is not its key, one that names no table or key
    /// column, and one that composes behaviors and names no version
    /// column. A table the layout holds read-only names none.
    #[test]
    fn a_malformed_document_is_refused_as_every_adapter_refuses_it() {
        let table = || {
            json!({
                "type": "Order",
                "table": "order",
                "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                "version": "_version",
                "uses": [{"id": "status", "behavior": "Workflow", "member": "status", "fields": [], "operations": []}],
                "spec": {"name": "Order", "uses": []}
            })
        };
        let read = |name: &str, table: serde_json::Value| {
            Layout::from_json(&json!({ "types": { name: table } }).to_string()).map(|_| ())
        };
        assert!(read("Order", table()).is_ok());
        for (name, change, want) in [
            ("Invoice", json!({}), "holds type Order under Invoice"),
            (
                "Order",
                json!({"table": ""}),
                "Order names no table or key column",
            ),
            (
                "Order",
                json!({"key": {"field": "id", "column": "", "type": "Identity.UUID"}}),
                "Order names no table or key column",
            ),
            (
                "Order",
                json!({"version": ""}),
                "Order composes behaviors and names no version column",
            ),
        ] {
            let mut entry = table();
            for (member, value) in change.as_object().unwrap() {
                entry[member] = value.clone();
            }
            let err = read(name, entry).expect_err(want);
            assert!(err.to_string().contains(want), "{err}");
        }
        let mut read_only = table();
        read_only["version"] = json!("");
        read_only["uses"] = json!([]);
        assert!(read("Order", read_only).is_ok());
    }

    /// The document reads as behaviorlayout writes it, and writes back so.
    #[test]
    fn the_document_reads_as_the_generator_writes_it() {
        let document = json!({
            "types": {
                "Order": {
                    "type": "Order",
                    "table": "order",
                    "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                    "version": "_version",
                    "live": {"column": "deleted_at"},
                    "own": [{"field": "title", "column": "title", "type": "string"}],
                    "uses": [{
                        "id": "status",
                        "behavior": "Workflow",
                        "member": "status",
                        "anchor": "status",
                        "fields": [
                            {"name": "status", "field": "status", "column": "status", "type": "string", "value": true},
                            {"name": "enteredAt", "field": "statusEnteredAt", "column": "status_entered_at", "type": "Temporal.DateTime", "convert": "epochMillis"}
                        ],
                        "operations": [{"name": "transition", "writes": true}]
                    }],
                    "spec": {"name": "Order", "uses": [{"behavior": "Workflow", "config": {"states": ["draft"]}, "anchor": {"field": "status"}}]}
                }
            }
        });
        let layout = Layout::from_json(&document.to_string()).expect("it reads");
        let order = layout.table("Order").expect("Order");
        assert_eq!(
            order.live.as_ref().map(|live| live.column.as_str()),
            Some("deleted_at")
        );
        assert_eq!(order.uses[0].anchor(), Some("status"));
        assert!(order.uses[0].fields[0].value);
        assert_eq!(order.uses[0].fields[1].column.column, "status_entered_at");
        assert_eq!(
            order.uses[0].fields[1].column.convert,
            Some(Convert::EpochMillis)
        );
        assert_eq!(serde_json::to_value(&layout).expect("it writes"), document);
        assert!(layout.declarations.is_empty());
        // A layout whose uses name a declarative behavior (D103's step 5)
        // holds its declaration file, which a host builds its core with.
        let mut declaring = document.clone();
        declaring["declarations"] = json!([{"name": "test.Tally", "rules": {}}]);
        let declared = Layout::from_json(&declaring.to_string()).expect("it reads");
        assert_eq!(
            declared.declarations,
            [json!({"name": "test.Tally", "rules": {}})]
        );
        assert_eq!(
            serde_json::to_value(&declared).expect("it writes"),
            declaring
        );
        assert!(Layout::new([order.clone()]).table("Order").is_some());
        assert_eq!(order.uses[0].member(), "status");
        assert!(order.deadlines.is_none() && order.uses[0].tables.is_empty());

        // A conversion this adapter does not know loads as none.
        let mut newer = document;
        newer["types"]["Order"]["uses"][0]["fields"][1]["convert"] = json!("epochMicros");
        let layout = Layout::from_json(&newer.to_string()).expect("it reads");
        assert_eq!(
            layout.table("Order").expect("Order").uses[0].fields[1]
                .column
                .convert,
            Some(Convert::Unknown)
        );
    }

    /// A table that implements Timers (D103): its use's member and
    /// sub-table, and the queue its deadlines are armed in, as the
    /// generator writes them.
    #[test]
    fn a_use_s_sub_tables_and_the_tables_deadline_queue_read_as_the_generator_writes_them() {
        let document = json!({
            "types": {
                "Ticket": {
                    "type": "Ticket",
                    "table": "ticket",
                    "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                    "version": "_version",
                    "own": [{"field": "title", "column": "title", "type": "string"}],
                    "uses": [{
                        "id": "Timers",
                        "behavior": "Timers",
                        "member": "timers",
                        "fields": [],
                        "operations": [
                            {"name": "fireTimer", "writes": true},
                            {"name": "resetTimer", "writes": true},
                            {"name": "snoozeTimer", "writes": true}
                        ],
                        "tables": [{
                            "name": "deadlines",
                            "table": "ticket_timers_deadlines",
                            "row": "ticket_id",
                            "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                            "fields": [
                                {"name": "baseAt", "field": "baseAt", "column": "base_at", "type": "Temporal.DateTime", "convert": "epochMillis"},
                                {"name": "armedFrom", "field": "armedFrom", "column": "armed_from", "type": "string"},
                                {"name": "dueAt", "field": "dueAt", "column": "due_at", "type": "Temporal.DateTime", "convert": "epochMillis"},
                                {"name": "fired", "field": "fired", "column": "fired", "type": "boolean"},
                                {"name": "firedAt", "field": "firedAt", "column": "fired_at", "type": "Temporal.DateTime", "convert": "epochMillis"},
                                {"name": "outcome", "field": "outcome", "column": "outcome", "type": "string"}
                            ]
                        }]
                    }],
                    "deadlines": {
                        "queue": "TicketDeadline",
                        "table": "ticket_deadline_queue",
                        "rowKey": "row_key",
                        "use": "use_id",
                        "name": "name",
                        "at": "at",
                        "payload": "payload"
                    },
                    "spec": {"name": "Ticket", "uses": [{"behavior": "Timers", "config": {"deadlines": {}}, "anchor": "type"}]}
                }
            }
        });
        let layout = Layout::from_json(&document.to_string()).expect("it reads");
        let ticket = layout.table("Ticket").expect("Ticket");
        let timers = &ticket.uses[0];
        assert_eq!((timers.member(), timers.anchor()), ("timers", None));
        let deadlines = timers.table("deadlines").expect("deadlines");
        assert_eq!(
            (deadlines.row.as_str(), deadlines.key.column.column.as_str()),
            ("ticket_id", "name")
        );
        assert_eq!(
            deadlines.field("dueAt").map(|field| field.column.convert),
            Some(Some(Convert::EpochMillis))
        );
        assert!(deadlines.field("name").is_none());
        let queue = ticket.deadlines.as_ref().expect("its queue");
        assert_eq!(
            (
                queue.table.as_str(),
                queue.row_key.as_str(),
                queue.use_id.as_str()
            ),
            ("ticket_deadline_queue", "row_key", "use_id")
        );
        assert_eq!(serde_json::to_value(&layout).expect("it writes"), document);
    }

    /// A table's audit fields (D104) read as the generator writes them,
    /// after its own fields, and write back so; a table without one writes
    /// none.
    #[test]
    fn a_tables_audit_fields_read_as_the_generator_writes_them() {
        let document = json!({
            "types": {
                "Question": {
                    "type": "Question",
                    "table": "question",
                    "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                    "version": "_version",
                    "own": [
                        {"field": "prompt", "column": "prompt", "type": "string"},
                        {"field": "askedOf", "column": "asked_of", "type": "Identity.UUID"}
                    ],
                    "audit": [{"field": "createdBy", "column": "created_by", "type": "Identity.UUID"}],
                    "uses": [],
                    "spec": {"name": "Question", "uses": []}
                }
            }
        });
        let layout = Layout::from_json(&document.to_string()).expect("it reads");
        let question = layout.table("Question").expect("Question");
        assert_eq!(
            question.audit,
            [Column::new("createdBy", "created_by", "Identity.UUID")]
        );
        assert_eq!(serde_json::to_value(&layout).expect("it writes"), document);
        let mut without = document;
        without["types"]["Question"]
            .as_object_mut()
            .expect("a table")
            .remove("audit");
        let layout = Layout::from_json(&without.to_string()).expect("it reads");
        assert!(layout.table("Question").expect("Question").audit.is_empty());
        assert_eq!(serde_json::to_value(&layout).expect("it writes"), without);
    }

    /// The document behaviorlayout writes for fixture-workflow-principals-db,
    /// as its test holds it, reads: Question's createdBy among its audit
    /// fields, a UUID, after its own fields, and among its spec's fields,
    /// which a Workflow transition's by names (D104).
    #[test]
    fn the_generators_document_of_a_table_with_created_by_reads_its_audit_field() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join(
            "../../../../internal/generator/behaviorlayout/testdata/fixture-workflow-principals-db.layout.json",
        );
        let text = std::fs::read_to_string(&path)
            .unwrap_or_else(|error| panic!("{}: {error}", path.display()));
        let layout = Layout::from_json(&text).expect("it reads");
        let question = layout.table("Question").expect("Question");
        let audit: Vec<(&str, &str)> = question
            .audit
            .iter()
            .map(|column| (column.field.as_str(), column.type_name.as_str()))
            .collect();
        assert_eq!(audit, [("createdBy", "Identity.UUID")]);
        assert!(question
            .own
            .iter()
            .all(|column| column.field != "createdBy"));
        assert_eq!(
            question
                .spec
                .field("createdBy")
                .map(|field| field.type_name.as_str()),
            Some("Identity.UUID")
        );
    }

    /// A table whose behaviors emit events (D104): its event queue's
    /// columns read as the generator writes them, and write back so; a
    /// table without one writes none.
    #[test]
    fn a_tables_event_queue_reads_as_the_generator_writes_it() {
        let document = json!({
            "types": {
                "Problem": {
                    "type": "Problem",
                    "table": "problem",
                    "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                    "version": "_version",
                    "own": [{"field": "title", "column": "title", "type": "string"}],
                    "uses": [],
                    "events": {"queue": "ProblemEvent", "table": "problem_event_queue", "rowKey": "row_key", "use": "use_id", "kind": "kind", "at": "at", "payload": "payload"},
                    "spec": {"name": "Problem", "uses": []}
                }
            }
        });
        let layout = Layout::from_json(&document.to_string()).expect("it reads");
        let problem = layout.table("Problem").expect("Problem");
        assert_eq!(
            problem.events,
            Some(Events {
                queue: "ProblemEvent".into(),
                table: "problem_event_queue".into(),
                row_key: "row_key".into(),
                use_id: "use_id".into(),
                kind: "kind".into(),
                at: "at".into(),
                payload: "payload".into(),
            })
        );
        assert_eq!(serde_json::to_value(&layout).expect("it writes"), document);
        let mut without = document;
        without["types"]["Problem"]
            .as_object_mut()
            .expect("a table")
            .remove("events");
        let layout = Layout::from_json(&without.to_string()).expect("it reads");
        assert!(layout.table("Problem").expect("Problem").events.is_none());
        assert_eq!(serde_json::to_value(&layout).expect("it writes"), without);
    }

    /// The document behaviorlayout writes for fixture-pool-db, as its test
    /// holds it, reads (D104): Pool's operations of a row, then pick, of the
    /// table as a whole, beside Budget's of a row, and Account's deadline
    /// and event queues; and it writes back as it was, `table` written for
    /// an operation of the table alone.
    #[test]
    fn the_generators_document_of_a_pool_reads_its_operation_of_the_table() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join(
            "../../../../internal/generator/behaviorlayout/testdata/fixture-pool-db.layout.json",
        );
        let text = std::fs::read_to_string(&path)
            .unwrap_or_else(|error| panic!("{}: {error}", path.display()));
        let layout = Layout::from_json(&text).expect("it reads");
        let account = layout.table("Account").expect("Account");
        let pool = account
            .uses
            .iter()
            .find(|used| used.behavior == "Pool")
            .expect("its Pool");
        assert_eq!(
            pool.operations,
            [
                Operation::new("markOut", true),
                Operation::new("reportRoom", true),
                Operation::of_table("pick", false).answering("member"),
            ]
        );
        let budget = account
            .uses
            .iter()
            .find(|used| used.behavior == "Budget")
            .expect("its Budget");
        assert!(budget.operations.iter().all(|operation| !operation.table));
        assert!(account.deadlines.is_some() && account.events.is_some());
        let written = serde_json::to_value(&layout).expect("it writes");
        let read: serde_json::Value = serde_json::from_str(&text).expect("JSON");
        assert_eq!(written, read);
    }

    /// The document behaviorlayout writes for fixture-timers-db, as its
    /// test holds it, reads: each table's Timers sub-table and its queue
    /// (D103).
    #[test]
    fn the_generators_document_of_a_timers_database_reads() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join(
            "../../../../internal/generator/behaviorlayout/testdata/fixture-timers-db.layout.json",
        );
        let text = std::fs::read_to_string(&path)
            .unwrap_or_else(|error| panic!("{}: {error}", path.display()));
        let layout = Layout::from_json(&text).expect("it reads");
        for (type_name, table) in [("Ticket", "ticket"), ("Invoice", "invoice")] {
            let row = layout.table(type_name).expect("the table");
            let timers = row
                .uses
                .iter()
                .find(|used| used.behavior == "Timers")
                .expect("its Timers");
            assert_eq!((timers.member(), timers.anchor()), ("timers", None));
            let deadlines = timers.table("deadlines").expect("its deadlines");
            assert_eq!(deadlines.table, format!("{table}_timers_deadlines"));
            assert_eq!(deadlines.row, format!("{table}_id"));
            assert_eq!(
                row.deadlines.as_ref().map(|queue| queue.table.as_str()),
                Some(format!("{table}_deadline_queue").as_str())
            );
        }
    }
}
