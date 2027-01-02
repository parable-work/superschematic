//! The read exchange (D103): the core asks for what it reads, the host
//! answers, and the core runs again from the top with every answer it has
//! so far. The core is a pure function of a type, a command and the
//! answers, so running again is how it resumes, and the same answers give
//! the same step. Before the reads a rule across rows decides on (the last
//! unit of stock, two bookings of one room), the core asks for the lock
//! keys that serialize them, and the host takes each before it answers.
//!
//! Each answer records how many locks the host held when it made the read
//! ([`Answered::held`]), and the core decides on no answer made before the
//! latest lock: it asks for the read again, so every read a rule across
//! rows decides on is made under its locks whatever the host does with the
//! answers it gave before. A host only appends: [`Answers::answer`] and
//! [`Answers::hold`] keep the count, and a host that writes the answers as
//! JSON writes `held` with each.
//!
//! A request names logical targets only: a type by its name, a row by its
//! key, a behavior's fields by use id, a sub-table by its row, its use's id
//! and its declared name. The host maps them onto its layout, as it maps a
//! change set.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use crate::indexed::IndexedReads;
use crate::spec::TypeSpec;

/// What the core asks the host to read. The list grows as behaviors need
/// more (a sub-table's rows by a condition, #588, and their count, #587),
/// so a host matches it with a fallback arm.
#[derive(Clone, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(
    tag = "kind",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
#[non_exhaustive]
pub enum ReadRequest {
    /// One row of a type by its key: its own fields, its uses' owned
    /// fields and its version ([`Answer::Row`]). When `as_caller` is true
    /// (a row a command's caller names, such as a Comments ref block's),
    /// the host answers the row when the command's caller may read it by
    /// its table's `@audience` and row access rules, and none otherwise, as
    /// it answers a key no row holds; when false (a rule's own read), the
    /// row whoever the caller is. With `write` beside `as_caller` (#1360),
    /// the row only when the caller may WRITE it, by the audience's edit
    /// level and its grants: what a move into a row asks of it. `write`
    /// without `as_caller` asks nothing, and the core refuses it as a
    /// behavior's defect. With `deleted` (#1360), the row only when it is
    /// soft-deleted, in place of only when it is live: what a restore and a
    /// purge read; none on a table with no soft delete.
    Row {
        #[serde(rename = "type")]
        type_name: String,
        key: String,
        #[serde(default, skip_serializing_if = "is_false")]
        as_caller: bool,
        #[serde(default, skip_serializing_if = "is_false")]
        write: bool,
        #[serde(default, skip_serializing_if = "is_false")]
        deleted: bool,
    },
    /// Whether a type has any rows ([`Answer::HasRows`]): what a config
    /// change that would strand a row's state reads.
    HasRows {
        #[serde(rename = "type")]
        type_name: String,
    },
    /// The live version of a type, its uses and their configs
    /// ([`Answer::Spec`]): what a call on another type's row binds, and
    /// what a behavior that reads another type's config reads.
    Spec {
        #[serde(rename = "type")]
        type_name: String,
    },
    /// The rows of one sub-table of one use on one row
    /// ([`Answer::SubRows`]), each by its key, in key order (by code
    /// point): what a behavior that keeps state in a sub-table reads of
    /// its row ([`crate::View::sub_rows`]). With `where`, the rows that meet
    /// a condition alone ([`Condition`], D103: a sub-table's rows by a
    /// condition, #588): what a rule that reads a part of a sub-table reads
    /// (Retries' attempts in its window, [`crate::View::sub_rows_where`]).
    /// The core applies the condition to the rows it is answered too, so a
    /// host may answer more rows than meet it, never fewer.
    ///
    /// A page of them (#1360, [`crate::View::sub_rows_page`]) is the rows
    /// past the key `after` when given, in key order, or against it with
    /// `descending`, at most `limit`; `without` names declared fields whose
    /// values the host neither reads nor sends. The core orders, cuts and
    /// strips what it is answered too, so a host that knows none of the four
    /// answers every row, which is slow and not wrong. A host that leaves a
    /// test of `where` out leaves `limit` out with it: cut at `limit`, rows
    /// that do not meet the test would stand in for rows that do. `where`
    /// never tests a field `without` names, and `limit` is at least 1.
    SubRows {
        #[serde(rename = "type")]
        type_name: String,
        key: String,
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
    /// How many rows of one sub-table of one use on one row meet a
    /// condition, or how many it holds without one ([`Answer::Count`],
    /// #587): what a rule that needs the number of a sub-table's rows and
    /// none of their values reads (Stock's ledger, for its next sequence,
    /// [`crate::View::count_sub_rows`]). Unlike [`ReadRequest::SubRows`]'
    /// rows, the core cannot apply the condition to a number, so a host
    /// counts the rows that meet the whole condition, and refuses a test it
    /// cannot apply as `internal` rather than count more rows than meet it.
    /// A row that does not exist holds none.
    Count {
        #[serde(rename = "type")]
        type_name: String,
        key: String,
        use_id: String,
        table: String,
        #[serde(rename = "where", default, skip_serializing_if = "Option::is_none")]
        condition: Option<Condition>,
    },
    /// The rows of a type whose own field holds a key ([`Answer::Linked`]),
    /// in the key column's order, at most `limit`, after the key `after`
    /// when given: what a rule over the rows that link to a row reads
    /// (Reactions' allTerminal, Rollups). A soft-deletable table's live rows
    /// alone. When `as_caller` is true (a caller-facing read such as
    /// Rollups' view), the host keeps the rows to those the command's caller
    /// may read by the linked table's `@audience` and row access rules; when
    /// false (a guard or Reaction), every live row is returned.
    Linked {
        #[serde(rename = "type")]
        type_name: String,
        field: String,
        key: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
        #[serde(default, skip_serializing_if = "is_false")]
        as_caller: bool,
    },
    /// The rows of a type whose use's owned field holds a value
    /// ([`Answer::Linked`]), in the key column's order, at most `limit`,
    /// after the key `after` when given: what a rule over the rows a
    /// principal holds reads (Presence's releaseLeases over Lease's
    /// holder, D104). The value is compared as the column holds it,
    /// converted as a command's value of the field is. A soft-deletable
    /// table's live rows alone; a type the host does not have answers no
    /// rows.
    Holding {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        field: String,
        value: Value,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
    },
    /// The live rows of a type ([`Answer::Linked`], D104): each own field
    /// `equal` names holding its value (a null: the field holds none), each
    /// row with the rows of the sub-tables `tables` names, in the key
    /// column's order, at most `limit`, after the key `after` when given.
    /// What a rule over a table's rows reads (Ordered's arrange). A
    /// soft-deletable table's live rows alone; a type the host does not
    /// have answers no rows. Equality over own fields is the one rule a
    /// host learns of it: every other the core applies to the rows it is
    /// answered.
    Rows {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        equal: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        tables: Vec<TableRef>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
    },
    /// The rows a [`ReadRequest::Rows`] of the same members asks for, those
    /// the command's caller may read alone, by the table's `@audience` and
    /// row access rules ([`Answer::Linked`], #1260): what an operation of
    /// the table reads to answer its caller one of its rows (Pool's pick).
    /// That caller is the principal the host's reads keep to, and with none
    /// the command's [`crate::Caller`], held as a principal of its subject,
    /// its kind, whom it acts for and its teams is; for a command with
    /// neither, a job's, the read answers every row.
    /// The host keeps the caller's rows before it cuts the page, so a page
    /// is full and `more` tells of a row the caller may read. It is a kind
    /// of its own and not a member of [`ReadRequest::Rows`]: a host that
    /// does not know a kind refuses the command, and one that does not know
    /// a member would answer every row.
    RowsAsCaller {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        equal: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        tables: Vec<TableRef>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
        limit: usize,
    },
    /// The live row of a type next before or after a value, in the order
    /// of a use's owned field ([`Answer::Linked`] of one row or none,
    /// #1316): among the rows whose own fields hold `equal`'s values, as a
    /// [`ReadRequest::Rows`] reads them, whose owned field holds a value
    /// and whose key is none of `except`, the one whose value is nearest
    /// below `value` ([`Side::Before`]) or nearest above it
    /// ([`Side::After`]), never one that holds `value` itself; of rows
    /// that hold one value, the first in the host's key order. Text is ordered
    /// by code point and a number by its value, and a row whose field
    /// holds a value of another kind than `value`'s is none. What a rule
    /// that places a row beside another reads in place of the group
    /// (Ordered's moveBefore and moveAfter). A soft-deletable table's live
    /// rows alone; a type the host does not have answers no row. The core
    /// cannot tell the nearest row from the rows it was not answered, so a
    /// host answers this whole or refuses it as `internal`.
    Neighbor {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        field: String,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        equal: Map<String, Value>,
        value: Value,
        side: Side,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        except: Vec<String>,
    },
    /// The live rows above a row of a type ([`Answer::Linked`], #1360),
    /// not the row itself: `field` is an own field of the type that holds
    /// the key of another row of it (a page's `parentId`), and the walk
    /// takes the row it names, then the row that one names, and so on,
    /// nearest first, at most `depth` rows, each with its distance
    /// ([`KeyedRow::depth`]). It ends at a row whose field holds none and
    /// at a key no live row holds. A cycle runs to `depth`, and a key it
    /// repeats is how the core tells one. With `as_caller`, the rows the
    /// command's caller may read alone: that keeps rows out of the answer
    /// and never out of the walk, so a readable row above a hidden one is
    /// still answered. `more` is false. A type the host does not have
    /// answers no rows. A host answers it with one statement or one walk in
    /// memory, never a request per level.
    Above {
        #[serde(rename = "type")]
        type_name: String,
        field: String,
        key: String,
        depth: u32,
        #[serde(default, skip_serializing_if = "is_false")]
        as_caller: bool,
    },
    /// The live rows below a row of a type ([`Answer::Linked`], #1360),
    /// not the row itself: those whose `field` holds its key, those whose
    /// `field` holds one of theirs, and so on, at most `depth` levels down,
    /// each with its distance ([`KeyedRow::depth`]), by distance and then
    /// key, at most `limit`, after the cursor `after` when given, `more`
    /// when others follow. The walk meets each key once, at its nearest,
    /// and never `key`, so it ends on a cycle. With `deleted`, the
    /// soft-deleted rows alone, each reached through soft-deleted rows, in
    /// place of the live ones; the row itself may be either. `as_caller`
    /// and `write` keep the rows the command's caller may read, or may
    /// write, as [`ReadRequest::Row`]'s do: they keep rows out of the
    /// answer and never out of the walk.
    Below {
        #[serde(rename = "type")]
        type_name: String,
        field: String,
        key: String,
        depth: u32,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<Cursor>,
        limit: usize,
        #[serde(default, skip_serializing_if = "is_false")]
        as_caller: bool,
        #[serde(default, skip_serializing_if = "is_false")]
        write: bool,
        #[serde(default, skip_serializing_if = "is_false")]
        deleted: bool,
    },
    /// One row of a use's shared table by its key ([`Answer::SharedRow`]):
    /// a table its behavior keeps for the type's table as a whole rather
    /// than per row ([`crate::TableDecl::shared`]), by the type, the use's
    /// id, the table's declared name and the row's key. What a rule across
    /// rows reads of the state it keeps for them all (Numbering's count of
    /// a scope).
    SharedRow {
        #[serde(rename = "type")]
        type_name: String,
        use_id: String,
        table: String,
        key: String,
    },
    /// The live versions of the types that compose a behavior and that the
    /// command's caller may read ([`Answer::Specs`], D77's primitive 3), in
    /// name order: what an operation of the namespace as a whole runs over.
    /// The host asks its access policy whether the caller may read each
    /// type, as the engine's `readable()` did, and leaves out one it may
    /// not, so a row of a type the caller may not read never reaches the
    /// operation.
    Composing { behavior: String },
    /// The permissions each subject holds now ([`Answer::Permissions`],
    /// D200): what a rule that reads a permission again at each guard reads
    /// of the subjects who signed earlier (Approvals' recheckPermission). A
    /// person's come from their roles; an Agent's, one of `agents`, from
    /// its agent role (#625), which the host reads from the agents table
    /// and the roles' table. A subject or an Agent the host cannot answer
    /// for is left out of the answer, and the rule holds it to none.
    Permissions {
        subjects: Vec<String>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        agents: Vec<String>,
    },
}

/// Where a page of a [`ReadRequest::Below`] starts (#1360): the distance
/// and the key of the last row before it, in the walk's order, by distance
/// and then key.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Cursor {
    pub depth: u32,
    pub key: String,
}

impl Cursor {
    pub fn new(depth: u32, key: impl Into<String>) -> Self {
        Cursor {
            depth,
            key: key.into(),
        }
    }
}

/// Which rows a [`ReadRequest::Below`] walks and keeps (#1360): the live
/// rows whoever the caller is unless it says otherwise.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Walk {
    /// Only the rows the command's caller may read.
    pub as_caller: bool,
    /// Beside `as_caller`, only the rows the caller may write.
    pub write: bool,
    /// The soft-deleted rows, reached through soft-deleted rows, in place
    /// of the live ones.
    pub deleted: bool,
}

impl Walk {
    /// The live rows the command's caller may read.
    pub fn readable() -> Self {
        Walk {
            as_caller: true,
            ..Walk::default()
        }
    }

    /// The live rows the command's caller may write.
    pub fn writable() -> Self {
        Walk {
            as_caller: true,
            write: true,
            ..Walk::default()
        }
    }

    /// The soft-deleted rows.
    pub fn deleted() -> Self {
        Walk {
            deleted: true,
            ..Walk::default()
        }
    }

    /// The same rows, those that are soft-deleted in place of the live ones.
    pub fn of_deleted(mut self) -> Self {
        self.deleted = true;
        self
    }
}

/// The rows of a sub-table a [`ReadRequest::SubRows`] asks for (#1360):
/// every row, in key order, unless a member says otherwise.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct SubRowsPage {
    /// Only the rows that meet it.
    pub condition: Option<Condition>,
    /// Only the rows past this key, in the order asked.
    pub after: Option<String>,
    /// From the last key to the first, in place of the first to the last.
    pub descending: bool,
    /// At most this many rows.
    pub limit: Option<usize>,
    /// Declared fields whose values the rows leave out: a page of a
    /// history that needs no row's content reads none.
    pub without: Vec<String>,
}

impl SubRowsPage {
    /// Every row, in key order.
    pub fn new() -> Self {
        SubRowsPage::default()
    }

    /// The last `limit` rows by key, the last first.
    pub fn last(limit: usize) -> Self {
        SubRowsPage {
            descending: true,
            limit: Some(limit),
            ..SubRowsPage::default()
        }
    }

    /// The rows that meet a condition alone.
    pub fn meeting(mut self, condition: Condition) -> Self {
        self.condition = Some(condition);
        self
    }

    /// The rows past a key alone, in the order asked.
    pub fn after(mut self, key: impl Into<String>) -> Self {
        self.after = Some(key.into());
        self
    }

    /// The rows without the values of these fields.
    pub fn without(mut self, fields: impl IntoIterator<Item = impl Into<String>>) -> Self {
        self.without = fields.into_iter().map(Into::into).collect();
        self
    }

    /// The page of a table's rows, whose key field is `key`: what the core
    /// makes of every answer, and what a host that holds the rows in memory
    /// answers with. A read in SQL selects, orders and cuts the same way.
    pub fn of(&self, key: Option<&str>, mut rows: Vec<SubRow>) -> Vec<SubRow> {
        rows.retain(|row| {
            self.reaches(&row.key)
                && self
                    .condition
                    .as_ref()
                    .is_none_or(|condition| condition.holds(key, row))
        });
        rows.sort_by(|a, b| {
            if self.descending {
                b.key.cmp(&a.key)
            } else {
                a.key.cmp(&b.key)
            }
        });
        rows.truncate(self.limit.unwrap_or(usize::MAX));
        for field in &self.without {
            for row in &mut rows {
                row.values.shift_remove(field);
            }
        }
        rows
    }

    // reaches is whether a key is past the one the page starts after, in
    // the page's order.
    fn reaches(&self, key: &str) -> bool {
        self.after.as_deref().is_none_or(|after| {
            if self.descending {
                key < after
            } else {
                key > after
            }
        })
    }
}

/// The side of a value a [`ReadRequest::Neighbor`] reads on, in a field's
/// order (#1316).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Side {
    /// The nearest value below.
    Before,
    /// The nearest value above.
    After,
}

/// The one of `rows` a [`ReadRequest::Neighbor`] asks for (#1316), each
/// row given as its key, the value its field holds and what the caller
/// keeps of it: the nearest strictly on `side` of `value`, and of rows
/// that hold one value the one whose key comes first by code point. A host that holds
/// the candidate rows in memory answers with this; one that reads them in
/// SQL orders and bounds them the same way.
pub fn nearest<'a, R>(
    rows: impl IntoIterator<Item = (&'a str, &'a Value, R)>,
    value: &Value,
    side: Side,
) -> Option<R> {
    use std::cmp::Ordering;
    let wanted = match side {
        Side::Before => Ordering::Less,
        Side::After => Ordering::Greater,
    };
    let mut best: Option<(&str, &Value, R)> = None;
    for (key, held, row) in rows {
        if compare_values(held, value) != Some(wanted) {
            continue;
        }
        let nearer = match &best {
            None => true,
            Some((best_key, best_held, _)) => match compare_values(held, best_held) {
                Some(Ordering::Equal) => key < *best_key,
                // Nearer to the value is the other way from the side asked.
                Some(order) => order != wanted,
                None => false,
            },
        };
        if nearer {
            best = Some((key, held, row));
        }
    }
    best.map(|(_, _, row)| row)
}

/// One sub-table of a use, as a read across a table names it (D104): the
/// use's id and the sub-table's declared name.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TableRef {
    pub use_id: String,
    pub table: String,
}

impl TableRef {
    pub fn new(use_id: impl Into<String>, table: impl Into<String>) -> Self {
        TableRef {
            use_id: use_id.into(),
            table: table.into(),
        }
    }
}

fn is_false(value: &bool) -> bool {
    !*value
}

/// How many rows a linked read asks for at a time: Links' page (500).
pub const LINKED_PAGE: usize = 500;

/// The key a field's value names, as a command names a row by it: a string
/// itself, and a whole number its decimal text, the form a table keyed by a
/// number has its keys in (a to-one relation's column holds its target's
/// key as the target's key column types it); None for any other value.
pub fn key_of(value: &Value) -> Option<String> {
    match value {
        Value::String(key) => Some(key.clone()),
        Value::Number(n) if n.is_i64() || n.is_u64() => Some(n.to_string()),
        Value::Number(n) => n
            .as_f64()
            .filter(|f| f.fract() == 0.0 && f.abs() < 9_007_199_254_740_992.0)
            .map(|f| format!("{}", f as i64)),
        _ => None,
    }
}

impl ReadRequest {
    /// The permissions each of the subjects holds now (D200).
    pub fn permissions(subjects: impl IntoIterator<Item = impl Into<String>>) -> Self {
        ReadRequest::Permissions {
            subjects: subjects.into_iter().map(Into::into).collect(),
            agents: Vec::new(),
        }
    }

    /// The permissions each of the subjects holds now, and each of the
    /// Agents through its agent role (#625).
    pub fn permissions_with_agents(
        subjects: impl IntoIterator<Item = impl Into<String>>,
        agents: impl IntoIterator<Item = impl Into<String>>,
    ) -> Self {
        ReadRequest::Permissions {
            subjects: subjects.into_iter().map(Into::into).collect(),
            agents: agents.into_iter().map(Into::into).collect(),
        }
    }

    /// A row of a type by its key.
    pub fn row(type_name: impl Into<String>, key: impl Into<String>) -> Self {
        ReadRequest::Row {
            type_name: type_name.into(),
            key: key.into(),
            as_caller: false,
            write: false,
            deleted: false,
        }
    }

    /// A row of a type by its key that the command's caller may read (by
    /// its table's `@audience` and row access rules).
    pub fn row_as_caller(type_name: impl Into<String>, key: impl Into<String>) -> Self {
        ReadRequest::Row {
            type_name: type_name.into(),
            key: key.into(),
            as_caller: true,
            write: false,
            deleted: false,
        }
    }

    /// A row of a type by its key that the command's caller may write
    /// (#1360).
    pub fn row_to_write(type_name: impl Into<String>, key: impl Into<String>) -> Self {
        ReadRequest::Row {
            type_name: type_name.into(),
            key: key.into(),
            as_caller: true,
            write: true,
            deleted: false,
        }
    }

    /// A soft-deleted row of a type by its key (#1360).
    pub fn row_deleted(type_name: impl Into<String>, key: impl Into<String>) -> Self {
        ReadRequest::Row {
            type_name: type_name.into(),
            key: key.into(),
            as_caller: false,
            write: false,
            deleted: true,
        }
    }

    /// The live rows above a row of a type by an own field that holds the
    /// key of another row of it, nearest first, at most `depth`; those the
    /// command's caller may read alone with `as_caller` (#1360).
    pub fn above(
        type_name: impl Into<String>,
        field: impl Into<String>,
        key: impl Into<String>,
        depth: u32,
        as_caller: bool,
    ) -> Self {
        ReadRequest::Above {
            type_name: type_name.into(),
            field: field.into(),
            key: key.into(),
            depth,
            as_caller,
        }
    }

    /// One page of the rows below a row of a type, at most `depth` levels
    /// down, by distance and then key: `limit` at most, after a cursor when
    /// given, of the rows `walk` names (#1360).
    pub fn below(
        type_name: impl Into<String>,
        field: impl Into<String>,
        key: impl Into<String>,
        depth: u32,
        limit: usize,
        after: Option<Cursor>,
        walk: Walk,
    ) -> Self {
        ReadRequest::Below {
            type_name: type_name.into(),
            field: field.into(),
            key: key.into(),
            depth,
            after,
            limit,
            as_caller: walk.as_caller,
            write: walk.write,
            deleted: walk.deleted,
        }
    }

    /// Whether it asks for the rows a caller may write without asking for
    /// the caller's rows, which no host answers (#1360).
    pub(crate) fn writes_as_no_one(&self) -> bool {
        matches!(
            self,
            ReadRequest::Row {
                as_caller: false,
                write: true,
                ..
            } | ReadRequest::Below {
                as_caller: false,
                write: true,
                ..
            }
        )
    }

    /// Whether a type has any rows.
    pub fn has_rows(type_name: impl Into<String>) -> Self {
        ReadRequest::HasRows {
            type_name: type_name.into(),
        }
    }

    /// The live version of a type.
    pub fn spec(type_name: impl Into<String>) -> Self {
        ReadRequest::Spec {
            type_name: type_name.into(),
        }
    }

    /// The rows of one sub-table of one use on a row of a type.
    pub fn sub_rows(
        type_name: impl Into<String>,
        key: impl Into<String>,
        use_id: impl Into<String>,
        table: impl Into<String>,
    ) -> Self {
        Self::sub_rows_page(type_name, key, use_id, table, SubRowsPage::default())
    }

    /// The rows of one sub-table of one use on a row of a type that meet a
    /// condition (#588).
    pub fn sub_rows_where(
        type_name: impl Into<String>,
        key: impl Into<String>,
        use_id: impl Into<String>,
        table: impl Into<String>,
        condition: Condition,
    ) -> Self {
        Self::sub_rows_page(
            type_name,
            key,
            use_id,
            table,
            SubRowsPage::new().meeting(condition),
        )
    }

    /// A page of the rows of one sub-table of one use on a row of a type
    /// (#1360).
    pub fn sub_rows_page(
        type_name: impl Into<String>,
        key: impl Into<String>,
        use_id: impl Into<String>,
        table: impl Into<String>,
        page: SubRowsPage,
    ) -> Self {
        ReadRequest::SubRows {
            type_name: type_name.into(),
            key: key.into(),
            use_id: use_id.into(),
            table: table.into(),
            condition: page.condition,
            after: page.after,
            descending: page.descending,
            limit: page.limit,
            without: page.without,
        }
    }

    /// The page a sub-table read asks for (#1360), every row's when it sets
    /// no member of one; `None` for a read of another kind.
    pub fn page(&self) -> Option<SubRowsPage> {
        match self {
            ReadRequest::SubRows {
                condition,
                after,
                descending,
                limit,
                without,
                ..
            } => Some(SubRowsPage {
                condition: condition.clone(),
                after: after.clone(),
                descending: *descending,
                limit: *limit,
                without: without.clone(),
            }),
            _ => None,
        }
    }

    /// How many rows of one sub-table of one use on a row of a type meet a
    /// condition, or how many it holds without one (#587).
    pub fn count(
        type_name: impl Into<String>,
        key: impl Into<String>,
        use_id: impl Into<String>,
        table: impl Into<String>,
        condition: Option<Condition>,
    ) -> Self {
        ReadRequest::Count {
            type_name: type_name.into(),
            key: key.into(),
            use_id: use_id.into(),
            table: table.into(),
            condition,
        }
    }

    /// One page of the rows of a type whose own field holds a key:
    /// [`LINKED_PAGE`] at most, after a key when given.
    pub fn linked(
        type_name: impl Into<String>,
        field: impl Into<String>,
        key: impl Into<String>,
        after: Option<&str>,
    ) -> Self {
        ReadRequest::Linked {
            type_name: type_name.into(),
            field: field.into(),
            key: key.into(),
            after: after.map(str::to_owned),
            limit: LINKED_PAGE,
            as_caller: false,
        }
    }

    /// One page of the rows of a type whose own field holds a key that the
    /// command's caller may read (by the linked table's `@audience` and row
    /// access rules): [`LINKED_PAGE`] at most, after a key when given.
    pub fn linked_as_caller(
        type_name: impl Into<String>,
        field: impl Into<String>,
        key: impl Into<String>,
        after: Option<&str>,
    ) -> Self {
        ReadRequest::Linked {
            type_name: type_name.into(),
            field: field.into(),
            key: key.into(),
            after: after.map(str::to_owned),
            limit: LINKED_PAGE,
            as_caller: true,
        }
    }

    /// One page of the rows of a type whose use's owned field holds a
    /// value: [`LINKED_PAGE`] at most, after a key when given.
    pub fn holding(
        type_name: impl Into<String>,
        use_id: impl Into<String>,
        field: impl Into<String>,
        value: Value,
        after: Option<&str>,
    ) -> Self {
        ReadRequest::Holding {
            type_name: type_name.into(),
            use_id: use_id.into(),
            field: field.into(),
            value,
            after: after.map(str::to_owned),
            limit: LINKED_PAGE,
        }
    }

    /// The row of a type next before or after a value in the order of a
    /// use's owned field, among the rows whose own fields hold `equal`'s
    /// values, the rows of the keys `except` aside (#1316).
    pub fn neighbor(
        type_name: impl Into<String>,
        use_id: impl Into<String>,
        field: impl Into<String>,
        equal: Map<String, Value>,
        value: Value,
        side: Side,
        except: impl IntoIterator<Item = impl Into<String>>,
    ) -> Self {
        ReadRequest::Neighbor {
            type_name: type_name.into(),
            use_id: use_id.into(),
            field: field.into(),
            equal,
            value,
            side,
            except: except.into_iter().map(Into::into).collect(),
        }
    }

    /// One row of a use's shared table, by its key.
    pub fn shared_row(
        type_name: impl Into<String>,
        use_id: impl Into<String>,
        table: impl Into<String>,
        key: impl Into<String>,
    ) -> Self {
        ReadRequest::SharedRow {
            type_name: type_name.into(),
            use_id: use_id.into(),
            table: table.into(),
            key: key.into(),
        }
    }

    /// The types that compose a behavior and that the caller may read.
    pub fn composing(behavior: impl Into<String>) -> Self {
        ReadRequest::Composing {
            behavior: behavior.into(),
        }
    }

    /// One page of a type's live rows whose own fields hold the values
    /// `equal` gives, each with the sub-tables `tables` names:
    /// [`LINKED_PAGE`] at most, after a key when given (D104).
    pub fn rows(
        type_name: impl Into<String>,
        equal: Map<String, Value>,
        tables: Vec<TableRef>,
        after: Option<&str>,
    ) -> Self {
        ReadRequest::Rows {
            type_name: type_name.into(),
            equal,
            tables,
            after: after.map(str::to_owned),
            limit: LINKED_PAGE,
        }
    }

    /// The page [`ReadRequest::rows`] asks for, of the rows the command's
    /// caller may read alone (#1260).
    pub fn rows_as_caller(
        type_name: impl Into<String>,
        equal: Map<String, Value>,
        tables: Vec<TableRef>,
        after: Option<&str>,
    ) -> Self {
        ReadRequest::RowsAsCaller {
            type_name: type_name.into(),
            equal,
            tables,
            after: after.map(str::to_owned),
            limit: LINKED_PAGE,
        }
    }
}

/// A condition on a sub-table's rows (D103: a sub-table's rows by a
/// condition, #588): the ORM's filter (D90, D99) over the table's declared
/// fields, its key's among them, each member a field and its tests, every
/// test of every member ANDed. A test's operand is a value, never null:
///
/// - `eq`, `ne`: the field has a value equal to the operand's, or does not
///   (a field with none among them); numbers compare by value.
/// - `gt`, `gte`, `lt`, `lte`: the field has a value ordered so against the
///   operand's, numbers by value and strings by code point; a value of
///   another kind than the operand's holds none of them.
/// - `in`: the field has a value equal to one of a list's; an empty list
///   filters nothing.
/// - `isNull`: the field has no value (`true`), or has one (`false`).
///
/// A host maps each test onto its columns as it can and may leave one out,
/// since the core applies the whole condition to the rows it is answered.
#[derive(Clone, Debug, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(transparent)]
pub struct Condition(pub BTreeMap<String, Map<String, Value>>);

/// The tests a [`Condition`] takes.
pub const CONDITION_TESTS: [&str; 8] = ["eq", "ne", "gt", "gte", "lt", "lte", "in", "isNull"];

impl Condition {
    /// A condition that holds for every row.
    pub fn new() -> Self {
        Condition::default()
    }

    /// The condition with a test of a field against an operand.
    pub fn test(mut self, field: impl Into<String>, test: &str, operand: Value) -> Self {
        self.0
            .entry(field.into())
            .or_default()
            .insert(test.to_owned(), operand);
        self
    }

    /// Whether it tests nothing.
    pub fn is_empty(&self) -> bool {
        self.0.values().all(Map::is_empty)
    }

    /// What is wrong with it for a table whose key field is `key` and whose
    /// fields are `fields` (`None`: a table that declares none, whose
    /// fields go unchecked): a field the table does not declare, a test it
    /// does not know, a null operand, an `in` that is no list or an
    /// `isNull` that is no boolean; `None` when nothing is.
    pub fn problem(&self, key: Option<&str>, fields: Option<&[String]>) -> Option<String> {
        for (field, tests) in &self.0 {
            let declared =
                key == Some(field.as_str()) || fields.is_none_or(|fields| fields.contains(field));
            if !declared {
                return Some(format!("{field} is not a field of the table"));
            }
            for (test, operand) in tests {
                if !CONDITION_TESTS.contains(&test.as_str()) {
                    return Some(format!(
                        "{field} has the test {test}, which a condition does not take ({})",
                        CONDITION_TESTS.join(", ")
                    ));
                }
                let fits = match test.as_str() {
                    "in" => operand
                        .as_array()
                        .is_some_and(|items| items.iter().all(|item| !item.is_null())),
                    "isNull" => operand.is_boolean(),
                    _ => !operand.is_null(),
                };
                if !fits {
                    return Some(format!(
                        "{field}'s {test} takes {}, and it is given {operand}",
                        match test.as_str() {
                            "in" => "a list of values",
                            "isNull" => "a boolean",
                            _ => "a value",
                        }
                    ));
                }
            }
        }
        None
    }

    /// Whether a row of a table whose key field is `key` meets it.
    pub fn holds(&self, key: Option<&str>, row: &SubRow) -> bool {
        let keyed = Value::String(row.key.clone());
        self.0.iter().all(|(field, tests)| {
            let value = if key == Some(field.as_str()) {
                Some(&keyed)
            } else {
                row.value(field)
            };
            tests
                .iter()
                .all(|(test, operand)| condition_test(test, value, operand))
        })
    }

    /// Whether a row's own fields meet it, each member one of them (#1315:
    /// a Formulas set's `where`, judged on the rows a link read). A field
    /// that is absent or null has no value.
    pub fn holds_own(&self, own: &Map<String, Value>) -> bool {
        self.0.iter().all(|(field, tests)| {
            let value = own.get(field).filter(|value| !value.is_null());
            tests
                .iter()
                .all(|(test, operand)| condition_test(test, value, operand))
        })
    }
}

// condition_test is whether a value (None: the field has none) passes one
// test of a Condition against its operand.
fn condition_test(test: &str, value: Option<&Value>, operand: &Value) -> bool {
    use std::cmp::Ordering;
    let ordered = |want: &dyn Fn(Ordering) -> bool| {
        value
            .and_then(|value| compare_values(value, operand))
            .is_some_and(want)
    };
    match test {
        "eq" => value.is_some_and(|value| same_value(value, operand)),
        "ne" => !value.is_some_and(|value| same_value(value, operand)),
        "gt" => ordered(&|order| order == Ordering::Greater),
        "gte" => ordered(&|order| order != Ordering::Less),
        "lt" => ordered(&|order| order == Ordering::Less),
        "lte" => ordered(&|order| order != Ordering::Greater),
        "in" => match operand.as_array() {
            Some(items) if items.is_empty() => true,
            Some(items) => {
                value.is_some_and(|value| items.iter().any(|item| same_value(value, item)))
            }
            None => false,
        },
        "isNull" => operand.as_bool() == Some(value.is_none()),
        _ => false,
    }
}

// same_value is JSON equality with numbers by value.
fn same_value(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Number(_), Value::Number(_)) => {
            compare_values(a, b) == Some(std::cmp::Ordering::Equal)
        }
        _ => a == b,
    }
}

// compare_values orders two numbers by value and two strings by code point;
// None for values of other kinds.
fn compare_values(a: &Value, b: &Value) -> Option<std::cmp::Ordering> {
    match (a, b) {
        (Value::Number(x), Value::Number(y)) => match (x.as_i64(), y.as_i64()) {
            (Some(x), Some(y)) => Some(x.cmp(&y)),
            _ => x.as_f64()?.partial_cmp(&y.as_f64()?),
        },
        (Value::String(x), Value::String(y)) => Some(x.cmp(y)),
        _ => None,
    }
}

/// One row as the host read it: its own fields, each use's owned fields by
/// use id, and the version its writes are held to (D103: the column
/// `@optimistic` keeps).
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Row {
    /// The author's fields, by field name.
    #[serde(default)]
    pub own: Map<String, Value>,
    /// The behaviors' fields: by use id, then by the field's declared name.
    /// A field with no value is absent or null.
    #[serde(default)]
    pub owned: BTreeMap<String, Map<String, Value>>,
    pub version: i64,
}

impl Row {
    /// An owned field's value; `None` when it has none.
    pub fn owned(&self, use_id: &str, field: &str) -> Option<&Value> {
        self.owned
            .get(use_id)
            .and_then(|fields| fields.get(field))
            .filter(|value| !value.is_null())
    }
}

/// One sub-table row as the host read it: its key and its values by the
/// declared field's name, the key's field left out, a NULL column absent.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SubRow {
    pub key: String,
    #[serde(default)]
    pub values: Map<String, Value>,
}

impl SubRow {
    /// A row by its key with its values, a null among them left out.
    pub fn new(key: impl Into<String>, values: Map<String, Value>) -> Self {
        SubRow {
            key: key.into(),
            values: values
                .into_iter()
                .filter(|(_, value)| !value.is_null())
                .collect(),
        }
    }

    /// A value; `None` when it has none.
    pub fn value(&self, field: &str) -> Option<&Value> {
        self.values.get(field).filter(|value| !value.is_null())
    }
}

/// One row of a use's shared table as the host read it
/// ([`ReadRequest::SharedRow`]): its key, its values by the declared field's
/// name, the key's field left out and a NULL column absent, and the version
/// its next write is held to, 1 when it was inserted and one more with each
/// update.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SharedRow {
    pub key: String,
    #[serde(default)]
    pub values: Map<String, Value>,
    pub version: i64,
}

impl SharedRow {
    /// A row by its key with its values, a null among them left out, at a
    /// version.
    pub fn new(key: impl Into<String>, values: Map<String, Value>, version: i64) -> Self {
        SharedRow {
            key: key.into(),
            values: values
                .into_iter()
                .filter(|(_, value)| !value.is_null())
                .collect(),
            version,
        }
    }

    /// A value; `None` when it has none.
    pub fn value(&self, field: &str) -> Option<&Value> {
        self.values.get(field).filter(|value| !value.is_null())
    }
}

/// The host's answer to one request, of the variant the request asks for.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
#[non_exhaustive]
pub enum Answer {
    /// The row, or `None` when the type has no row with the key.
    Row(Option<Row>),
    HasRows(bool),
    /// The type's live version, or `None` when no type has the name.
    Spec(Option<TypeSpec>),
    /// The sub-table's rows of the row, in key order; none for a row that
    /// has none, or that does not exist.
    SubRows(Vec<SubRow>),
    /// How many of the sub-table's rows of the row meet the condition a
    /// [`ReadRequest::Count`] gives (#587); 0 for a row that has none, or
    /// that does not exist.
    Count(u64),
    /// The rows a [`ReadRequest::Linked`], a [`ReadRequest::Holding`], a
    /// [`ReadRequest::Rows`], a [`ReadRequest::RowsAsCaller`], a
    /// [`ReadRequest::Above`] or a [`ReadRequest::Below`] asks for, and
    /// whether more follow; the one row a [`ReadRequest::Neighbor`] asks
    /// for, or none.
    Linked(LinkedRows),
    /// The shared table's row of the key, or `None` when it has none.
    SharedRow(Option<SharedRow>),
    /// The live versions a [`ReadRequest::Composing`] asks for, in name
    /// order.
    Specs(Vec<TypeSpec>),
    /// The permissions a [`ReadRequest::Permissions`] asks for, by subject;
    /// a subject the host cannot answer for is absent.
    Permissions(BTreeMap<String, Vec<String>>),
}

/// One page of the rows of a type whose own field holds a key, whose use's
/// owned field holds a value, or whose own fields hold the values a read
/// across the table names, each with
/// its key, in key order, and whether more follow it. A type the host does
/// not have answers no rows. The core's rules never depend on the order; a
/// host orders by its key column (the reference host by code point). A walk
/// (#1360) is the exception: its rows come nearest first, which its order
/// and its cursor say.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LinkedRows {
    #[serde(default)]
    pub rows: Vec<KeyedRow>,
    #[serde(default)]
    pub more: bool,
}

/// A row with its key, as a linked read answers it.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct KeyedRow {
    pub key: String,
    pub row: Row,
    /// With a read across a table ([`ReadRequest::Rows`], D104), the rows
    /// of each sub-table it names, by use id and then the table's declared
    /// name, each table's rows in key order (by code point), an empty list
    /// for a row that has none; empty, and absent in JSON, for a linked or
    /// a holding read.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub tables: BTreeMap<String, BTreeMap<String, Vec<SubRow>>>,
    /// With a walk ([`ReadRequest::Above`], [`ReadRequest::Below`], #1360),
    /// how many steps the row is from the row the walk starts at: 1 for its
    /// parent or a child. Absent for every other read.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub depth: Option<u32>,
}

impl KeyedRow {
    /// A row with its key, and no sub-table rows.
    pub fn new(key: impl Into<String>, row: Row) -> Self {
        KeyedRow {
            key: key.into(),
            row,
            tables: BTreeMap::new(),
            depth: None,
        }
    }

    /// The row at a distance from the row a walk starts at (#1360).
    pub fn at_depth(mut self, depth: u32) -> Self {
        self.depth = Some(depth);
        self
    }

    /// The rows of one sub-table of a use, as a read across a table took
    /// them; none when it took none.
    pub fn table(&self, use_id: &str, table: &str) -> &[SubRow] {
        self.tables
            .get(use_id)
            .and_then(|tables| tables.get(table))
            .map_or(&[], Vec::as_slice)
    }
}

/// A key the host locks before it answers the reads a rule across rows
/// decides on: on Postgres a transaction's advisory lock, on SQLite and D1
/// the one writer that already holds (D103). The text is the behavior's
/// logical name for what it serializes (`Stock/sku-1`); the host hashes or
/// maps it as its locks need.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(transparent)]
pub struct LockKey(pub String);

impl LockKey {
    pub fn new(key: impl Into<String>) -> Self {
        LockKey(key.into())
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl From<&str> for LockKey {
    fn from(key: &str) -> Self {
        LockKey(key.to_owned())
    }
}

impl From<String> for LockKey {
    fn from(key: String) -> Self {
        LockKey(key)
    }
}

/// One answered request, and how many locks the host held when it made the
/// read.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Answered {
    pub request: ReadRequest,
    pub answer: Answer,
    /// The number of locks the host held when it made the read. An answer
    /// made under fewer locks than the host holds now was made before a
    /// lock, and the core asks for the read again.
    #[serde(default)]
    pub held: usize,
}

/// What the host has answered so far for one command: each request with
/// its answer, and the lock keys it holds, in the order it took them. A
/// host starts a command with none, adds what each step asks for, and
/// starts again with none when it runs the command again from fresh state
/// (a version that did not match). The core decides only on the answers
/// made under every lock the host holds ([`Answers::get`]).
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Answers {
    #[serde(default)]
    pub reads: IndexedReads<Answered>,
    #[serde(default)]
    pub locks: Vec<LockKey>,
}

impl Answers {
    pub fn new() -> Self {
        Self::default()
    }

    /// Records an answer made under the locks held now, replacing one
    /// recorded for the same request.
    pub fn answer(&mut self, request: ReadRequest, answer: Answer) {
        self.reads.record(Answered {
            request,
            answer,
            held: self.locks.len(),
        });
    }

    /// The answers with one more.
    pub fn with(mut self, request: ReadRequest, answer: Answer) -> Self {
        self.answer(request, answer);
        self
    }

    /// Records a lock the host took. Every answer recorded before it was
    /// made before the lock, so the core asks for its read again.
    pub fn hold(&mut self, key: LockKey) {
        if !self.locks.contains(&key) {
            self.locks.push(key);
        }
    }

    /// The answer to a request made under every lock the host holds; `None`
    /// when the host gave none, or gave it before a lock it took since.
    pub fn get(&self, request: &ReadRequest) -> Option<&Answer> {
        self.reads
            .held(request, self.locks.len())
            .map(|known| &known.answer)
    }

    /// Whether the host holds a lock.
    pub fn holds(&self, key: &LockKey) -> bool {
        self.locks.contains(key)
    }

    /// Forgets every answer and lock, for a run again from fresh state.
    pub fn clear(&mut self) {
        self.reads.clear();
        self.locks.clear();
    }

    pub fn is_empty(&self) -> bool {
        self.reads.is_empty() && self.locks.is_empty()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn indexed_answers_keep_the_first_eligible_duplicate_and_track_public_edits() {
        let mut answers = Answers::new();
        let request = ReadRequest::has_rows("Item");
        answers.answer(request.clone(), Answer::HasRows(false));
        for i in 0..16 {
            answers.answer(ReadRequest::row("Order", i.to_string()), Answer::Row(None));
        }
        answers.hold(LockKey::from("Item"));
        answers.reads.push(Answered {
            request: request.clone(),
            answer: Answer::HasRows(true),
            held: 1,
        });
        let wire = serde_json::to_value(&answers).unwrap();
        assert!(wire["reads"].is_array());
        let mut decoded: Answers = serde_json::from_value(wire.clone()).unwrap();
        assert_eq!(decoded.get(&request), Some(&Answer::HasRows(true)));
        assert_eq!(decoded, answers);
        assert_eq!(serde_json::to_value(&decoded).unwrap(), wire);
        decoded.answer(request.clone(), Answer::HasRows(false));
        assert_eq!(decoded.reads.len(), answers.reads.len());
        assert_eq!(decoded.reads[0].held, 1);
        assert_eq!(decoded.get(&request), Some(&Answer::HasRows(false)));
        let before = decoded.clone();
        decoded.reads[0].request = ReadRequest::has_rows("Other");
        assert_eq!(decoded.get(&request), Some(&Answer::HasRows(true)));
        assert_eq!(before.get(&request), Some(&Answer::HasRows(false)));
        decoded.reads.swap(0, 1);
        assert_eq!(
            decoded.get(&ReadRequest::has_rows("Other")),
            Some(&Answer::HasRows(false))
        );
        decoded.clear();
        assert_eq!(decoded.get(&request), None);
    }

    #[test]
    fn equal_json_in_a_different_order_preserves_the_original_request() {
        let read = |value| ReadRequest::holding("Item", "Use", "field", value, None);
        let original = read(json!({"a": {"x": 1, "y": 2}, "b": true}));
        let reordered = read(json!({"b": true, "a": {"y": 2, "x": 1}}));
        let mut answers = Answers::new();
        answers.answer(original.clone(), Answer::Linked(LinkedRows::default()));
        for i in 0..16 {
            answers.answer(ReadRequest::row("Order", i.to_string()), Answer::Row(None));
        }
        assert!(answers.get(&reordered).is_some());
        answers.answer(reordered, Answer::Linked(LinkedRows::default()));
        assert_eq!(answers.reads.len(), 17);
        assert_eq!(
            serde_json::to_string(&answers.reads[0].request).unwrap(),
            serde_json::to_string(&original).unwrap()
        );
    }

    #[test]
    fn an_answer_replaces_the_one_before_it() {
        let mut answers = Answers::new();
        answers.answer(ReadRequest::has_rows("Order"), Answer::HasRows(false));
        answers.answer(ReadRequest::has_rows("Order"), Answer::HasRows(true));
        assert_eq!(answers.reads.len(), 1);
        assert_eq!(
            answers.get(&ReadRequest::has_rows("Order")),
            Some(&Answer::HasRows(true))
        );
        assert_eq!(answers.get(&ReadRequest::row("Order", "o1")), None);
        answers.hold(LockKey::from("Stock/1"));
        answers.hold(LockKey::from("Stock/1"));
        assert_eq!(answers.locks.len(), 1);
        answers.clear();
        assert!(answers.is_empty());
    }

    #[test]
    fn an_answer_made_before_a_lock_is_not_decided_on() {
        let mut answers = Answers::new();
        let row = ReadRequest::row("Stock", "s1");
        answers.answer(row.clone(), Answer::Row(None));
        assert_eq!(answers.get(&row), Some(&Answer::Row(None)));
        // The host takes a lock and forgets nothing: the answer before it
        // is stale, and the core asks again.
        answers.hold(LockKey::from("Stock/s1"));
        assert_eq!(answers.get(&row), None);
        // Answered again under the lock, it holds.
        answers.answer(row.clone(), Answer::Row(None));
        assert_eq!(answers.get(&row), Some(&Answer::Row(None)));
        assert_eq!(answers.reads.len(), 1);
        assert_eq!(answers.reads[0].held, 1);
        // An answer a host wrote as JSON without `held` was made before
        // any lock.
        let written: Answers = serde_json::from_value(json!({
            "reads": [{"request": {"kind": "hasRows", "type": "Shelf"}, "answer": {"hasRows": true}}],
            "locks": ["Stock/s1"]
        }))
        .unwrap();
        assert_eq!(written.get(&ReadRequest::has_rows("Shelf")), None);
    }

    #[test]
    fn requests_and_answers_read_as_json() {
        assert_eq!(
            serde_json::to_value(ReadRequest::row("Order", "o1")).unwrap(),
            json!({"kind": "row", "type": "Order", "key": "o1"})
        );
        assert_eq!(
            serde_json::to_value(ReadRequest::has_rows("Order")).unwrap(),
            json!({"kind": "hasRows", "type": "Order"})
        );
        assert_eq!(
            serde_json::to_value(ReadRequest::spec("Stock")).unwrap(),
            json!({"kind": "spec", "type": "Stock"})
        );
        assert_eq!(
            serde_json::to_value(Answer::Spec(Some(TypeSpec::new("Stock")))).unwrap(),
            json!({"spec": {"name": "Stock", "uses": []}})
        );
        assert_eq!(
            serde_json::to_value(ReadRequest::sub_rows("Ticket", "t1", "Timers", "deadlines"))
                .unwrap(),
            json!({"kind": "subRows", "type": "Ticket", "key": "t1", "useId": "Timers", "table": "deadlines"})
        );
        let answer: Answer = serde_json::from_value(json!({"subRows": [
            {"key": "respond", "values": {"baseAt": 1791536400000_i64, "armedFrom": "1791536400000", "dueAt": 1791536401500_i64, "fired": false}},
            {"key": "idle"}
        ]}))
        .unwrap();
        let Answer::SubRows(rows) = answer else {
            panic!("sub-table rows");
        };
        assert_eq!(rows[0].value("fired"), Some(&json!(false)));
        assert!(rows[1].values.is_empty());
        assert_eq!(
            SubRow::new(
                "idle",
                json!({"dueAt": null, "fired": true})
                    .as_object()
                    .cloned()
                    .unwrap()
            ),
            SubRow {
                key: "idle".into(),
                values: json!({"fired": true}).as_object().cloned().unwrap()
            }
        );
        let answer: Answer = serde_json::from_value(json!({"row": {
            "own": {"title": "Desk"},
            "owned": {"Workflow": {"status": "draft", "enteredAt": null}},
            "version": 3
        }}))
        .unwrap();
        let Answer::Row(Some(row)) = answer else {
            panic!("a row");
        };
        assert_eq!(row.owned("Workflow", "status"), Some(&json!("draft")));
        assert_eq!(row.owned("Workflow", "enteredAt"), None);
        assert_eq!(
            serde_json::to_value(Answer::Row(None)).unwrap(),
            json!({"row": null})
        );
        assert_eq!(
            serde_json::to_value(ReadRequest::linked("Task", "projectId", "p1", Some("t9")))
                .unwrap(),
            json!({"kind": "linked", "type": "Task", "field": "projectId", "key": "p1", "after": "t9", "limit": 500})
        );
        assert_eq!(
            serde_json::to_value(ReadRequest::holding(
                "Job",
                "Lease",
                "holder",
                json!("wren"),
                None
            ))
            .unwrap(),
            json!({"kind": "holding", "type": "Job", "useId": "Lease", "field": "holder", "value": "wren", "limit": 500})
        );
        let read: ReadRequest = serde_json::from_value(json!({"kind": "holding", "type": "Job", "useId": "Lease", "field": "holder", "value": "wren", "after": "j1", "limit": 500})).unwrap();
        assert_eq!(
            read,
            ReadRequest::holding("Job", "Lease", "holder", json!("wren"), Some("j1"))
        );
        assert_eq!(
            serde_json::to_value(ReadRequest::linked("Task", "projectId", "p1", None)).unwrap(),
            json!({"kind": "linked", "type": "Task", "field": "projectId", "key": "p1", "limit": 500})
        );
        let answer: Answer = serde_json::from_value(json!({"linked": {"rows": [
            {"key": "t1", "row": {"own": {"projectId": "p1"}, "owned": {"Workflow": {"status": "done"}}, "version": 3}}
        ], "more": false}}))
        .unwrap();
        let Answer::Linked(page) = answer else {
            panic!("a linked page");
        };
        assert_eq!(page.rows[0].key, "t1");
        assert_eq!(page.rows[0].row.version, 3);
        assert!(!page.more);
        assert_eq!(
            serde_json::to_value(Answer::Linked(LinkedRows::default())).unwrap(),
            json!({"linked": {"rows": [], "more": false}})
        );
    }

    /// A read across a table names its equalities and its sub-tables, and
    /// its answer each row's sub-table rows (D104).
    #[test]
    fn a_read_across_a_table_reads_as_json() {
        let equal = json!({"owner": "6xYb", "rank": null})
            .as_object()
            .cloned()
            .unwrap();
        let read = ReadRequest::rows(
            "Account",
            equal,
            vec![
                TableRef::new("Budget", "meters"),
                TableRef::new("Budget", "holds"),
            ],
            Some("a2"),
        );
        let written = json!({"kind": "rows", "type": "Account", "equal": {"owner": "6xYb", "rank": null},
            "tables": [{"useId": "Budget", "table": "meters"}, {"useId": "Budget", "table": "holds"}],
            "after": "a2", "limit": 500});
        assert_eq!(serde_json::to_value(&read).unwrap(), written);
        assert_eq!(
            serde_json::from_value::<ReadRequest>(written).unwrap(),
            read
        );
        // With no equality, no sub-table and no key to start after, it
        // writes none of the three.
        assert_eq!(
            serde_json::to_value(ReadRequest::rows("Account", Map::new(), Vec::new(), None))
                .unwrap(),
            json!({"kind": "rows", "type": "Account", "limit": 500})
        );
        let answer: Answer = serde_json::from_value(json!({"linked": {"rows": [
            {"key": "a3", "row": {"own": {"rank": 3}, "owned": {}, "version": 1},
             "tables": {"Budget": {"meters": [{"key": "tokens", "values": {"used": 4}}], "holds": []}}},
            {"key": "a4", "row": {"own": {}, "owned": {}, "version": 2}}
        ], "more": true}}))
        .unwrap();
        let Answer::Linked(page) = answer else {
            panic!("a page");
        };
        assert_eq!(page.rows[0].table("Budget", "meters")[0].key, "tokens");
        assert!(page.rows[0].table("Budget", "holds").is_empty());
        assert!(page.rows[1].table("Budget", "meters").is_empty());
        assert!(page.more);
        // A linked read's rows write no tables and no distance.
        assert_eq!(
            serde_json::to_value(KeyedRow::new("t1", Row::default())).unwrap(),
            json!({"key": "t1", "row": {"own": {}, "owned": {}, "version": 0}})
        );
    }

    /// A page of a sub-table writes only the members it sets, and one that
    /// sets none is the read of every row (#1360).
    #[test]
    fn a_page_of_a_sub_table_reads_as_json() {
        for (page, members) in [
            (SubRowsPage::new(), json!({})),
            (
                SubRowsPage::last(1),
                json!({"descending": true, "limit": 1}),
            ),
            (
                SubRowsPage {
                    limit: Some(51),
                    ..SubRowsPage::new()
                        .meeting(Condition::new().test("name", "isNull", json!(false)))
                        .after("0000000050")
                        .without(["data"])
                },
                json!({"where": {"name": {"isNull": false}}, "after": "0000000050", "limit": 51,
                    "without": ["data"]}),
            ),
        ] {
            let read = ReadRequest::sub_rows_page("Page", "p1", "Revisions", "revisions", page);
            let mut written = json!({"kind": "subRows", "type": "Page", "key": "p1",
                "useId": "Revisions", "table": "revisions"});
            for (member, value) in members.as_object().unwrap() {
                written[member] = value.clone();
            }
            assert_eq!(serde_json::to_value(&read).unwrap(), written);
            assert_eq!(
                serde_json::from_value::<ReadRequest>(written).unwrap(),
                read
            );
        }
    }

    /// A walk and a row read for a write or from the deleted rows write
    /// only the members they set (#1360).
    #[test]
    fn a_walk_reads_as_json() {
        for (read, written) in [
            (
                ReadRequest::row_to_write("Page", "p1"),
                json!({"kind": "row", "type": "Page", "key": "p1", "asCaller": true, "write": true}),
            ),
            (
                ReadRequest::row_deleted("Page", "p1"),
                json!({"kind": "row", "type": "Page", "key": "p1", "deleted": true}),
            ),
            (
                ReadRequest::above("Page", "parentId", "p1", 64, false),
                json!({"kind": "above", "type": "Page", "field": "parentId", "key": "p1", "depth": 64}),
            ),
            (
                ReadRequest::below("Page", "parentId", "p1", 64, 500, None, Walk::default()),
                json!({"kind": "below", "type": "Page", "field": "parentId", "key": "p1", "depth": 64, "limit": 500}),
            ),
            (
                ReadRequest::below(
                    "Page",
                    "parentId",
                    "p1",
                    64,
                    500,
                    Some(Cursor::new(2, "p9")),
                    Walk::writable().of_deleted(),
                ),
                json!({"kind": "below", "type": "Page", "field": "parentId", "key": "p1", "depth": 64,
                    "after": {"depth": 2, "key": "p9"}, "limit": 500, "asCaller": true, "write": true, "deleted": true}),
            ),
        ] {
            assert_eq!(serde_json::to_value(&read).unwrap(), written);
            assert_eq!(
                serde_json::from_value::<ReadRequest>(written).unwrap(),
                read
            );
        }
        assert_eq!(
            serde_json::to_value(KeyedRow::new("p2", Row::default()).at_depth(1)).unwrap(),
            json!({"key": "p2", "row": {"own": {}, "owned": {}, "version": 0}, "depth": 1})
        );
    }
}
