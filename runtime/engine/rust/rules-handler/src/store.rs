//! The development layout (D117) as the handler names it: what it asks a
//! store to read ([`StoreRead`]), what the store answers ([`StoreAnswer`]),
//! and the writes of one unit it returns for the store to apply whole
//! ([`Unit`], [`StoreWrite`]).
//!
//! The layout is fixed, so a publish writes rows and never a table: each
//! type's versions (its schema documents), its rows (an id, a version, the
//! row's own fields as one JSON object and its uses' owned fields as
//! another), one shared sub-table per behavior keyed by type and id, the
//! rows of the uses' shared tables keyed by type, use, table and key, each
//! with a version of its own (D103's step 4), the armed deadlines, the
//! event queue and the change queue. Every name here
//! is the type's, as a table's would be: a store keys its rows by the type
//! a schema document defines.
//!
//! A store answers each read from the state its transaction sees. The
//! handler asks coarsely (every row of a type, every row of a sub-table)
//! and answers the core's reads, a list's filters and a publish's checks
//! from them itself, so a store learns no rule: development mode promises
//! a table's answers and not a table's speed. A store over each type's own
//! table (runtime mode, D117) answers a list's page, a unique key's holders
//! and the rows a delete reaches in queries of its own instead, when its
//! handler reads by [`Reading::Queries`].

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use superschematic_rules::{
    Condition, Cursor, DeadlineRef, IndexedReads, Refusal, RowChange, SharedRow, SharedRowChange,
    SubRow, SubRowChange, SubRowsPage,
};

use crate::filter::Sort;

/// How a handler asks a store for what a list, a unique field and a
/// relation's delete read (D117).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Reading {
    /// Every row of the type, which the handler filters, sorts, pages and
    /// checks itself, so the store learns no rule: development mode.
    #[default]
    Rows,
    /// The page a list answers, a unique key's holders and the rows a
    /// delete reaches, each of which the store answers in a query of its
    /// own ([`StoreRead::Page`], [`StoreRead::Holders`],
    /// [`StoreRead::Reached`]): runtime mode, over each type's table, its
    /// columns and its indexes. Each answer is the one the handler makes
    /// from every row by [`Reading::Rows`].
    Queries,
}

/// What the handler asks a store to read.
#[derive(Clone, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(
    tag = "kind",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum StoreRead {
    /// Every type's live version: its last published one
    /// ([`StoreAnswer::Live`]).
    Live,
    /// A type's version defined and not published yet
    /// ([`StoreAnswer::Draft`]).
    Draft {
        #[serde(rename = "type")]
        type_name: String,
    },
    /// One row of a type by its id ([`StoreAnswer::Row`]).
    Row {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
    },
    /// One row of a type that a delete kept, by its id
    /// ([`StoreAnswer::Row`], #1360): none for a live row and for a type
    /// whose rows a delete removes. Asked by [`Reading::Queries`] alone: a
    /// store that reads rows removes what a delete deletes.
    Deleted {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
    },
    /// Every row of a type, in id order by code point
    /// ([`StoreAnswer::Rows`]).
    Rows {
        #[serde(rename = "type")]
        type_name: String,
    },
    /// The rows of one sub-table of one use on one row, in key order by
    /// code point ([`StoreAnswer::SubRows`]), or the page of them the core
    /// asks for (#1360), with the members of
    /// [`superschematic_rules::ReadRequest::SubRows`]. The core makes the
    /// page of what it is answered, so a store may answer more: one that
    /// knows no page answers every row, and one that leaves a test of
    /// `where` out leaves `limit` out with it ([`StoreRead::sub_rows_page`]).
    SubRows {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        table: String,
        #[serde(rename = "where", default, skip_serializing_if = "Option::is_none")]
        condition: Option<Condition>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        #[serde(default, skip_serializing_if = "is_false")]
        descending: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        limit: Option<usize>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        without: Vec<String>,
    },
    /// The rows of one sub-table of one use on every row of a type, in id
    /// and then key order by code point ([`StoreAnswer::TableSubRows`]).
    TableSubRows {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        table: String,
    },
    /// The row of a key of a use's shared table, kept for the type's table
    /// as a whole rather than per row (D103's step 4), with its version
    /// ([`StoreAnswer::SharedRow`]).
    SharedRow {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        table: String,
        key: String,
    },
    /// A deadline armed on a row ([`StoreAnswer::Armed`]).
    Armed {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        name: String,
    },
    /// One page of a list ([`StoreAnswer::Rows`]): at most `limit` of the
    /// rows of a type a filter keeps, in a sort's order, after a cursor,
    /// as [`crate::filter`] answers them over every row: a field with no
    /// value last in either direction, the key breaking ties. Asked by
    /// [`Reading::Queries`] alone.
    Page {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        filter: Value,
        #[serde(default)]
        sort: Vec<Sort>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        cursor: Option<String>,
        limit: usize,
        /// Who reads: the rows its audience admits, and no other, of the
        /// type and of each type the read's filter reaches (D156).
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
        /// The rows a delete kept, in place of the live ones (#1360). A row
        /// a Tree's delete took along with another is not among them: the
        /// row it went with is.
        #[serde(default, skip_serializing_if = "is_false")]
        deleted: bool,
    },
    /// The rows of a type whose own fields hold every one of the values,
    /// each compared as a unique index compares it: a unique key's
    /// holders, at most two ([`StoreAnswer::Rows`]). For a partial unique
    /// index, `predicate` holds its raw SQL `WHERE` predicate and `row`
    /// holds the candidate row's own fields. Asked by [`Reading::Queries`]
    /// alone.
    Holders {
        #[serde(rename = "type")]
        type_name: String,
        values: Map<String, Value>,
        #[serde(rename = "where", default, skip_serializing_if = "Option::is_none")]
        predicate: Option<String>,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        row: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
    /// The rows of a referring type that a delete of a row of `target`
    /// reaches through one relation, `member`: the ones whose member holds
    /// the row's key, as the store's own delete of the row reaches them
    /// through its foreign key, and none when that delete is a soft
    /// delete, which fires no foreign key ([`StoreAnswer::Rows`]). Asked
    /// by [`Reading::Queries`] alone.
    Reached {
        #[serde(rename = "type")]
        type_name: String,
        member: String,
        target: String,
        id: String,
    },
    /// One page of the rows of a type whose own field `field` holds the key
    /// `key`, in key order after `after`, at most `limit`
    /// ([`StoreAnswer::Rows`]). Asked by [`Reading::Queries`] alone for
    /// `ReadRequest::Linked`.
    Linked {
        #[serde(rename = "type")]
        type_name: String,
        field: String,
        key: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
    /// One page of the rows of a type whose use `use_id`'s owned field
    /// `field` holds `value`, in key order after `after`, at most `limit`
    /// ([`StoreAnswer::Rows`]). Asked by [`Reading::Queries`] alone for
    /// `ReadRequest::Holding`.
    Holding {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        field: String,
        value: Value,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
    /// One page of the rows of a type whose own fields match every
    /// `(field, value)` entry in `equal`, in key order after `after`, at
    /// most `limit` ([`StoreAnswer::Rows`]). Asked by [`Reading::Queries`]
    /// alone for `ReadRequest::Rows`, `ReadRequest::RowsAsCaller` and
    /// `ReadRequest::HasRows`.
    Matching {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        equal: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
    /// The live rows above the row `key` by the own field that holds the key
    /// of another row of the type, nearest first, at most `depth` of them
    /// ([`StoreAnswer::Walked`], #1360), those `reader` may read. The filter
    /// is the answer's and never the walk's. Asked by [`Reading::Queries`]
    /// alone for `ReadRequest::Above`.
    Above {
        #[serde(rename = "type")]
        type_name: String,
        field: String,
        key: String,
        depth: u32,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
    /// One page of the rows below the row `key`, at most `depth` levels
    /// down, by distance and then key, after `after`, at most `limit`
    /// ([`StoreAnswer::Walked`], #1360): the live rows reached through live
    /// rows, or with `deleted` the rows a delete kept, reached through such
    /// rows; those `reader` may read, or with `write` may write. Asked by
    /// [`Reading::Queries`] alone for `ReadRequest::Below`.
    Below {
        #[serde(rename = "type")]
        type_name: String,
        field: String,
        key: String,
        depth: u32,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<Cursor>,
        limit: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
        #[serde(default, skip_serializing_if = "is_false")]
        write: bool,
        #[serde(default, skip_serializing_if = "is_false")]
        deleted: bool,
    },
    /// The row of a type next before or after `value` in the order of its
    /// use `use_id`'s owned field `field` ([`StoreAnswer::Rows`], one row
    /// or none, #1316): among the live rows whose own fields match every
    /// entry of `equal` and whose key is none of `except`, the one whose
    /// field holds the nearest value strictly on `side`, and of rows that
    /// hold one value the one whose key comes first. Asked by
    /// [`Reading::Queries`] alone for `ReadRequest::Neighbor`, of a store
    /// that reads it by the field's index.
    Neighbor {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        field: String,
        #[serde(default)]
        equal: Map<String, Value>,
        value: Value,
        side: superschematic_rules::Side,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        except: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
    /// One page of an aggregate's groups ([`StoreAnswer::Groups`]): at
    /// most `limit` of the groups of the rows of a type a filter keeps,
    /// in their keys' order, after a cursor, each with its measures, as
    /// [`crate::aggregate`] folds them from every row (#1318). Asked by
    /// [`Reading::Queries`] alone.
    #[serde(rename_all = "camelCase")]
    Groups {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        filter: Value,
        #[serde(default)]
        group_by: Vec<crate::aggregate::GroupBy>,
        #[serde(default)]
        measures: Vec<crate::aggregate::Measure>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        time_zone: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        cursor: Option<String>,
        limit: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reader: Option<crate::audience::Reader>,
    },
}

impl StoreRead {
    /// Every row of one sub-table of one use on one row.
    pub fn sub_rows(
        type_name: impl Into<String>,
        id: impl Into<String>,
        use_id: impl Into<String>,
        table: impl Into<String>,
    ) -> Self {
        StoreRead::SubRows {
            type_name: type_name.into(),
            id: id.into(),
            use_id: use_id.into(),
            table: table.into(),
            condition: None,
            after: None,
            descending: false,
            limit: None,
            without: Vec::new(),
        }
    }

    /// The page a store that judges no condition answers a
    /// [`StoreRead::SubRows`] with (#1360): the one asked for, without its
    /// condition and, when it has one, without its limit, since rows that do
    /// not meet it would take the places of rows that do. Every row for
    /// another read.
    pub fn sub_rows_page(&self) -> SubRowsPage {
        let StoreRead::SubRows {
            condition,
            after,
            descending,
            limit,
            without,
            ..
        } = self
        else {
            return SubRowsPage::new();
        };
        SubRowsPage {
            condition: None,
            after: after.clone(),
            descending: *descending,
            limit: limit.filter(|_| condition.is_none()),
            without: without.clone(),
        }
    }
}

#[allow(clippy::trivially_copy_pass_by_ref)]
fn is_false(flag: &bool) -> bool {
    !*flag
}

/// A store's answer to one read, of the variant the read asks for.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum StoreAnswer {
    Live(Vec<Version>),
    Draft(Option<Draft>),
    Row(Option<StoredRow>),
    Rows(Vec<StoredRow>),
    SubRows(Vec<SubRow>),
    TableSubRows(Vec<HeldSubRow>),
    SharedRow(Option<SharedRow>),
    Armed(Option<Armed>),
    Groups(Vec<crate::aggregate::Group>),
    Walked(Vec<WalkedRow>),
}

/// A row a walk of a type's rows reached, with its distance from the row the
/// walk started at: 1 for a parent or a child (#1360).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WalkedRow {
    pub depth: u32,
    pub row: StoredRow,
}

/// A published version of a type: its number, from 1, and the schema
/// document it was published from.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Version {
    #[serde(rename = "type")]
    pub type_name: String,
    pub version: i64,
    pub document: std::sync::Arc<Value>,
    /// The service that defines the type, when it is another than the one
    /// the store publishes (#1325): the types' relations and references
    /// reach its rows, and no request is of one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub borrowed: Option<String>,
    /// What the lists of its rows' audience mean, where that service has
    /// changed it since the document was written.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub audience: Option<crate::audience::Moved>,
}

/// A type's version defined and not published yet.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Draft {
    #[serde(rename = "type")]
    pub type_name: String,
    pub document: Value,
}

/// One row as a store keeps it: its id, the version its writes are held
/// to (1 at the create, one more with each write), its own fields as one
/// JSON object (`data`) and its uses' owned fields by use id and declared
/// name (`owned`), a field with no value absent.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct StoredRow {
    pub id: String,
    pub version: i64,
    #[serde(default)]
    pub data: Map<String, Value>,
    #[serde(default)]
    pub owned: BTreeMap<String, Map<String, Value>>,
}

/// A sub-table row with the id of the row it belongs to.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HeldSubRow {
    pub id: String,
    pub row: SubRow,
}

/// When an armed deadline falls due, in epoch milliseconds, and what it was
/// armed with.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Armed {
    pub at: i64,
    #[serde(default)]
    pub payload: Value,
}

/// One write of a unit. A store applies a unit's writes in order, all of
/// them or none.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "write",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum StoreWrite {
    /// Keeps a type's draft, replacing one kept before.
    PutDraft {
        #[serde(rename = "type")]
        type_name: String,
        document: Value,
    },
    /// Keeps a type's next version, which is live from the unit's commit,
    /// and drops its draft. Moved when the type's live version is not
    /// `version - 1` (0 for none).
    PutVersion {
        #[serde(rename = "type")]
        type_name: String,
        version: i64,
        document: Value,
    },
    /// A new row at version 1. Refused as `conflict` when the type holds a
    /// row of the id.
    Insert {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        data: Map<String, Value>,
        owned: BTreeMap<String, Map<String, Value>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        by: Option<String>,
    },
    /// A row's own and owned fields, whole, with its version moved on by
    /// one. Moved when the row is not at `expected`.
    Update {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        expected: i64,
        data: Map<String, Value>,
        owned: BTreeMap<String, Map<String, Value>>,
    },
    /// A row's own and owned fields, whole, its version kept: a publish's
    /// rewrite of a row it keeps, as a table's DDL drops a column without
    /// moving a row's version. Moved when the row is gone.
    Rewrite {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        data: Map<String, Value>,
        owned: BTreeMap<String, Map<String, Value>>,
    },
    /// A row's delete, its sub-table rows and deadlines with it. Moved when
    /// the row is gone, or not at `expected` when one is given. A store that
    /// keeps a deleted row keeps its sub-table rows too, and sets `owned` on
    /// it, a null clearing a field (#1360); one that removes it has no row to
    /// set them on.
    Delete {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected: Option<i64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        by: Option<String>,
        #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
        owned: BTreeMap<String, Map<String, Value>>,
    },
    /// Brings back a row a delete kept (#1360): its own and owned fields,
    /// whole, live again and its version moved on by one. Moved when the
    /// store keeps no deleted row of the id at `expected`. Asked of a store
    /// that keeps one alone.
    Restore {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        expected: i64,
        data: Map<String, Value>,
        owned: BTreeMap<String, Map<String, Value>>,
    },
    /// Removes a row a delete kept, for good, its sub-table rows and its
    /// deadlines with it (#1360). Moved when the store keeps no deleted row
    /// of the id at `expected`. Asked of a store that keeps one alone.
    Purge {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        expected: i64,
    },
    /// A row a change command found gone (D103): its deadlines and its
    /// sub-table rows go, unless a row of the id is there again. A store
    /// that keeps the deleted row keeps its sub-table rows and the deadlines
    /// `keeps` names, which purge it (#1360).
    Gone {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        keeps: Vec<DeadlineRef>,
    },
    /// A write of one sub-table row in its behavior's shared sub-table: an
    /// insert (moved when the key is held), an update that sets the values
    /// given, a null clearing one (moved when the key is not held), or a
    /// delete (moved when the key is not held).
    SubRow {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        behavior: String,
        use_id: String,
        table: String,
        key: String,
        change: SubRowChange,
    },
    /// A write of one row of a use's shared table (D103's step 4): an
    /// insert at version 1 (moved when the key is held), or an update that
    /// sets the values given, a null clearing one, and moves the version on
    /// by one (moved when the row is not at the version it expects). A
    /// handler puts these first in its unit.
    SharedRow {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        table: String,
        key: String,
        change: SharedRowChange,
    },
    /// Every sub-table row of one use of a type, in its behavior's shared
    /// sub-table, and every row of the use's shared tables: what a publish
    /// that removes the use drops.
    DropUse {
        #[serde(rename = "type")]
        type_name: String,
        behavior: String,
        use_id: String,
    },
    /// Arms a deadline, replacing its arming.
    Arm {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        name: String,
        at: i64,
        payload: Value,
    },
    /// Clears a deadline.
    Clear {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        name: String,
    },
    /// Clears every deadline of one use of a type: what a publish that
    /// removes the use drops.
    ClearUse {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
    },
    /// Spends the arming a deadline command ran on. Moved when the deadline
    /// is not armed at `at`.
    Spend {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        name: String,
        at: i64,
    },
    /// Holds a fire a guard vetoed back: the deadline stays armed at its
    /// time and falls due again at `due`, a minute on (D103's release).
    Release {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        name: String,
        due: i64,
    },
    /// An event a behavior emitted about a row (D104), at the command's
    /// time, to the event queue.
    Event {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        use_id: String,
        kind: String,
        at: i64,
        payload: Value,
    },
    /// A write of a row whose writes a behavior hears, to the change queue
    /// (D103), which the host runs as a change command after the commit.
    Change {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        change: RowChange,
    },
    /// Spends a message of the change queue a change command ran, by the
    /// number the queue gave it. Moved when the queue holds none of it.
    Dequeue { seq: i64 },
}

impl StoreWrite {
    /// The type the write is of; `None` for one a queue's number names.
    pub fn type_name(&self) -> Option<&str> {
        match self {
            StoreWrite::PutDraft { type_name, .. }
            | StoreWrite::PutVersion { type_name, .. }
            | StoreWrite::Insert { type_name, .. }
            | StoreWrite::Update { type_name, .. }
            | StoreWrite::Rewrite { type_name, .. }
            | StoreWrite::Delete { type_name, .. }
            | StoreWrite::Restore { type_name, .. }
            | StoreWrite::Purge { type_name, .. }
            | StoreWrite::Gone { type_name, .. }
            | StoreWrite::SubRow { type_name, .. }
            | StoreWrite::SharedRow { type_name, .. }
            | StoreWrite::DropUse { type_name, .. }
            | StoreWrite::Arm { type_name, .. }
            | StoreWrite::Clear { type_name, .. }
            | StoreWrite::ClearUse { type_name, .. }
            | StoreWrite::Spend { type_name, .. }
            | StoreWrite::Release { type_name, .. }
            | StoreWrite::Event { type_name, .. }
            | StoreWrite::Change { type_name, .. } => Some(type_name),
            StoreWrite::Dequeue { .. } => None,
        }
    }
}

/// The writes a store applies as one unit, in order, all of them or none,
/// and the signals the host publishes once they commit (D77's primitive 2):
/// stored nowhere, dropped with a rollback. Absent in JSON when there are
/// none.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Unit {
    #[serde(default)]
    pub writes: Vec<StoreWrite>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub signals: Vec<crate::signals::HostSignal>,
    /// The rows of the response whose kept fields the store resolves as it
    /// writes them, which the host reads again once the unit applied
    /// ([`Fresh`]).
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub fresh: Vec<Fresh>,
}

/// A row a unit writes that its response shows, some of whose fields the
/// database sets at the write (an audience's resolved columns, which a
/// trigger keeps): the host reads the row once the unit applied and puts
/// each field's value in the response, at the row's pointer.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Fresh {
    #[serde(rename = "type")]
    pub type_name: String,
    pub id: String,
    /// The JSON pointer of the row in the response.
    #[serde(default)]
    pub at: String,
    pub fields: Vec<String>,
}

impl Fresh {
    /// Puts the stored row's fields in a response, a field with no value
    /// absent, as a read of the row gives them.
    pub fn put(&self, response: &mut Value, row: Option<&StoredRow>) {
        let (Some(row), Some(Value::Object(shown))) = (row, response.pointer_mut(&self.at)) else {
            return;
        };
        // A trigger that sets them on SQLite is a write of its own, which
        // moves the row's version on.
        let version = shown
            .shift_remove("_version")
            .map(|_| Value::from(row.version));
        for name in &self.fields {
            match row.data.get(name).filter(|value| !value.is_null()) {
                Some(value) => {
                    shown.insert(name.clone(), value.clone());
                }
                None => {
                    shown.shift_remove(name);
                }
            }
        }
        // The version stays last, as a response writes it.
        if let Some(version) = version {
            shown.insert("_version".to_owned(), version);
        }
    }
}

impl Unit {
    /// A unit of writes, which sends no signal.
    pub fn of(writes: Vec<StoreWrite>) -> Self {
        Unit {
            writes,
            ..Unit::default()
        }
    }

    /// Whether the unit writes nothing; it may still send signals, which a
    /// store does not apply.
    pub fn is_empty(&self) -> bool {
        self.writes.is_empty()
    }
}

/// What a store answered so far for one request, each read with its
/// answer. A host starts a request with none and starts again with none
/// when it runs the request again from fresh state.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct StoreAnswers {
    #[serde(default)]
    pub reads: IndexedReads<(StoreRead, StoreAnswer)>,
}

impl StoreAnswers {
    pub fn new() -> Self {
        Self::default()
    }

    /// Records an answer, replacing one recorded for the same read.
    pub fn answer(&mut self, read: StoreRead, answer: StoreAnswer) {
        self.reads.record(read, answer);
    }

    /// The answer to a read; `None` when the store gave none.
    pub fn get(&self, read: &StoreRead) -> Option<&StoreAnswer> {
        self.reads.answer_to(read)
    }

    /// Forgets every answer, for a run again from fresh state.
    pub fn clear(&mut self) {
        self.reads.clear();
    }
}

/// A deadline that fell due, as a host's runner reads it from the store:
/// its row, its use and name, the time it was armed to fall due at, and its
/// payload.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DueDeadline {
    #[serde(rename = "type")]
    pub type_name: String,
    pub id: String,
    pub use_id: String,
    pub name: String,
    pub at: i64,
    #[serde(default)]
    pub payload: Value,
}

/// A message of the change queue, as a host's runner reads it: the number
/// the queue gave it, its row, and the write.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueuedChange {
    pub seq: i64,
    #[serde(rename = "type")]
    pub type_name: String,
    pub id: String,
    pub change: RowChange,
}

/// An event of the event queue (D104), as a host reads it: the number the
/// queue gave it, its row, the use that emitted it, its kind, the time of
/// the command that emitted it and its payload.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueuedEvent {
    pub seq: i64,
    #[serde(rename = "type")]
    pub type_name: String,
    pub id: String,
    pub use_id: String,
    pub kind: String,
    pub at: i64,
    #[serde(default)]
    pub payload: Value,
}

/// What a store does for a host that drives the handler in one process
/// ([`crate::serve`]): each request in one transaction, which holds the
/// store's one writer from its start, so every lock a behavior asks for is
/// held from the request's start too, and the unit's fences hold against
/// any other writer.
pub trait Store {
    /// The active namespace this store currently serves. Defaults to
    /// [`crate::access::DEFAULT_NAMESPACE`] for single-namespace stores.
    fn namespace(&self) -> &str {
        crate::access::DEFAULT_NAMESPACE
    }
    /// Selects the active namespace for subsequent reads, writes, and queue
    /// operations. Defaults to a no-op for single-namespace stores.
    fn set_namespace(&mut self, _namespace: &str) {}
    /// The namespaces that currently hold state in this store. Defaults to
    /// the active namespace for single-namespace stores.
    fn namespaces(&mut self) -> Result<Vec<String>, Refusal> {
        Ok(vec![self.namespace().to_owned()])
    }
    /// The deadlines due at a time, earliest first: what the runner runs.
    fn due(&mut self, now: i64) -> Result<Vec<DueDeadline>, Refusal>;
    /// The change queue's messages, first in first out.
    fn queued(&mut self) -> Result<Vec<QueuedChange>, Refusal>;
    /// The first changes in the same order as queued. Implementations
    /// backed by a database can limit each read to the current turn.
    fn queued_batch(&mut self, limit: usize) -> Result<Vec<QueuedChange>, Refusal> {
        let mut batch = self.queued()?;
        batch.truncate(limit);
        Ok(batch)
    }
    /// The event queue's messages after a number, in the order written:
    /// what an event stream reads.
    fn events(&mut self, after: i64) -> Result<Vec<QueuedEvent>, Refusal>;
    /// Begins the request's transaction.
    fn begin(&mut self) -> Result<(), Refusal>;
    /// Commits it.
    fn commit(&mut self) -> Result<(), Refusal>;
    /// Rolls it back.
    fn rollback(&mut self) -> Result<(), Refusal>;
    /// Answers one read in the transaction.
    fn read(&mut self, read: &StoreRead) -> Result<StoreAnswer, Refusal>;
    /// Answers a round of reads for a list page in this transaction. A
    /// store may batch them, but must give the same answers as individual
    /// reads. The host handles the live versions separately.
    fn read_page(
        &mut self,
        reads: Vec<StoreRead>,
        answers: &mut StoreAnswers,
    ) -> Result<(), Refusal> {
        for read in reads {
            let answer = self.read(&read)?;
            answers.answer(read, answer);
        }
        Ok(())
    }
    /// A cached answer to `StoreRead::Live` for the active transaction.
    /// Only called when the handler requests the live versions. A store
    /// that does not track its snapshot leaves this to the host loop.
    fn prepared_live(&self, _handler: &crate::Handler<'_>) -> Option<crate::PreparedLive> {
        None
    }
    /// Applies a unit in the transaction: true when every write applied,
    /// false, with none applied, when a fence did not hold (a row moved),
    /// and a refusal, with none applied, when the unit cannot apply as it
    /// stands (a row of the id exists).
    fn apply(&mut self, unit: &Unit) -> Result<bool, Refusal>;
    /// Whether what the store read of its types as the request began still
    /// says what their rows mean: false where it does not, and the request
    /// runs again as one whose rows moved does. A store whose transaction
    /// holds its types still, any but one that reads another service's
    /// tables (#1325), has nothing to ask.
    fn stands(&mut self) -> Result<bool, Refusal> {
        Ok(true)
    }
}

/// The refusal of a store that removes what a delete deletes, development
/// mode's, of a write of a deleted row (#1360).
pub fn unkept(write: &StoreWrite) -> Refusal {
    Refusal::internal(format!(
        "this store keeps no deleted row, and the handler wrote one: {}",
        serde_json::to_string(write).unwrap_or_default()
    ))
}

/// The refusal of a store that reads rows, development mode's, of a query
/// read only a handler that reads by [`Reading::Queries`] asks.
pub fn unqueried(read: &StoreRead) -> Refusal {
    Refusal::internal(format!(
        "this store answers every row of a type and no query of its own, and the handler asked {}: serve it with Reading::Rows",
        serde_json::to_string(read).unwrap_or_default()
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn store_answers_preserve_wire_order_and_reindex_direct_edits() {
        let row = |id: usize| StoreRead::Row {
            type_name: "Order".into(),
            id: id.to_string(),
        };
        let mut answers = StoreAnswers::new();
        for i in 0..32 {
            answers.answer(row(i), StoreAnswer::Row(None));
        }
        let found = StoreAnswer::Row(Some(StoredRow {
            id: "0".into(),
            ..StoredRow::default()
        }));
        answers.reads.push((row(0), found.clone()));
        assert_eq!(answers.get(&row(0)), Some(&StoreAnswer::Row(None)));
        let wire = serde_json::to_value(&answers).unwrap();
        assert!(wire["reads"][0].is_array());
        let mut decoded: StoreAnswers = serde_json::from_value(wire.clone()).unwrap();
        assert_eq!(decoded, answers.clone());
        assert_eq!(decoded.get(&row(0)), Some(&StoreAnswer::Row(None)));
        assert_eq!(serde_json::to_value(&decoded).unwrap(), wire);
        decoded.answer(row(0), found.clone());
        assert_eq!(decoded.reads[0].1, found);
        assert_eq!(decoded.reads.len(), 33);
        for (read, _) in &mut decoded.reads {
            if *read == row(0) {
                *read = row(42);
            }
        }
        assert_eq!(decoded.get(&row(0)), None);
        assert_eq!(decoded.get(&row(42)), Some(&found));
        decoded.clear();
        assert_eq!(decoded.get(&row(42)), None);
    }
}
