//! The pure request handler (D103's step 6, D117's development mode): a
//! request and its caller in; the reads it asks of the development layout,
//! a response and the unit that applies its changes out. It opens no
//! connection and no file, reads no clock and makes no id: the host gives
//! it the time, the request's id and a fresh UUID for a create that names
//! no key ([`Context`]), answers the reads it asks ([`StoreRead`]), and
//! applies the unit it returns in the request's transaction ([`Done`]).
//!
//! A request is a define, a publish, a describe, a get, a lookup, a
//! create, an update, a delete, a list, a behavior's operation of a row or
//! of the table, or what a host's runner hands it: a due deadline and a
//! write its change queue holds.

use std::cmp::Ordering;
use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_rules::formulas::FormulaRunner;
use superschematic_rules::ids::hyphenate;
use superschematic_rules::{
    Action, Caller, Code, Command, Core, IndexedReads, Outcome, Refusal, RowChange, RowWrite,
    SignalAccess, Step, TypeSpec, ValidationIssue,
};
use superschematic_rules_behaviors::{comments, revisions};

use crate::access::{Action as AccessAction, Policy, ALLOW_ALL};
use crate::aggregate::{self, GroupBy, Measure};
use crate::audience::{self, Need, Reach, Reader};
use crate::bridge::{self, row_of, rows_of, Bridge, Held, Holds, Ran};
use crate::declarations::Declarations;
use crate::document::{self, document_refusal, Kind, Model, OnDelete};
use crate::filter::{self, Sort};
use crate::live::{LiveCache, PreparedLive};
use crate::store::{
    Draft, Fresh, Reading, StoreAnswer, StoreAnswers, StoreRead, StoreWrite, StoredRow, Unit,
    Version,
};
use crate::validate::{self, Mode};
use crate::values::{base62, uuid_of};
use crate::view::with_view;

/// How long a fire a guard vetoed waits before it falls due again (D103's
/// release): a minute.
pub const VETOED_RETRY_MS: i64 = 60_000;

/// A list's page size when it names none, and the largest it may name.
pub const DEFAULT_LIMIT: usize = 50;
pub const MAX_LIMIT: usize = 1000;

/// What a request asks.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "kind",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum Request {
    /// Defines a type's next version from a schema document: its draft,
    /// which replaces one defined before.
    Define { document: Value },
    /// Publishes a type's draft as its next version. With no compatibility
    /// rule (D117): it may rename, retype, remove and tighten. Stored rows
    /// the version no longer describes are refused, each with what it
    /// fails, unless `discard` says to delete them. A rename is a removal
    /// and an addition unless `renames` names it, in runtime mode's form
    /// (`--rename`'s): `Type.old=Type.new` for a field of the type
    /// published, whose values then carry over.
    Publish {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        discard: bool,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        renames: Vec<String>,
    },
    /// A type's live version as development mode runs it.
    Describe {
        #[serde(rename = "type")]
        type_name: String,
    },
    Get {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
    },
    /// One row by a unique key's values (#1315), as a get answers it: `key`
    /// names exactly the fields of one unique key of the type, each with
    /// one value of its kind. A unique key is a field marked `unique`, the
    /// fields of a unique index with no `where`, or the type's key. No row
    /// that holds the values is `not_found`.
    Lookup {
        #[serde(rename = "type")]
        type_name: String,
        key: Map<String, Value>,
    },
    /// A new row: its own fields, its key among them or left to the host,
    /// and each use's create parameters by use id.
    Create {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        data: Map<String, Value>,
        #[serde(default)]
        params: Map<String, Value>,
    },
    /// A merge patch (RFC 7396) of a row's own fields.
    Update {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        patch: Map<String, Value>,
        #[serde(default)]
        preconditions: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected_version: Option<i64>,
    },
    /// A row by a unique key's values, updated when a row holds them and
    /// created when none does (#1315): `key` as a lookup's, `data` the row's
    /// own fields beside it, a merge patch of the row found, and each use's
    /// create parameters, which a row found leaves unread. It answers the
    /// row. A batch holds it as an item; it asks the policy to read the
    /// type and to write it.
    Upsert {
        #[serde(rename = "type")]
        type_name: String,
        key: Map<String, Value>,
        #[serde(default)]
        data: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        params: Map<String, Value>,
    },
    Delete {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(default)]
        preconditions: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected_version: Option<i64>,
    },
    /// Brings back a row a delete kept (#1360), and the rows its behaviors
    /// bring back with it: `patch` is a merge patch of the row's own fields,
    /// as an update takes one, for a value the row may no longer hold. The
    /// row a delete kept is the one with `deletedAt`, in runtime mode; no
    /// other is there to restore, and it is `not_found`.
    Restore {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        patch: Map<String, Value>,
        #[serde(default)]
        preconditions: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected_version: Option<i64>,
    },
    /// A page of a type's rows a filter keeps, in a sort's order. With
    /// `deleted`, of the rows a delete kept in place of the live ones
    /// (#1360), newest first when it names no sort.
    List {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        filter: Value,
        #[serde(default)]
        sort: Vec<Sort>,
        #[serde(default)]
        limit: Option<usize>,
        #[serde(default)]
        cursor: Option<String>,
        #[serde(default, skip_serializing_if = "is_false")]
        deleted: bool,
    },
    /// A page of the groups of a type's rows a filter keeps, each with its
    /// measures (#1318): the rows folded by up to three fields, a
    /// date-time's or a date's by its day, week or month, read in a time
    /// zone. With no field it is one group, the totals.
    #[serde(rename_all = "camelCase")]
    Aggregate {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(default)]
        filter: Value,
        #[serde(default)]
        group_by: Vec<GroupBy>,
        #[serde(default)]
        measures: Vec<Measure>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        time_zone: Option<String>,
        #[serde(default)]
        limit: Option<usize>,
        #[serde(default)]
        cursor: Option<String>,
    },
    /// A use's operation of a row. A use id left empty names the one use
    /// of the type whose behavior declares the operation.
    Operation {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(rename = "use")]
        use_id: String,
        operation: String,
        #[serde(default)]
        params: Value,
        #[serde(default)]
        preconditions: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected_version: Option<i64>,
    },
    /// A use's operation of the table as a whole (D104), its use resolved
    /// as an operation's of a row is.
    TableOperation {
        #[serde(rename = "type")]
        type_name: String,
        #[serde(rename = "use")]
        use_id: String,
        operation: String,
        #[serde(default)]
        params: Value,
    },
    /// A deadline that fell due, as the host's runner hands it: the time it
    /// was armed to fall due at and its payload.
    Deadline {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(rename = "use")]
        use_id: String,
        name: String,
        at: i64,
        #[serde(default)]
        payload: Value,
    },
    /// A write of a row the change queue holds (D103), as the host's runner
    /// hands it, with the number the queue gave it, which the unit spends.
    Change {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        change: RowChange,
        #[serde(default)]
        seq: Option<i64>,
    },
    /// The types with a live version the caller may read, each with its
    /// version, in name order.
    Types,
    /// The tools a caller may call, made from the live types and their
    /// uses' operations ([`crate::tools`]), as MCP lists them.
    Tools,
    /// A caller's signal about a row (D77's primitive 2): the behavior that
    /// declares it (or the use's id where two uses compose it), its name and
    /// its data. It writes nothing; its unit carries the signal, which the
    /// host publishes to the streams open with signals once it commits
    /// ([`crate::signals`]).
    Signal {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        behavior: String,
        name: String,
        #[serde(default)]
        data: Value,
    },
    /// An operation of the namespace as a whole (D77's primitive 3): of a
    /// behavior, over every live type that composes it and that the caller
    /// may read, keyed by the caller. The policy is asked about the
    /// behavior's operation (`{ action, behavior, operation }`), `write` or
    /// `read` as its declaration says it writes.
    NamespaceOperation {
        behavior: String,
        operation: String,
        #[serde(default)]
        params: Value,
    },
    /// Several writes as one act (#1317): creates, updates, upserts, deletes, restores and
    /// operations of rows, of one type or several, in order, all of them or
    /// none ([`crate::batch`]). Each item is the request it would be alone.
    /// A host whose store holds a transaction open runs the items one at a
    /// time, each a batch of one that says where it stands (`offset`, of
    /// `total`), so an item reads what the ones before it wrote.
    Batch {
        items: Vec<Request>,
        #[serde(default, skip_serializing_if = "is_zero")]
        offset: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        total: Option<usize>,
    },
}

impl Request {
    // The row a request that writes names: its type and its id.
    fn row(&self) -> Option<(&str, &str)> {
        match self {
            Self::Update { type_name, id, .. }
            | Self::Delete { type_name, id, .. }
            | Self::Restore { type_name, id, .. }
            | Self::Operation { type_name, id, .. }
            | Self::Deadline { type_name, id, .. }
            | Self::Change { type_name, id, .. }
            | Self::Signal { type_name, id, .. } => Some((type_name, id)),
            _ => None,
        }
    }

    fn row_mut(&mut self) -> Option<&mut String> {
        match self {
            Self::Update { id, .. }
            | Self::Delete { id, .. }
            | Self::Restore { id, .. }
            | Self::Operation { id, .. }
            | Self::Deadline { id, .. }
            | Self::Change { id, .. }
            | Self::Signal { id, .. } => Some(id),
            _ => None,
        }
    }
}

#[allow(clippy::trivially_copy_pass_by_ref)]
fn is_zero(n: &usize) -> bool {
    *n == 0
}

#[allow(clippy::trivially_copy_pass_by_ref)]
fn is_false(flag: &bool) -> bool {
    !*flag
}

/// What a request runs with beside itself: its caller, the time in epoch
/// milliseconds, the host's id for it (kept for every run of it), a
/// version 4 UUID the host drew, the key of a create that names none, and
/// the namespace the request targets (defaulting to `default`).
#[derive(Clone, Debug, PartialEq)]
pub struct Context {
    pub caller: Caller,
    pub now: i64,
    pub request: String,
    pub id: u128,
    pub namespace: String,
}

impl Context {
    /// Creates a request context scoped to [`crate::access::DEFAULT_NAMESPACE`].
    pub fn new(caller: Caller, now: i64, request: impl Into<String>, id: u128) -> Self {
        Context {
            caller,
            now,
            request: request.into(),
            id,
            namespace: crate::access::DEFAULT_NAMESPACE.to_owned(),
        }
    }

    /// Sets the namespace on this context, falling back to
    /// [`crate::access::DEFAULT_NAMESPACE`] when empty.
    pub fn with_namespace(mut self, namespace: impl Into<String>) -> Self {
        let namespace = namespace.into();
        self.namespace = if namespace.is_empty() {
            crate::access::DEFAULT_NAMESPACE.to_owned()
        } else {
            namespace
        };
        self
    }

    /// The effective namespace for this context (`default` when empty).
    pub fn namespace(&self) -> &str {
        if self.namespace.is_empty() {
            crate::access::DEFAULT_NAMESPACE
        } else {
            &self.namespace
        }
    }
}

/// What a run of a request came to.
#[derive(Clone, Debug, PartialEq)]
pub enum HandlerStep {
    /// Reads the host answers before it runs the request again.
    Read(Vec<StoreRead>),
    /// The request's response and the unit the host applies.
    Done(Done),
}

/// A request's response, and the unit that applies its changes. A refused
/// request's unit is empty but for a deadline's: one whose row or use is
/// gone spends its arming, and one a guard vetoed is held back a minute.
#[derive(Clone, Debug, PartialEq)]
pub struct Done {
    pub response: Result<Value, Refusal>,
    pub unit: Unit,
}

/// The handler: the core it runs the behaviors on, the behaviors'
/// declarations, the access policy it asks before each request a caller
/// makes ([`crate::access`]), and how it asks its store for what a list, a
/// unique field and a relation's delete read ([`Reading`]).
#[derive(Clone)]
pub struct Handler<'a> {
    // Set only on a transaction-local copy, after the store answers Live.
    pub(crate) prepared: Option<PreparedLive>,
    cache: Option<(&'a LiveCache, &'a Arc<Core>, &'a Arc<Declarations>)>,
    core: &'a Core,
    declarations: &'a Declarations,
    policy: &'a Policy,
    reading: Reading,
    sources: Sources<'a>,
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    jit: Option<Arc<crate::jit::JitCache>>,
}

/// What a handler knows of the sources its host's evaluator takes (#1314).
#[derive(Clone, Copy)]
pub(crate) enum Sources<'a> {
    /// The host has no evaluator.
    None,
    /// The host has one, and refused these, each with why.
    Refused(&'a BTreeMap<String, String>),
    /// The handler's own host loop runs one ([`crate::serve_publishing`]).
    Runner(crate::settle::Settling<'a>),
}

/// The reads a run has and the ones it still needs.
pub(crate) struct Reads<'a> {
    pub answers: &'a StoreAnswers,
    pub need: IndexedReads<StoreRead>,
}

impl<'a> Reads<'a> {
    pub fn ask(&mut self, read: StoreRead) -> Option<&'a StoreAnswer> {
        let answer = self.answers.get(&read);
        if answer.is_none() {
            self.need.push_unique(read);
        }
        answer
    }

    pub fn draft(&mut self, type_name: &str) -> Option<Option<&'a Draft>> {
        match self.ask(StoreRead::Draft {
            type_name: type_name.to_owned(),
        })? {
            StoreAnswer::Draft(draft) => Some(draft.as_ref()),
            _ => None,
        }
    }

    pub fn row(&mut self, type_name: &str, id: &str) -> Option<Option<&'a StoredRow>> {
        if let Some(found) = row_of(self.answers, type_name, id) {
            return Some(found);
        }
        self.ask(StoreRead::Row {
            type_name: type_name.to_owned(),
            id: id.to_owned(),
        });
        None
    }

    /// A row a delete kept, of a store that keeps one (#1360).
    pub fn kept(&mut self, type_name: &str, id: &str) -> Option<Option<&'a StoredRow>> {
        match self.ask(StoreRead::Deleted {
            type_name: type_name.to_owned(),
            id: id.to_owned(),
        })? {
            StoreAnswer::Row(row) => Some(row.as_ref()),
            _ => None,
        }
    }

    pub fn rows(&mut self, type_name: &str) -> Option<&'a [StoredRow]> {
        if let Some(rows) = rows_of(self.answers, type_name) {
            return Some(rows);
        }
        self.ask(StoreRead::Rows {
            type_name: type_name.to_owned(),
        });
        None
    }

    /// The rows a store answers to one of its own queries
    /// ([`Reading::Queries`]).
    pub fn queried(&mut self, read: StoreRead) -> Option<&'a [StoredRow]> {
        match self.ask(read)? {
            StoreAnswer::Rows(rows) => Some(rows),
            _ => None,
        }
    }

    /// The rows a delete of `target`'s row `id` reaches through `member` of
    /// `referrer`, as `reading` asks for them: every row of the referrer,
    /// or the store's own query of them. Either may hold rows whose member
    /// names another row.
    pub fn reached(
        &mut self,
        reading: Reading,
        referrer: &str,
        member: &str,
        target: &str,
        id: &str,
    ) -> Option<&'a [StoredRow]> {
        match reading {
            Reading::Rows => self.rows(referrer),
            Reading::Queries => self.queried(StoreRead::Reached {
                type_name: referrer.to_owned(),
                member: member.to_owned(),
                target: target.to_owned(),
                id: id.to_owned(),
            }),
        }
    }

    /// The rows a unique key of a write's own fields is held to, one list
    /// per unique key of the model, as `reading` asks for them: every row
    /// of the type, or each key's holders, which the store answers (none
    /// for a key with a field of no value, which holds no row's). `None`
    /// while the store has not answered them all.
    pub fn unique_rows(
        &mut self,
        reading: Reading,
        model: &Model,
        data: &Map<String, Value>,
    ) -> Option<Vec<&'a [StoredRow]>> {
        if model.uniques.is_empty() {
            return Some(Vec::new());
        }
        if reading == Reading::Rows {
            let needs_scan = model
                .uniques
                .iter()
                .any(|unique| unique.predicate.is_none());
            if !needs_scan {
                return Some(vec![&[][..]; model.uniques.len()]);
            }
            let rows = self.rows(&model.name)?;
            return Some(
                model
                    .uniques
                    .iter()
                    .map(|unique| {
                        if unique.predicate.is_some() {
                            &[][..]
                        } else {
                            rows
                        }
                    })
                    .collect(),
            );
        }
        let asked: Vec<Option<&'a [StoredRow]>> = model
            .uniques
            .iter()
            .map(|unique| {
                let mut values = Map::new();
                for name in &unique.fields {
                    let value = data.get(name).filter(|value| !value.is_null())?;
                    values.insert(name.clone(), value.clone());
                }
                Some((values, unique.predicate.clone()))
            })
            .map(|found| match found {
                Some((values, predicate)) => {
                    let row = if predicate.is_some() {
                        data.clone()
                    } else {
                        Map::new()
                    };
                    self.queried(StoreRead::Holders {
                        type_name: model.name.clone(),
                        values,
                        predicate,
                        row,
                        reader: None,
                    })
                }
                None => Some(&[][..]),
            })
            .collect();
        asked.into_iter().collect()
    }

    pub fn waiting(&self) -> bool {
        !self.need.is_empty()
    }

    pub fn wait(self) -> HandlerStep {
        HandlerStep::Read(self.need.into())
    }
}

/// Every type's live version, read: its model, its number, its spec, and
/// the types whose writes are heard.
#[derive(Clone, Debug, Default)]
pub(crate) struct Live {
    /// The tool descriptions of this snapshot, never a caller's permissions.
    pub catalog: std::sync::OnceLock<crate::tools::Catalog>,
    pub models: BTreeMap<String, Model>,
    /// The version of each type the store serves.
    pub versions: BTreeMap<String, i64>,
    /// The types of `models` another service defines, each with that
    /// service (#1325): what the served types' relations and references
    /// reach, and no type a request is of.
    pub borrowed: BTreeMap<String, String>,
    pub specs: BTreeMap<String, TypeSpec>,
    pub hearing: BTreeSet<String>,
    /// The types whose deleted rows the store keeps (#1360): those with
    /// `deletedAt`, of a store that answers queries. A store that reads
    /// rows, development mode's, removes what a delete deletes.
    pub keeps: BTreeSet<String>,
    /// A type whose version declares an audience the store holds no row to
    /// ([`Reading::Rows`]): one an earlier release published in development
    /// mode. No request about a row is answered while one is live.
    pub unheld: Option<String>,
}

impl Live {
    /// A type's version, for a request about its rows.
    pub fn model(&self, type_name: &str) -> Result<&Model, Refusal> {
        self.held()?;
        self.published(type_name)
    }

    /// A type's version, for what reads no row for a caller: a describe, a
    /// publish, and the background's own runs.
    pub fn published(&self, type_name: &str) -> Result<&Model, Refusal> {
        if let Some(service) = self.borrowed.get(type_name) {
            return Err(not_published(type_name, service));
        }
        self.models
            .get(type_name)
            .ok_or_else(|| Refusal::not_found(format!("type {type_name} has no published version")))
    }

    /// The models of the types the store serves, by name.
    pub fn served(&self) -> impl Iterator<Item = (&String, &Model)> {
        self.models
            .iter()
            .filter(|(name, _)| !self.borrowed.contains_key(*name))
    }

    /// The refusal of a request about rows while a live type declares an
    /// audience this store holds no row to.
    pub fn held(&self) -> Result<(), Refusal> {
        match &self.unheld {
            None => Ok(()),
            Some(type_name) => Err(Refusal::new(
                Code::Conflict,
                format!(
                    "{type_name}'s published version declares an audience (@audience), which development mode holds no row to: publish a version of it without the audience, or serve its document in runtime mode"
                ),
            )),
        }
    }

    /// Who a caller is to the audiences of the live types (D156): `None`
    /// when none declares one, but for a share link, which has no row of a
    /// type without (#1360), and for the background `system` caller.
    pub fn reader(&self, caller: &Caller) -> Option<Reader> {
        (audience::is_link(caller) || self.models.values().any(|model| model.audience.is_some()))
            .then(|| Reader::of(caller))
            .flatten()
    }

    /// Puts a model in, its relations' keys resolved and the hearing types
    /// read again.
    pub fn install(&mut self, core: &Core, model: Model) {
        self.models.insert(model.name.clone(), model);
        self.resolve(core);
    }

    // resolve gives each relation's member its target's key type, a plain ID
    // the kind of that key, and reads the specs and the hearing types again.
    fn resolve(&mut self, core: &Core) {
        let keys: BTreeMap<String, (String, Kind)> = self
            .models
            .iter()
            .map(|(name, model)| {
                (
                    name.clone(),
                    (model.key.type_name.clone(), model.key.kind.clone()),
                )
            })
            .collect();
        for model in self.models.values_mut() {
            for field in &mut model.fields {
                let plain = field.is_foreign_key();
                let Some(relation) = &field.relation else {
                    continue;
                };
                if let Some((type_name, kind)) = keys.get(&relation.target) {
                    // A plain ID keeps the type that it is written with.
                    if !plain {
                        field.type_name.clone_from(type_name);
                    }
                    field.kind = kind.clone();
                }
            }
        }
        self.specs = self
            .models
            .iter()
            .map(|(name, model)| (name.clone(), model.spec()))
            .collect();
        let heard_by: Vec<Vec<String>> = self
            .specs
            .keys()
            .map(|name| core.heard_by(name, self.specs.values()))
            .collect();
        for (spec, heard_by) in self.specs.values_mut().zip(heard_by) {
            spec.heard_by = heard_by;
        }
        self.hearing = bridge::hearing(core, &self.specs);
    }

    /// The types whose own fields hold a relation to a type, with each such
    /// field's member and what its delete does.
    pub fn referrers(&self, target: &str) -> Vec<(String, String, OnDelete)> {
        let mut out = Vec::new();
        for (name, model) in &self.models {
            for field in &model.fields {
                if let Some(relation) = &field.relation {
                    if relation.target == target {
                        out.push((name.clone(), field.name.clone(), relation.on_delete));
                    }
                }
            }
        }
        out
    }
}

/// The refusal of a request of a type another service of the database
/// defines (#1325).
pub fn not_published(type_name: &str, service: &str) -> Refusal {
    Refusal::not_found(format!(
        "type {type_name} is {service}'s, and is not published here"
    ))
}

/// Whether a key a relation's member holds names a row's id: a UUID by its
/// value in either form, anything else as text.
pub(crate) fn names_row(held: &Value, id: &str) -> bool {
    let Some(held) = held.as_str() else {
        return false;
    };
    if held == id {
        return true;
    }
    matches!((uuid_of(held), uuid_of(id)), (Some(a), Some(b)) if a == b)
}

pub(crate) fn refused(refusal: Refusal) -> HandlerStep {
    HandlerStep::Done(Done {
        response: Err(refusal),
        unit: Unit::default(),
    })
}

pub(crate) fn done(response: Value, writes: Vec<StoreWrite>) -> HandlerStep {
    HandlerStep::Done(Done {
        response: Ok(response),
        unit: Unit::of(writes),
    })
}

/// What a delete reaches through the relations that point at it, as a
/// table's foreign keys answer it: the rows CASCADE deletes and the rows
/// SET NULL clears, each as it stands after; a RESTRICT refuses the delete.
#[derive(Clone, Debug, Default)]
pub(crate) struct Cascade {
    pub deleted: Vec<(String, StoredRow)>,
    pub nulled: Vec<(String, StoredRow, StoredRow)>,
}

impl Handler<'_> {
    pub(crate) fn declarations(&self) -> &Declarations {
        self.declarations
    }

    pub(crate) fn core(&self) -> &Core {
        self.core
    }
}

impl<'a> Handler<'a> {
    /// A handler over a core and the declarations of the behaviors it
    /// runs, which allows every caller everything (`"allowAll"`).
    pub fn new(core: &'a Core, declarations: &'a Declarations) -> Self {
        Handler {
            prepared: None,
            cache: None,
            core,
            declarations,
            policy: &ALLOW_ALL,
            reading: Reading::default(),
            sources: Sources::None,
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: None,
        }
    }

    /// Like [`Self::new`], with a host cache for the versions the store
    /// reads each transaction. [`Self::run`] remains a pure function and
    /// never consults the cache.
    pub fn cached(
        core: &'a Arc<Core>,
        declarations: &'a Arc<Declarations>,
        cache: &'a LiveCache,
    ) -> Self {
        let mut handler = Self::new(core, declarations);
        handler.cache = Some((cache, core, declarations));
        handler
    }

    pub(crate) fn prepare_versions(&self, namespace: &str, versions: Vec<Version>) -> PreparedLive {
        if let Some((cache, core, declarations)) = self.cache {
            // These are the exact core and declarations supplied to cached.
            let versions: Arc<[Version]> = versions.into();
            if let Some(prepared) =
                cache.prepare(self, core, declarations, namespace, versions.clone())
            {
                return prepared;
            }
            return self.prepare_live(&versions);
        }
        self.prepare_live(&versions)
    }

    /// Enables Cranelift JIT acceleration with a fresh per-handler cache.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    #[must_use]
    pub fn with_jit(mut self) -> Self {
        self.jit = Some(Arc::new(crate::jit::JitCache::new()));
        self
    }

    /// Enables Cranelift JIT acceleration sharing a caller-managed cache
    /// across requests.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    #[must_use]
    pub fn with_jit_cache(mut self, cache: Arc<crate::jit::JitCache>) -> Self {
        self.jit = Some(cache);
        self
    }

    /// The JIT cache attached to this handler, if any.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub fn jit_cache(&self) -> Option<&Arc<crate::jit::JitCache>> {
        self.jit.as_ref()
    }

    /// Pre-validates a raw JSON create request body directly from `&[u8]`
    /// through the Cranelift zero-DOM kernel when JIT acceleration is attached.
    ///
    /// Returns `Ok(None)` when JIT is not attached so transports can fall back
    /// to standard DOM decoding; returns `Ok(Some(issues))` when zero-DOM
    /// validation ran (empty `issues` indicates a structurally valid payload).
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub fn validate_create_bytes(
        &self,
        model: &Model,
        body: &[u8],
    ) -> Result<Option<Vec<ValidationIssue>>, superschematic_dataplane_jit::DataplaneError> {
        let Some(jit) = &self.jit else {
            return Ok(None);
        };
        let compiled = jit.compile_model(model)?;
        compiled
            .validate_json_bytes_to_issues(model, body)
            .map(Some)
    }

    /// The handler with the access policy it asks.
    #[must_use]
    pub fn with_policy(mut self, policy: &'a Policy) -> Self {
        self.policy = policy;
        self
    }

    /// The handler with how it asks its store for what a list, a unique
    /// field and a relation's delete read: every row, as development mode
    /// does (the default), or the store's own queries, as runtime mode's
    /// store answers them.
    #[must_use]
    pub fn with_reading(mut self, reading: Reading) -> Self {
        self.reading = reading;
        self
    }

    /// The handler of a host that runs a Formulas field's source (#1314),
    /// with the sources it refuses, each with why (one that does not
    /// compile, one that is no function). A define takes a field that
    /// gives a source only from such a host, and none of the sources
    /// listed. Without it the host has no evaluator, and a define refuses
    /// every field that gives a source.
    #[must_use]
    pub fn with_formula_sources(mut self, refused: &'a BTreeMap<String, String>) -> Self {
        self.sources = Sources::Refused(refused);
        self
    }

    /// The handler of a host in one process that runs a Formulas field's
    /// source (#1314) in the host loop ([`crate::serve_publishing`],
    /// [`crate::run_due`]): a define takes a source the evaluator does not
    /// refuse, and a request that leaves a row with a stale formula settles
    /// the row's sources in its own transaction, as `caller`, which a settle
    /// gives the permission the type's config names.
    #[must_use]
    pub fn with_formulas(mut self, runner: &'a dyn FormulaRunner, caller: &'a Caller) -> Self {
        self.sources = Sources::Runner(crate::settle::Settling { runner, caller });
        self
    }

    /// What the host loop settles formulas with, if anything.
    pub(crate) fn settling(&self) -> Option<crate::settle::Settling<'a>> {
        match self.sources {
            Sources::Runner(settling) => Some(settling),
            Sources::None | Sources::Refused(_) => None,
        }
    }

    /// How the handler asks its store for a list, a unique field and a
    /// relation's delete.
    pub fn reading(&self) -> Reading {
        self.reading
    }

    /// The access policy the handler asks.
    pub fn policy(&self) -> &Policy {
        self.policy
    }

    fn validate_own_fields(
        &self,
        model: &Model,
        data: &Map<String, Value>,
        mode: Mode,
    ) -> (Map<String, Value>, Vec<ValidationIssue>) {
        let (stored, mut issues) = self.own_fields(model, data, mode);
        issues.extend(audience::members_issues(model, &stored));
        (stored, issues)
    }

    fn own_fields(
        &self,
        model: &Model,
        data: &Map<String, Value>,
        mode: Mode,
    ) -> (Map<String, Value>, Vec<ValidationIssue>) {
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        if let Some(jit) = &self.jit {
            return jit.own_fields(model, data, mode);
        }
        validate::own_fields(model, data, mode)
    }

    fn validate_patched_fields(
        &self,
        model: &Model,
        before: &Map<String, Value>,
        patch: &Map<String, Value>,
    ) -> Result<validate::Patched, Vec<ValidationIssue>> {
        let patched = self.patched(model, before, patch)?;
        let issues = audience::members_issues(model, &patched.patch);
        if issues.is_empty() {
            Ok(patched)
        } else {
            Err(issues)
        }
    }

    fn patched(
        &self,
        model: &Model,
        before: &Map<String, Value>,
        patch: &Map<String, Value>,
    ) -> Result<validate::Patched, Vec<ValidationIssue>> {
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        if let Some(jit) = &self.jit {
            return jit.patched(model, before, patch);
        }
        validate::patched(model, before, patch)
    }

    fn filter_kept<'r>(
        &self,
        model: &Model,
        conds: &[filter::Cond],
        rows: &'r [StoredRow],
        reach: &BTreeMap<String, &[StoredRow]>,
    ) -> Vec<&'r StoredRow> {
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        if let Some(jit) = &self.jit {
            if let Some(kernel) = jit.compile_filter(model, conds) {
                return kernel.filter_rows(rows);
            }
        }
        #[cfg(not(all(feature = "jit", not(target_arch = "wasm32"))))]
        let _ = model;
        rows.iter()
            .filter(|row| filter::keeps(conds, row, reach))
            .collect()
    }

    /// Runs a request over the store's answers so far: the reads it needs,
    /// or its response and the unit to apply. A pure function of its
    /// inputs, so a host resumes a request by running it again with more
    /// answers.
    pub fn run(&self, request: &Request, context: &Context, answers: &StoreAnswers) -> HandlerStep {
        // A host driving the pure interface gives us the versions on the
        // wire. Resolve them once for the whole run, including UUID lookup
        // and every item of a batch.
        let Some(StoreAnswer::Live(versions)) = answers.get(&StoreRead::Live) else {
            return self.resume(request, context, answers);
        };
        let mut handler = self.clone();
        handler.prepared = Some(self.prepare_live(versions));
        handler.resume(request, context, answers)
    }

    /// Resume with the live answer, if given, already resolved. The
    /// in-process host loop carries it across read rounds and batch items.
    pub(crate) fn resume(
        &self,
        request: &Request,
        context: &Context,
        answers: &StoreAnswers,
    ) -> HandlerStep {
        if let Request::Batch {
            items,
            offset,
            total,
        } = request
        {
            return self.batch(items, *offset, *total, context, answers);
        }
        self.run_one(request, context, answers)
    }

    /// Runs one request that is no batch: a request alone, or a batch's
    /// item.
    pub(crate) fn run_one(
        &self,
        request: &Request,
        context: &Context,
        answers: &StoreAnswers,
    ) -> HandlerStep {
        let mut reads = Reads {
            answers,
            need: IndexedReads::default(),
        };
        if let Err(refusal) = self.admit(request, context) {
            return refused(refusal);
        }
        let named = self.named_as_stored(request);
        let outcome = match named.as_ref().unwrap_or(request) {
            Request::Define { document } => self.define(document, context),
            Request::Publish {
                type_name,
                discard,
                renames,
            } => crate::publish::publish(self, context, type_name, *discard, renames, &mut reads),
            Request::Describe { type_name } => self.describe(type_name, &mut reads),
            Request::Get { type_name, id } => self.get(type_name, id, context, &mut reads),
            Request::Lookup { type_name, key } => self.lookup(type_name, key, context, &mut reads),
            Request::Create {
                type_name,
                data,
                params,
            } => self.create(type_name, data, params, context, &mut reads),
            Request::Update {
                type_name,
                id,
                patch,
                preconditions,
                expected_version,
            } => self.update(
                type_name,
                id,
                patch,
                preconditions,
                *expected_version,
                context,
                &mut reads,
            ),
            Request::Upsert {
                type_name,
                key,
                data,
                params,
            } => self.upsert(type_name, key, data, params, context, &mut reads),
            Request::Delete {
                type_name,
                id,
                preconditions,
                expected_version,
            } => self.delete(
                type_name,
                id,
                preconditions,
                *expected_version,
                context,
                &mut reads,
            ),
            Request::Restore {
                type_name,
                id,
                patch,
                preconditions,
                expected_version,
            } => self.restore(
                type_name,
                id,
                patch,
                preconditions,
                *expected_version,
                context,
                &mut reads,
            ),
            Request::List {
                type_name,
                filter,
                sort,
                limit,
                cursor,
                deleted,
            } => self.list(
                type_name,
                filter,
                sort,
                (*limit, cursor.as_deref(), *deleted),
                context,
                &mut reads,
            ),
            Request::Aggregate {
                type_name,
                filter,
                group_by,
                measures,
                time_zone,
                limit,
                cursor,
            } => self.aggregate(
                type_name,
                filter,
                (group_by, measures, time_zone.as_deref()),
                (*limit, cursor.as_deref()),
                context,
                &mut reads,
            ),
            Request::Operation {
                type_name,
                id,
                use_id,
                operation,
                params,
                preconditions,
                expected_version,
            } => self.command(
                type_name,
                Action::Operation {
                    key: id.clone(),
                    use_id: use_id.clone(),
                    operation: operation.clone(),
                    params: object_or_empty(params),
                },
                preconditions,
                *expected_version,
                context,
                &mut reads,
            ),
            Request::TableOperation {
                type_name,
                use_id,
                operation,
                params,
            } => self.command(
                type_name,
                Action::TableOperation {
                    use_id: use_id.clone(),
                    operation: operation.clone(),
                    params: object_or_empty(params),
                },
                &Map::new(),
                None,
                context,
                &mut reads,
            ),
            Request::Deadline {
                type_name,
                id,
                use_id,
                name,
                at,
                payload,
            } => self.deadline(
                type_name, id, use_id, name, *at, payload, context, &mut reads,
            ),
            Request::Change {
                type_name,
                id,
                change,
                seq,
            } => self.change(type_name, id, change, *seq, context, &mut reads),
            Request::Types => self.types(context, &mut reads),
            Request::Tools => self.tools(context, &mut reads),
            Request::Signal {
                type_name,
                id,
                behavior,
                name,
                data,
            } => self.signal(type_name, id, behavior, name, data, context, &mut reads),
            Request::NamespaceOperation {
                behavior,
                operation,
                params,
            } => self.namespace_operation(behavior, operation, params, context, &mut reads),
            Request::Batch { .. } => Err(Refusal::invalid_argument(
                "a batch's item is a create, an update, an upsert, a delete, a restore or an operation, not a batch",
            )),
        };
        outcome.unwrap_or_else(refused)
    }

    /// The request with its row's id as the store has it, when the caller
    /// wrote a UUID key hyphenated (#1360): the core compares keys, locks
    /// them and has a row name another by its text. None for any other, a
    /// text key that looks like a UUID among them, and while the store has
    /// not answered what the key is, for which the request waits itself.
    fn named_as_stored(&self, request: &Request) -> Option<Request> {
        let (type_name, id) = request.row()?;
        let id = uuid_of(id).filter(|_| id.len() == 36).map(base62)?;
        let live = self.prepared.as_ref()?.0.as_ref().ok()?;
        if live.models.get(type_name)?.key.kind != Kind::Uuid {
            return None;
        }
        let mut named = request.clone();
        *named.row_mut()? = id;
        Some(named)
    }

    /// Every type's live version, read; `Ok(None)` while the store has not
    /// answered.
    pub(crate) fn live(&self, reads: &mut Reads<'_>) -> Result<Option<Arc<Live>>, Refusal> {
        if let Some(prepared) = &self.prepared {
            return prepared.0.clone().map(Some);
        }
        reads.ask(StoreRead::Live);
        Ok(None)
    }

    pub(crate) fn prepare_live(&self, versions: &[Version]) -> PreparedLive {
        PreparedLive(self.resolve_live(versions).map(Arc::new))
    }

    fn resolve_live(&self, versions: &[Version]) -> Result<Live, Refusal> {
        let mut live = Live::default();
        for version in versions {
            if let Some(service) = &version.borrowed {
                let mut model = document::read_live(&version.document, self.declarations, true)
                    .map_err(|refusal| {
                        Refusal::internal(format!(
                            "{service}'s {} does not read: {}",
                            version.type_name, refusal.message
                        ))
                    })?;
                follow(&mut model, version);
                live.borrowed
                    .insert(version.type_name.clone(), service.clone());
                live.models.insert(version.type_name.clone(), model);
                continue;
            }
            // A store that holds no row to an audience reads the version as
            // it reads its rows, and says so (Live::held).
            let stripped = match self.reading {
                Reading::Rows => document::without_audience(&version.document).map(Arc::new),
                Reading::Queries => None,
            };
            let document = stripped.as_ref().unwrap_or(&version.document);
            let mut model =
                document::read_live(document, self.declarations, false).map_err(|refusal| {
                    Refusal::internal(format!(
                        "the stored version {} of {} no longer reads: {}",
                        version.version, version.type_name, refusal.message
                    ))
                })?;
            follow(&mut model, version);
            if stripped.is_some()
                && version
                    .document
                    .pointer(&format!("{}/audience", model.at))
                    .is_some_and(|audience| !audience.is_null())
            {
                live.unheld = Some(version.type_name.clone());
            }
            live.versions
                .insert(version.type_name.clone(), version.version);
            live.models.insert(version.type_name.clone(), model);
        }
        live.resolve(self.core);
        if self.reading == Reading::Queries {
            live.keeps = live
                .served()
                .filter(|(_, model)| model.field(bridge::DELETE_STAMPS[0]).is_some())
                .map(|(name, _)| name.clone())
                .collect();
        }
        Ok(live)
    }

    /// The core's define check of a type's uses and configs.
    pub(crate) fn define_check(&self, model: &Model, context: &Context) -> Result<(), Refusal> {
        if model.audience.is_some() && self.reading == Reading::Rows {
            return Err(document_refusal(
                &model.name,
                vec![superschematic_rules::SchemaIssue::new(
                    format!("{}/audience", model.at),
                    "development mode holds no row to an audience, so it takes no type that declares one: take the audience off while the type is developed here, or publish the document in runtime mode, which holds each row to it",
                )],
            ));
        }
        if self.reading == Reading::Rows && !model.table_features.is_empty() {
            return Err(document_refusal(
                &model.name,
                crate::document::TABLE_FEATURES
                    .iter()
                    .filter(|(member, _)| model.table_features.contains(member))
                    .map(|(member, decorator)| {
                        superschematic_rules::SchemaIssue::new(
                            format!("{}/{member}", model.at),
                            format!("development mode keeps rows in JSON columns and none of the tables {decorator} asks for, so it takes no type that declares it: take the decorator off while the type is developed here, or publish the document in runtime mode, which serves it"),
                        )
                    })
                    .collect(),
            ));
        }
        let command = Command::new(context.caller.clone(), context.now, Action::Define)
            .with_namespace(context.namespace());
        match self.core.run(
            &model.spec(),
            &command,
            &superschematic_rules::Answers::new(),
        ) {
            Step::Done(Outcome::Refused(refusal)) => Err(refusal),
            Step::Done(Outcome::Changed(_)) => crate::publish::derived_own_secret_check(model)
                .and_then(|()| crate::publish::formulas_secret_check(model))
                .and_then(|()| crate::publish::answered_secret_check(model))
                .and_then(|()| crate::publish::ordered_within_check(model))
                .and_then(|()| crate::publish::formulas_source_check(model, self.sources)),
            other => Err(Refusal::internal(format!(
                "the define check of {} asked for {other:?}",
                model.name
            ))),
        }
    }

    fn define(&self, document: &Value, context: &Context) -> Result<HandlerStep, Refusal> {
        let model = document::read(document, self.declarations)?;
        self.ask(
            context.namespace(),
            &context.caller,
            AccessAction::Define,
            &model.name,
            None,
        )?;
        self.define_check(&model, context)?;
        Ok(done(
            json!({"type": model.name, "defined": true}),
            vec![StoreWrite::PutDraft {
                type_name: model.name.clone(),
                document: document.clone(),
            }],
        ))
    }

    fn describe(&self, type_name: &str, reads: &mut Reads<'_>) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.published(type_name)?;
        let version = live.versions.get(type_name).copied().unwrap_or_default();
        Ok(done(
            crate::describe::describe(model, version, self.declarations),
            Vec::new(),
        ))
    }

    fn get(
        &self,
        type_name: &str,
        id: &str,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let live = self.live(reads)?;
        let row = reads.row(type_name, id);
        let (Some(live), Some(row)) = (live, row) else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let reader = live.reader(&context.caller);
        let row = held(model, id, row, reader.as_ref(), &Need::Read)?;
        let Some(views) = self.views(&live, model, &[row], context, reads)? else {
            return Ok(take(reads).wait());
        };
        let view = views.into_iter().next().unwrap_or_default();
        Ok(done(
            with_view(filter::render(model, row), view),
            Vec::new(),
        ))
    }

    /// Answers the row a unique key's values name (#1315), as a get
    /// answers it. The key field reads the row by its id; any other unique
    /// key reads the type's rows in development mode and the key's holders
    /// in runtime mode ([`StoreRead::Holders`], the unique index's read),
    /// each value compared as a list's `eq` compares it.
    fn lookup(
        &self,
        type_name: &str,
        key: &Map<String, Value>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let by = lookup_key(model, key)?;
        let reader = live.reader(&context.caller);
        let Some(found) = self.holder(model, &by, reader.as_ref(), reads) else {
            return Ok(take(reads).wait());
        };
        let row = found.ok_or_else(|| {
            let shown: Vec<String> = key
                .iter()
                .map(|(name, value)| format!("{name} {value}"))
                .collect();
            Refusal::not_found(format!("no {type_name} holds {}", shown.join(" and ")))
        })?;
        let Some(views) = self.views(&live, model, &[row], context, reads)? else {
            return Ok(take(reads).wait());
        };
        let view = views.into_iter().next().unwrap_or_default();
        Ok(done(
            with_view(filter::render(model, row), view),
            Vec::new(),
        ))
    }

    /// The row that holds a unique key's values and the caller may read;
    /// the outer `None` while the store has not answered.
    fn holder<'r>(
        &self,
        model: &Model,
        by: &LookupBy,
        reader: Option<&Reader>,
        reads: &mut Reads<'r>,
    ) -> Option<Option<&'r StoredRow>> {
        let type_name = model.name.as_str();
        let found: Option<&StoredRow> = match by {
            LookupBy::Id(id) => reads.row(type_name, id)?,
            LookupBy::Fields(fields) => match self.reading {
                Reading::Rows => {
                    let rows = reads.rows(type_name)?;
                    rows.iter().find(|row| {
                        fields.iter().all(|(name, kind, value)| {
                            row.data
                                .get(name)
                                .filter(|held| !held.is_null())
                                .is_some_and(|held| {
                                    filter::compare(kind, held, value) == Some(Ordering::Equal)
                                })
                        })
                    })
                }
                Reading::Queries => {
                    let rows = reads.queried(StoreRead::Holders {
                        type_name: type_name.to_owned(),
                        values: fields
                            .iter()
                            .map(|(name, _, value)| (name.clone(), value.clone()))
                            .collect(),
                        predicate: None,
                        row: Map::new(),
                        reader: reader.cloned(),
                    })?;
                    rows.first()
                }
            },
        };
        Some(found.filter(|row| audience::reads(model, row, reader)))
    }

    /// Updates the row that holds a unique key's values, and creates one
    /// that does when there is none (#1315). A row that holds them and that
    /// the caller may not read is none to it, and its create then meets the
    /// row's unique key as any create does.
    fn upsert(
        &self,
        type_name: &str,
        key: &Map<String, Value>,
        data: &Map<String, Value>,
        params: &Map<String, Value>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let by = lookup_key(model, key)?;
        if let Some(name) = key.keys().find(|name| data.contains_key(*name)) {
            return Err(Refusal::invalid_argument(format!(
                "upsert of {type_name}: {name} is given by the key, and data names it again"
            )));
        }
        let reader = live.reader(&context.caller);
        let Some(found) = self.holder(model, &by, reader.as_ref(), reads) else {
            return Ok(take(reads).wait());
        };
        match found {
            Some(row) => {
                let id = row.id.clone();
                self.update(type_name, &id, data, &Map::new(), None, context, reads)
            }
            None => {
                let mut whole = key.clone();
                whole.extend(data.clone());
                self.create(type_name, &whole, params, context, reads)
            }
        }
    }

    /// The key a create writes: the one its data names, in its stored form,
    /// or one the host drew when the key is the host's to make.
    fn key_of(
        model: &Model,
        data: &Map<String, Value>,
        context: &Context,
    ) -> Result<String, ValidationIssue> {
        let path = format!("/{}", model.key.name);
        match data.get(&model.key.name).filter(|value| !value.is_null()) {
            Some(Value::String(given)) if model.key.kind == Kind::Uuid => {
                uuid_of(given).map(base62).ok_or_else(|| {
                    ValidationIssue::new(
                        &path,
                        "format",
                        format!(
                            "{} must be a UUID, hyphenated or in its base62 form",
                            model.key.name
                        ),
                    )
                })
            }
            Some(Value::String(given)) if !given.is_empty() => Ok(given.clone()),
            Some(_) => Err(ValidationIssue::new(
                &path,
                "type",
                format!("{} must be a string", model.key.name),
            )),
            None if model.key.auto => Ok(base62(if model.key.by_time {
                at_time(context.id, context.now)
            } else {
                context.id
            })),
            None if model.key.kind == Kind::Text => Ok(hyphenate(context.id)),
            None => Err(ValidationIssue::new(
                &path,
                "required",
                format!("{} is required", model.key.name),
            )),
        }
    }

    /// The issues a write's relations have: each member that names a row of
    /// its target that does not exist, as a foreign key refuses it. A row
    /// the caller may not read is one that does not exist for it, and so is
    /// a parent the row inherits its audience from that the caller may not
    /// write; one it reads and lacks the level to write is refused, naming
    /// the level (#1324). A member that names the row it held `before` asks
    /// nothing of the caller. Asks for each target row it needs.
    fn relation_issues(
        live: &Live,
        model: &Model,
        own: &Map<String, Value>,
        before: Option<&Map<String, Value>>,
        reader: Option<&Reader>,
        reads: &mut Reads<'_>,
    ) -> Result<Vec<ValidationIssue>, Refusal> {
        let mut issues = Vec::new();
        for field in &model.fields {
            let (Some(relation), Some(Value::String(key))) =
                (&field.relation, own.get(&field.name))
            else {
                continue;
            };
            let Some(found) = reads.row(&relation.target, key) else {
                continue;
            };
            let kept = before
                .and_then(|before| before.get(&field.name))
                .is_some_and(|held| names_row(held, key));
            let missing = match (found, live.models.get(&relation.target)) {
                (None, _) => true,
                (Some(row), Some(target)) if !kept => {
                    let inherits = model
                        .audience
                        .as_ref()
                        .and_then(|audience| audience.parent.as_ref())
                        .is_some_and(|parent| parent.member == field.name);
                    let need = if inherits { Need::Write } else { Need::Read };
                    match audience::reach(target, &row.data, reader, &need) {
                        Reach::Held => false,
                        Reach::Hidden => true,
                        Reach::Lacks(level) => {
                            return Err(audience::lacks(&target.name, key, &level))
                        }
                    }
                }
                _ => false,
            };
            if missing {
                issues.push(ValidationIssue::new(
                    format!("/{}", field.name),
                    "relation",
                    format!(
                        "{} points at {} {key}, which does not exist",
                        relation.name, relation.target
                    ),
                ));
            }
        }
        Ok(issues)
    }

    /// The refusal of a write whose unique fields another row holds, as a
    /// unique index refuses it: `conflict`, naming the row when the caller
    /// may read it. `rows` holds, for each unique
    /// key of the model in its order, the rows it is held to
    /// ([`Reads::unique_rows`]).
    fn unique_conflict(
        model: &Model,
        id: &str,
        data: &Map<String, Value>,
        rows: &[&[StoredRow]],
        reader: Option<&Reader>,
    ) -> Option<Refusal> {
        for (index, unique) in model.uniques.iter().enumerate() {
            let rows = rows.get(index).copied().unwrap_or_default();
            let values: Option<Vec<&Value>> = unique
                .fields
                .iter()
                .map(|name| data.get(name).filter(|value| !value.is_null()))
                .collect();
            // A unique key with a field of no value holds no row's, as
            // NULLs are distinct to a unique index.
            let Some(values) = values else {
                continue;
            };
            let holder = rows.iter().find(|row| {
                row.id != id
                    && unique.fields.iter().zip(&values).all(|(name, value)| {
                        row.data
                            .get(name)
                            .is_some_and(|held| crate::values::same(held, value))
                    })
            });
            if let Some(holder) = holder {
                return Some(taken(model, &unique.fields, &values, holder, reader));
            }
        }
        None
    }

    fn create(
        &self,
        type_name: &str,
        data: &Map<String, Value>,
        params: &Map<String, Value>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let mut own_data = data.clone();
        let key = Self::key_of(model, data, context);
        own_data.shift_remove(&model.key.name);
        if own_data.get("createdBy").is_none_or(Value::is_null)
            && !context.caller.subject.is_empty()
        {
            if let Some(field) = model.field("createdBy") {
                if !field.list && (field.relation.is_none() || field.is_foreign_key()) {
                    let valid = match field.kind {
                        Kind::Text => true,
                        Kind::Uuid => uuid_of(&context.caller.subject).is_some(),
                        _ => false,
                    };
                    if valid {
                        own_data.insert(
                            "createdBy".into(),
                            Value::String(context.caller.subject.clone()),
                        );
                    }
                }
            }
        }
        let (own, mut issues) = self.validate_own_fields(model, &own_data, Mode::Create);
        let id = match key {
            Ok(id) => id,
            Err(issue) => {
                issues.insert(0, issue);
                String::new()
            }
        };
        if !issues.is_empty() {
            return Err(Refusal::invalid_instance(type_name, issues));
        }
        let reader = live.reader(&context.caller);
        let relation = Self::relation_issues(&live, model, &own, None, reader.as_ref(), reads)?;
        let held = reads.row(type_name, &id);
        let rows = reads.unique_rows(self.reading, model, &own);
        if reads.waiting() {
            return Ok(take(reads).wait());
        }
        if !relation.is_empty() {
            return Err(Refusal::invalid_instance(type_name, relation));
        }
        if let Some(Some(_)) = held {
            return Err(Refusal::new(
                Code::Conflict,
                format!("{type_name} {id} already exists"),
            ));
        }
        if let Some(conflict) =
            Self::unique_conflict(model, &id, &own, &rows.unwrap_or_default(), reader.as_ref())
        {
            return Err(conflict);
        }
        let action = Action::Create {
            id: Some(id.clone()),
            own,
            params: params.clone(),
        };
        self.run_core(
            &live,
            model,
            action,
            &Map::new(),
            context,
            reads,
            |changed| render_written(model, &changed.rows, &id),
        )
        .map(|step| resolved(step, model, &id))
    }

    #[allow(clippy::too_many_arguments)]
    fn update(
        &self,
        type_name: &str,
        id: &str,
        patch: &Map<String, Value>,
        preconditions: &Map<String, Value>,
        expected_version: Option<i64>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let live = self.live(reads)?;
        let row = reads.row(type_name, id);
        let (Some(live), Some(row)) = (live, row) else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let reader = live.reader(&context.caller);
        let row = held(model, id, row, reader.as_ref(), &Need::Write)?;
        check_version(type_name, id, row.version, expected_version)?;
        self.write_patch(
            &live,
            model,
            RowPatch {
                kind: PatchKind::Update,
                id,
                before: row,
                patch,
                preconditions,
            },
            context,
            reader.as_ref(),
            reads,
        )
    }

    // Update and restore have different read and access rules. Once the
    // caller holds the row, apply the same relations, sharing and uniqueness
    // checks before running the core. A restore re-enters every unique index,
    // even when the caller supplies no patch.
    fn write_patch(
        &self,
        live: &Live,
        model: &Model,
        change: RowPatch<'_>,
        context: &Context,
        reader: Option<&Reader>,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let RowPatch {
            kind,
            id,
            before,
            patch,
            preconditions,
        } = change;
        let type_name = model.name.as_str();
        let (patch, merged) = if kind == PatchKind::Restore && patch.is_empty() {
            (Map::new(), before.data.clone())
        } else {
            let validate::Patched { patch, fields } = self
                .validate_patched_fields(model, &before.data, patch)
                .map_err(|issues| Refusal::invalid_instance(type_name, issues))?;
            (patch, fields)
        };
        let relation =
            Self::relation_issues(live, model, &patch, Some(&before.data), reader, reads)?;
        let touches_unique = kind == PatchKind::Restore
            || model.uniques.iter().any(|unique| {
                unique.predicate.is_some()
                    || unique.fields.iter().any(|name| patch.contains_key(name))
            });
        let rows = if touches_unique {
            reads.unique_rows(self.reading, model, &merged)
        } else {
            Some(Vec::new())
        };
        if reads.waiting() {
            return Ok(take(reads).wait());
        }
        if !relation.is_empty() {
            return Err(Refusal::invalid_instance(type_name, relation));
        }
        audience::hold_sharing(
            model,
            before,
            &patch,
            &context.caller,
            reader,
            self.core.matcher(),
        )?;
        if let Some(conflict) =
            Self::unique_conflict(model, id, &merged, &rows.unwrap_or_default(), reader)
        {
            return Err(conflict);
        }
        let key = id.to_owned();
        let action = match kind {
            PatchKind::Update => Action::Update {
                key,
                patch,
                list_ops: Default::default(),
            },
            PatchKind::Restore => Action::Restore { key, patch },
        };
        self.run_core(
            live,
            model,
            action,
            preconditions,
            context,
            reads,
            |changed| render_written(model, &changed.rows, id),
        )
        .map(|step| resolved(step, model, id))
    }

    /// The rows a delete of some rows reaches through the relations that
    /// point at them, as a table's foreign keys answer it; `Ok(None)` while
    /// the store has not answered every referring type's rows. A relation
    /// that restricts the delete names the row it keeps when `reader` may
    /// read it.
    pub(crate) fn cascade(
        live: &Live,
        start: &[(String, String)],
        skip: &BTreeSet<(String, String)>,
        reading: Reading,
        reader: Option<&Reader>,
        reads: &mut Reads<'_>,
    ) -> Result<Option<Cascade>, Refusal> {
        let mut cascade = Cascade::default();
        let mut seen: BTreeSet<(String, String)> = start.iter().cloned().collect();
        seen.extend(skip.iter().cloned());
        let mut queue: Vec<(String, String)> = start.to_vec();
        let mut nulled: BTreeMap<(String, String), (StoredRow, StoredRow)> = BTreeMap::new();
        while let Some((target, id)) = queue.pop() {
            for (referrer, member, on_delete) in live.referrers(&target) {
                let Some(rows) = reads.reached(reading, &referrer, &member, &target, &id) else {
                    continue;
                };
                for row in rows {
                    let at = (referrer.clone(), row.id.clone());
                    if seen.contains(&at)
                        || !row
                            .data
                            .get(&member)
                            .is_some_and(|held| names_row(held, &id))
                    {
                        continue;
                    }
                    match on_delete {
                        OnDelete::Cascade => {
                            nulled.remove(&at);
                            seen.insert(at.clone());
                            queue.push(at);
                            cascade.deleted.push((referrer.clone(), row.clone()));
                        }
                        OnDelete::SetNull => {
                            let entry = nulled
                                .entry(at)
                                .or_insert_with(|| (row.clone(), row.clone()));
                            entry.1.data.shift_remove(&member);
                        }
                        OnDelete::Restrict => {
                            let shown = live
                                .models
                                .get(&referrer)
                                .is_none_or(|model| audience::reads(model, row, reader));
                            let mut details = Map::new();
                            details.insert("type".into(), Value::String(referrer.clone()));
                            if shown {
                                details.insert("id".into(), Value::String(row.id.clone()));
                            }
                            let by = if shown {
                                format!("{referrer} {}", row.id)
                            } else {
                                format!("a row of {referrer}")
                            };
                            return Err(Refusal {
                                details: Some(Box::new(details)),
                                ..Refusal::new(
                                    Code::Conflict,
                                    format!(
                                        "{by} refers to {target} {id} through {member}, whose relation restricts its delete"
                                    ),
                                )
                            });
                        }
                    }
                }
            }
        }
        if reads.waiting() {
            return Ok(None);
        }
        cascade.nulled = nulled
            .into_iter()
            .map(|((type_name, _), (before, after))| (type_name, before, after))
            .collect();
        Ok(Some(cascade))
    }

    /// The writes of a cascade: each row it deletes and each it clears, and
    /// the changes their types' change queues hear.
    pub(crate) fn cascade_writes(
        live: &Live,
        cascade: &Cascade,
        at: i64,
        by: Option<&str>,
    ) -> Vec<StoreWrite> {
        let mut writes = Vec::new();
        let mut heard = Vec::new();
        for (type_name, row) in &cascade.deleted {
            writes.push(StoreWrite::Delete {
                type_name: type_name.clone(),
                id: row.id.clone(),
                expected: Some(row.version),
                by: by.map(str::to_owned),
                owned: BTreeMap::new(),
            });
            if live.hearing.contains(type_name) {
                heard.push(bridge::change_of(type_name, &row.id, at, Some(row), None));
            }
        }
        for (type_name, before, after) in &cascade.nulled {
            writes.push(StoreWrite::Update {
                type_name: type_name.clone(),
                id: before.id.clone(),
                expected: before.version,
                data: after.data.clone(),
                owned: after.owned.clone(),
            });
            if live.hearing.contains(type_name) {
                let mut moved = after.clone();
                moved.version += 1;
                heard.push(bridge::change_of(
                    type_name,
                    &before.id,
                    at,
                    Some(before),
                    Some(&moved),
                ));
            }
        }
        writes.extend(heard);
        writes
    }

    #[allow(clippy::too_many_arguments)]
    fn delete(
        &self,
        type_name: &str,
        id: &str,
        preconditions: &Map<String, Value>,
        expected_version: Option<i64>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let live = self.live(reads)?;
        let row = reads.row(type_name, id);
        let (Some(live), Some(row)) = (live, row) else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let reader = live.reader(&context.caller);
        let row = held(model, id, row, reader.as_ref(), &Need::Write)?;
        check_version(type_name, id, row.version, expected_version)?;
        let action = Action::Delete { key: id.to_owned() };
        // The rows the core deletes, the named one last (#1360): a behavior
        // may take others of the type along.
        let mut taken: Vec<(String, String)> = Vec::new();
        let step = self.run_core(
            &live,
            model,
            action,
            preconditions,
            context,
            reads,
            |changed| {
                taken.extend(
                    changed
                        .rows
                        .iter()
                        .filter(|(_, _, row)| row.is_none())
                        .map(|(type_name, id, _)| (type_name.clone(), id.clone())),
                );
                Value::Null
            },
        )?;
        let HandlerStep::Done(Done {
            response: Ok(_),
            mut unit,
        }) = step
        else {
            return Ok(step);
        };
        // What the relations of every row deleted reach, the rows deleted
        // together among them reaching none of each other.
        let Some(cascade) = Self::cascade(
            &live,
            &taken,
            &BTreeSet::new(),
            self.reading,
            reader.as_ref(),
            reads,
        )?
        else {
            return Ok(take(reads).wait());
        };
        // A row the caller may not read goes with the one it deletes, and is
        // not named.
        let named = |type_name: &str, row: &StoredRow| {
            live.models
                .get(type_name)
                .is_none_or(|model| audience::reads(model, row, reader.as_ref()))
        };
        let walked = bridge::walked(reads.answers, false);
        let along = taken
            .iter()
            .rev()
            .filter(|(t, key)| !(t == type_name && key == id))
            .filter(|(t, key)| {
                walked
                    .get(&(t.as_str(), key.as_str()))
                    .copied()
                    .or_else(|| row_of(reads.answers, t, key).flatten())
                    .is_some_and(|row| named(t, row))
            })
            .map(|(t, key)| json!({"type": t, "id": key}));
        let mut deleted = vec![json!({"type": type_name, "id": id})];
        deleted.extend(along);
        deleted.extend(
            cascade
                .deleted
                .iter()
                .filter(|(type_name, row)| named(type_name, row))
                .map(|(type_name, row)| json!({"type": type_name, "id": row.id})),
        );
        let by = (!context.caller.subject.is_empty()).then_some(context.caller.subject.as_str());
        unit.writes
            .extend(Self::cascade_writes(&live, &cascade, context.now, by));
        Ok(HandlerStep::Done(Done {
            response: Ok(json!({"deleted": deleted})),
            unit,
        }))
    }

    /// Restores a row a delete kept (#1360), held to what an update of it is
    /// held to: the caller writes the row, the patch is one an update takes,
    /// and the row's unique values, which another row may have taken since,
    /// are free again.
    #[allow(clippy::too_many_arguments)]
    fn restore(
        &self,
        type_name: &str,
        id: &str,
        patch: &Map<String, Value>,
        preconditions: &Map<String, Value>,
        expected_version: Option<i64>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        if !live.keeps.contains(type_name) {
            let why = if self.reading == Reading::Rows {
                "development mode deletes a row for good".to_owned()
            } else {
                format!("{type_name} has no deletedAt, so a delete of its rows is for good")
            };
            return Err(Refusal::not_found(format!(
                "{type_name} {id} is not a deleted row: {why}"
            )));
        }
        let Some(row) = reads.kept(type_name, id) else {
            return Ok(take(reads).wait());
        };
        let not_deleted = || Refusal::not_found(format!("{type_name} {id} is not a deleted row"));
        let reader = live.reader(&context.caller);
        let row = row.ok_or_else(not_deleted)?;
        match audience::reach(model, &row.data, reader.as_ref(), &Need::Write) {
            Reach::Held => {}
            Reach::Lacks(level) => return Err(audience::lacks(type_name, id, &level)),
            Reach::Hidden => return Err(not_deleted()),
        }
        check_version(type_name, id, row.version, expected_version)?;
        if let Some(stamp) = bridge::DELETE_STAMPS
            .iter()
            .find(|stamp| patch.contains_key(**stamp))
        {
            return Err(Refusal::invalid_instance(
                type_name,
                vec![ValidationIssue::new(
                    format!("/{stamp}"),
                    "kept",
                    format!("a restore clears {stamp} itself"),
                )],
            ));
        }
        self.write_patch(
            &live,
            model,
            RowPatch {
                kind: PatchKind::Restore,
                id,
                before: &bridge::unstamped(row),
                patch,
                preconditions,
            },
            context,
            reader.as_ref(),
            reads,
        )
    }

    fn list(
        &self,
        type_name: &str,
        filter_given: &Value,
        sort: &[Sort],
        (limit, cursor, deleted): (Option<usize>, Option<&str>, bool),
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let stamp = bridge::DELETE_STAMPS[0];
        if deleted && model.field(stamp).is_none() {
            return Err(Refusal::invalid_argument(format!(
                "list of {type_name}: it has no {stamp}, so it keeps no deleted rows"
            )));
        }
        let conds = filter::compile(model, &live.models, filter_given)?;
        self.ask_reached(&conds, context)?;
        // A list with no sort of a type whose rows a person orders reads
        // them in that order (#1316), and one of deleted rows reads the last
        // deleted first (#1360).
        let ordered = if !sort.is_empty() {
            Vec::new()
        } else if deleted {
            vec![Sort {
                field: stamp.to_owned(),
                desc: true,
            }]
        } else {
            filter::ordered_sort(model)
        };
        let sort = if sort.is_empty() { &ordered[..] } else { sort };
        let order = filter::ordering(model, sort)?;
        let limit = limit.unwrap_or(DEFAULT_LIMIT);
        if limit == 0 || limit > MAX_LIMIT {
            return Err(Refusal::invalid_argument(format!(
                "list of {type_name}: limit must be 1 to {MAX_LIMIT}"
            )));
        }
        let mut kept: Vec<&StoredRow> = match self.reading {
            // Development mode removes what a delete deletes.
            Reading::Rows if deleted => Vec::new(),
            Reading::Rows => {
                let Some(mut kept) = self.filtered(type_name, model, &conds, reads) else {
                    return Ok(take(reads).wait());
                };
                order.sort(&mut kept);
                if let Some(cursor) = cursor {
                    kept = order.after(kept, cursor, type_name)?;
                }
                kept
            }
            // The store answers the page itself, and one row past it,
            // which says whether more follow.
            Reading::Queries => {
                if let Some(cursor) = cursor {
                    order.read_cursor(cursor, type_name)?;
                }
                let Some(rows) = reads.queried(StoreRead::Page {
                    type_name: type_name.to_owned(),
                    filter: filter_given.clone(),
                    sort: sort.to_vec(),
                    cursor: cursor.map(str::to_owned),
                    limit: limit + 1,
                    reader: live.reader(&context.caller),
                    deleted,
                }) else {
                    return Ok(take(reads).wait());
                };
                rows.iter().collect()
            }
        };
        let more = kept.len() > limit;
        kept.truncate(limit);
        let next = if more {
            kept.last().map(|row| Value::String(order.cursor(row)))
        } else {
            None
        };
        // A computed field is of a live row alone.
        let shown: &[&StoredRow] = if deleted { &[] } else { &kept };
        let Some(mut views) = self.views(&live, model, shown, context, reads)? else {
            return Ok(take(reads).wait());
        };
        views.resize(kept.len(), Map::new());
        let items: Vec<Value> = kept
            .iter()
            .zip(views)
            .map(|(row, view)| with_view(filter::render(model, row), view))
            .collect();
        Ok(done(
            json!({"items": items, "next": next.unwrap_or(Value::Null)}),
            Vec::new(),
        ))
    }

    /// Asks the policy whether the caller may read each type a filter
    /// reaches through its relations, as it is asked of the type itself.
    fn ask_reached(&self, conds: &[filter::Cond], context: &Context) -> Result<(), Refusal> {
        let mut targets = Vec::new();
        filter::targets(conds, &mut targets);
        targets.iter().try_for_each(|target| {
            self.ask(
                context.namespace(),
                &context.caller,
                AccessAction::Read,
                target,
                None,
            )
        })
    }

    /// The rows of a type a compiled filter keeps, read as every row of the
    /// type and of each type a relation of the filter reaches; `None`
    /// while a read of them is still to be answered.
    fn filtered<'r>(
        &self,
        type_name: &str,
        model: &Model,
        conds: &[filter::Cond],
        reads: &mut Reads<'r>,
    ) -> Option<Vec<&'r StoredRow>> {
        let mut targets = Vec::new();
        filter::targets(conds, &mut targets);
        let rows = reads.rows(type_name);
        for target in &targets {
            reads.rows(target);
        }
        let rows = rows.filter(|_| !reads.waiting())?;
        let reach: BTreeMap<String, &[StoredRow]> = targets
            .iter()
            .map(|target| {
                (
                    target.clone(),
                    rows_of(reads.answers, target).unwrap_or_default(),
                )
            })
            .collect();
        Some(self.filter_kept(model, conds, rows, &reach))
    }

    /// Answers a page of a type's groups (#1318): the rows a filter keeps,
    /// folded by the fields named, in their keys' order.
    fn aggregate(
        &self,
        type_name: &str,
        filter_given: &Value,
        (group_by, measures, time_zone): (&[GroupBy], &[Measure], Option<&str>),
        (limit, cursor): (Option<usize>, Option<&str>),
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let conds = filter::compile(model, &live.models, filter_given)?;
        self.ask_reached(&conds, context)?;
        let plan = aggregate::compile(model, group_by, measures, time_zone)?;
        let limit = limit.unwrap_or(DEFAULT_LIMIT);
        if limit == 0 || limit > MAX_LIMIT {
            return Err(aggregate::refused(
                type_name,
                format!("limit must be 1 to {MAX_LIMIT}"),
            ));
        }
        let after = cursor.map(|cursor| plan.read_cursor(cursor)).transpose()?;
        let mut groups: Vec<aggregate::Group> = match self.reading {
            Reading::Rows => {
                let Some(kept) = self.filtered(type_name, model, &conds, reads) else {
                    return Ok(take(reads).wait());
                };
                let mut groups = plan.fold(&kept);
                if let Some(after) = &after {
                    groups.retain(|group| plan.compare(&group.key, after) == Ordering::Greater);
                }
                groups
            }
            // The store answers the page's groups itself, and one past it,
            // which says whether more follow.
            Reading::Queries => {
                let read = StoreRead::Groups {
                    type_name: type_name.to_owned(),
                    filter: filter_given.clone(),
                    group_by: group_by.to_vec(),
                    measures: measures.to_vec(),
                    time_zone: time_zone.map(str::to_owned),
                    cursor: cursor.map(str::to_owned),
                    limit: limit + 1,
                    reader: live.reader(&context.caller),
                };
                match reads.ask(read) {
                    Some(StoreAnswer::Groups(groups)) => groups.clone(),
                    _ => return Ok(take(reads).wait()),
                }
            }
        };
        let more = groups.len() > limit;
        groups.truncate(limit);
        let next = if more {
            groups.last().map(|group| Value::String(plan.cursor(group)))
        } else {
            None
        };
        let rendered: Vec<Value> = groups.iter().map(|group| plan.render(group)).collect();
        Ok(done(
            json!({"groups": rendered, "next": next.unwrap_or(Value::Null)}),
            Vec::new(),
        ))
    }

    /// Runs an operation of a row or of the table through the core and
    /// answers its result.
    fn command(
        &self,
        type_name: &str,
        action: Action,
        preconditions: &Map<String, Value>,
        expected_version: Option<i64>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let action = self.resolve_use(model, action)?;
        self.ask_operation(context.namespace(), model, &action, &context.caller)?;
        let reader = live.reader(&context.caller);
        if let Action::Operation {
            key,
            use_id,
            operation,
            params,
        } = &action
        {
            let needs = self.operation_needs(model, use_id, operation);
            // What only a level to edit allows, no share link does (#1360).
            if needs
                .as_ref()
                .is_some_and(|needs| audience::edits(model, needs))
            {
                audience::refuse_link(&context.caller, type_name, "change a row")?;
            }
            if expected_version.is_some() || audience::holds(model, reader.as_ref()) {
                let Some(row) = reads.row(type_name, key) else {
                    return Ok(take(reads).wait());
                };
                let needs = needs.unwrap_or(Need::Read);
                let row = held(model, key, row, reader.as_ref(), &needs)?;
                check_version(type_name, key, row.version, expected_version)?;
                self.hold_proposal(
                    &live,
                    model,
                    row,
                    (use_id, operation, params),
                    context,
                    reads,
                )?;
                if reads.waiting() {
                    return Ok(take(reads).wait());
                }
            }
        }
        self.run_core(
            &live,
            model,
            action,
            preconditions,
            context,
            reads,
            |changed| changed.changes.result.clone(),
        )
    }

    /// What an operation of a row needs of the row's audience; `None` for a
    /// type that declares none.
    fn operation_needs(&self, model: &Model, use_id: &str, operation: &str) -> Option<Need> {
        let audience = model.audience.as_ref()?;
        let behavior = model
            .use_of(use_id)
            .map_or("", |used| used.spec.behavior.as_str());
        let declared = self
            .declarations
            .get(behavior)
            .and_then(|declared| declared.operations.iter().find(|op| op.name == operation));
        Some(audience.operation_needs(behavior, operation, declared))
    }

    /// Holds a proposal of Revisions to what an update of its fields asks
    /// of the row's audience: its approval writes them, whoever settles it,
    /// so who may propose them is asked here (#1324). A row the patch names
    /// that is not there for the caller is answered as one no key holds.
    fn hold_proposal(
        &self,
        live: &Live,
        model: &Model,
        row: &StoredRow,
        (use_id, operation, params): (&str, &str, &Value),
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<(), Refusal> {
        let reader = live.reader(&context.caller);
        let revisions = model
            .use_of(use_id)
            .is_some_and(|used| used.spec.behavior == revisions::NAME);
        let Some(Value::Object(patch)) = params.get("patch") else {
            return Ok(());
        };
        if reader.is_none() || !revisions || operation != revisions::PROPOSE {
            return Ok(());
        }
        let (mut patch, _) = self.validate_own_fields(model, patch, Mode::Patch);
        // A relation to a type no audience holds is the core's to answer.
        patch.retain(|name, _| {
            model
                .field(name)
                .and_then(|field| field.relation.as_ref())
                .and_then(|relation| live.models.get(&relation.target))
                .is_none_or(|target| target.audience.is_some())
        });
        let issues =
            Self::relation_issues(live, model, &patch, Some(&row.data), reader.as_ref(), reads)?;
        let missing = issues
            .first()
            .and_then(|issue| model.field(issue.path.trim_start_matches('/')))
            .and_then(|field| field.relation.as_ref());
        if let Some(relation) = missing {
            return Err(Refusal::not_found(format!("{} not found", relation.target)));
        }
        audience::hold_sharing(
            model,
            row,
            &patch,
            &context.caller,
            reader.as_ref(),
            self.core.matcher(),
        )
    }

    /// Runs an operation of the namespace as a whole through the core (D77's
    /// primitive 3), on no type, over the live types that compose its
    /// behavior and that the caller may read, and answers its result.
    fn namespace_operation(
        &self,
        behavior: &str,
        operation: &str,
        params: &Value,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let writes = self
            .core
            .declaration(behavior)
            .and_then(|declared| declared.find_namespace_operation(operation))
            .map(|declared| declared.writes);
        // One the core does not run is its to refuse, after the policy is
        // asked as for a read.
        let asked = if writes == Some(true) {
            AccessAction::Write
        } else {
            AccessAction::Read
        };
        let namespace = context.namespace();
        self.ask_behavior(namespace, &context.caller, asked, behavior, operation)?;
        live.held()?;
        let reader = live.reader(&context.caller);
        if writes == Some(true) {
            audience::refuse_link(&context.caller, behavior, "write across the namespace")?;
        }
        // A write across the namespace names no row a caller was held to.
        if writes == Some(true) && reader.is_some() {
            if let Some(model) = live.models.values().find(|model| {
                model.audience.is_some()
                    && model.uses.iter().any(|used| used.spec.behavior == behavior)
                    && self.allows_in(namespace, &context.caller, AccessAction::Read, &model.name)
            }) {
                return Err(Refusal::forbidden(format!(
                    "{behavior}.{operation} writes across the namespace, and the rows of {} are held to an audience: only the host's own caller may run it",
                    model.name
                )));
            }
        }
        let command = Command::new(
            context.caller.clone(),
            context.now,
            Action::NamespaceOperation {
                behavior: behavior.to_owned(),
                operation: operation.to_owned(),
                params: object_or_empty(params),
            },
        )
        .with_request(context.request.clone())
        .with_namespace(namespace);
        let schema_read_op = self.namespace_schema_read_operation(behavior);
        let readable = |schema: &str| {
            self.allows_in(namespace, &context.caller, AccessAction::Read, schema)
                && schema_read_op.is_none_or(|read_op| {
                    self.allows_behavior_operation_in(
                        namespace,
                        &context.caller,
                        AccessAction::Read,
                        schema,
                        Some(behavior),
                        Some(read_op),
                    )
                })
                && (schema_read_op == Some(operation)
                    || self.allows_behavior_operation_in(
                        namespace,
                        &context.caller,
                        AccessAction::Read,
                        schema,
                        Some(behavior),
                        Some(operation),
                    ))
        };
        let bridge = Bridge {
            core: self.core,
            specs: &live.specs,
            hearing: &live.hearing,
            own: None,
            readable: Some(&readable),
            reading: self.reading,
            keeps: &live.keeps,
            namespace,
            holds: holds(&live, reader.as_ref(), Held::Every),
        };
        Ok(
            match bridge.run(&TypeSpec::new(""), &command, reads.answers) {
                Ran::Read(need) => {
                    for read in need {
                        reads.ask(read);
                    }
                    take(reads).wait()
                }
                Ran::Refused(refusal) => refused(refusal),
                Ran::Changed(changed) => {
                    let signals = crate::signals::published(
                        &live,
                        &changed.changes.signals,
                        context,
                        |type_name, id| signalled(&changed, reads.answers, type_name, id),
                    );
                    HandlerStep::Done(Done {
                        response: Ok(changed.changes.result.clone()),
                        unit: Unit {
                            writes: changed.writes,
                            signals,
                            ..Unit::default()
                        },
                    })
                }
            },
        )
    }

    /// The per-schema read operation that exposes a behavior's rows to
    /// cross-schema namespace operations (D77): `Comments`' `listMessages`, or
    /// for another behavior, its declared non-namespace read-only operation.
    fn namespace_schema_read_operation(&self, behavior: &str) -> Option<&str> {
        if behavior == comments::NAME {
            return Some(comments::LIST_MESSAGES);
        }
        if let Some(declared) = self.core.declaration(behavior) {
            if let Some(op) = declared
                .operations
                .iter()
                .find(|op| !op.writes && !op.namespace)
            {
                return Some(op.name.as_str());
            }
        }
        self.declarations.get(behavior).and_then(|declared| {
            declared
                .operations
                .iter()
                .find(|op| !op.writes)
                .map(|op| op.name.as_str())
        })
    }

    /// Runs a caller's signal through the core, which holds it to its
    /// declaration, and answers null: the unit carries what it sent.
    #[allow(clippy::too_many_arguments)]
    fn signal(
        &self,
        type_name: &str,
        id: &str,
        behavior: &str,
        name: &str,
        data: &Value,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let action = self.signal_action(model, behavior, id, name, data, context)?;
        let reader = live.reader(&context.caller);
        if audience::holds(model, reader.as_ref()) {
            let Some(row) = reads.row(type_name, id) else {
                return Ok(take(reads).wait());
            };
            let writes = matches!(&action, Action::Signal { use_id, .. } if model
                .use_of(use_id)
                .and_then(|used| self.core.declaration(&used.spec.behavior))
                .and_then(|declared| declared.find_signal(name))
                .is_some_and(|signal| matches!(signal.access, SignalAccess::Write)));
            let need = if writes { Need::Write } else { Need::Read };
            held(model, id, row, reader.as_ref(), &need)?;
        }
        self.run_core(&live, model, action, &Map::new(), context, reads, |_| {
            Value::Null
        })
    }

    #[allow(clippy::too_many_arguments)]
    fn deadline(
        &self,
        type_name: &str,
        id: &str,
        use_id: &str,
        name: &str,
        at: i64,
        payload: &Value,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        // Run under the dedicated system principal at the later of the host's
        // clock and the arming, so the policy sees `system` and a fire never
        // runs before it falls due in the core.
        let context = Context {
            now: context.now.max(at),
            ..system_context(context)
        };
        if let Err(refusal) = self.ask(
            context.namespace(),
            &context.caller,
            AccessAction::Write,
            type_name,
            None,
        ) {
            let read = StoreRead::Armed {
                type_name: type_name.to_owned(),
                id: id.to_owned(),
                use_id: use_id.to_owned(),
                name: name.to_owned(),
            };
            let Some(StoreAnswer::Armed(armed)) = reads.ask(read) else {
                return Ok(take(reads).wait());
            };
            let writes = if armed
                .as_ref()
                .is_some_and(|current| current.at == at && current.payload == *payload)
            {
                vec![StoreWrite::Release {
                    type_name: type_name.to_owned(),
                    id: id.to_owned(),
                    use_id: use_id.to_owned(),
                    name: name.to_owned(),
                    due: context.now + VETOED_RETRY_MS,
                }]
            } else {
                Vec::new()
            };
            return Ok(HandlerStep::Done(Done {
                response: Err(refusal),
                unit: Unit::of(writes),
            }));
        }
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let spend = StoreWrite::Spend {
            type_name: type_name.to_owned(),
            id: id.to_owned(),
            use_id: use_id.to_owned(),
            name: name.to_owned(),
            at,
        };
        // A type gone since the arming spends it: nothing is left to run.
        let Ok(model) = live.published(type_name) else {
            return Ok(HandlerStep::Done(Done {
                response: Err(not_found(type_name, id)),
                unit: Unit::of(vec![spend]),
            }));
        };
        let action = Action::Deadline {
            key: id.to_owned(),
            use_id: use_id.to_owned(),
            name: name.to_owned(),
            at,
            payload: payload.clone(),
        };
        let step = self.run_core(
            &live,
            model,
            action,
            &Map::new(),
            &context,
            reads,
            |changed| changed.changes.result.clone(),
        )?;
        Ok(match step {
            HandlerStep::Done(Done {
                response: Err(refusal),
                ..
            }) => {
                let gone = refusal.code == Code::NotFound
                    && (model.use_of(use_id).is_none()
                        || matches!(row_of(reads.answers, type_name, id), Some(None)));
                let writes = if gone {
                    vec![spend]
                } else if refusal.code == Code::Vetoed || refusal.code == Code::Forbidden {
                    vec![StoreWrite::Release {
                        type_name: type_name.to_owned(),
                        id: id.to_owned(),
                        use_id: use_id.to_owned(),
                        name: name.to_owned(),
                        due: context.now + VETOED_RETRY_MS,
                    }]
                } else {
                    Vec::new()
                };
                HandlerStep::Done(Done {
                    response: Err(refusal),
                    unit: Unit::of(writes),
                })
            }
            other => other,
        })
    }

    fn change(
        &self,
        type_name: &str,
        id: &str,
        change: &RowChange,
        seq: Option<i64>,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let context = system_context(context);
        let dequeue = seq.map(|seq| StoreWrite::Dequeue { seq });
        if let Err(refusal) = self.ask(
            context.namespace(),
            &context.caller,
            AccessAction::Write,
            type_name,
            None,
        ) {
            return Ok(HandlerStep::Done(Done {
                response: Err(refusal),
                unit: Unit::of(dequeue.into_iter().collect()),
            }));
        }
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let Ok(model) = live.published(type_name) else {
            return Ok(done(Value::Null, dequeue.into_iter().collect()));
        };
        let action = Action::Change {
            key: id.to_owned(),
            change: change.clone(),
        };
        let step = self.run_core(
            &live,
            model,
            action,
            &Map::new(),
            &context,
            reads,
            |changed| changed.changes.result.clone(),
        )?;
        Ok(match step {
            HandlerStep::Done(Done { response, mut unit }) => {
                match &response {
                    // What the command left of a change that concerns more
                    // rows than one command judges goes back on the queue,
                    // behind the messages that wait there (#1315).
                    Ok(result) => {
                        if let Some(rest) = change.rest(result) {
                            unit.writes.push(StoreWrite::Change {
                                type_name: type_name.to_owned(),
                                id: id.to_owned(),
                                change: rest,
                            });
                        }
                    }
                    // A change refused is spent as a message gone dead, as
                    // the reference host takes it off.
                    Err(_) => unit.writes.clear(),
                }
                unit.writes.extend(dequeue);
                HandlerStep::Done(Done {
                    response: response.map(|_| Value::Null),
                    unit,
                })
            }
            other => other,
        })
    }

    /// Runs one command of the core over the store and answers what
    /// `respond` makes of its change set.
    #[allow(clippy::too_many_arguments)]
    fn run_core(
        &self,
        live: &Live,
        model: &Model,
        action: Action,
        preconditions: &Map<String, Value>,
        context: &Context,
        reads: &mut Reads<'_>,
        respond: impl FnOnce(&bridge::Changed) -> Value,
    ) -> Result<HandlerStep, Refusal> {
        let spec = live
            .specs
            .get(&model.name)
            .cloned()
            .unwrap_or_else(|| model.spec());
        let namespace = context.namespace();
        let reader = live.reader(&context.caller);
        let reaches = match action {
            Action::TableOperation { .. } => Held::Table,
            _ => Held::AsCaller,
        };
        let command = Command::new(context.caller.clone(), context.now, action)
            .with_request(context.request.clone())
            .with_preconditions(preconditions.clone())
            .with_namespace(namespace);
        // A row write's own fields are held to their type as a create's or
        // an update's are, a child row created by Cx::create_row (D149) and
        // an operation's write of its row's own fields (Cx::update, D103's
        // step 4) among them: the access policy, columns and checks a table
        // would hold them to.
        let own = |type_name: &str,
                   before: Option<&Map<String, Value>>,
                   fields: &Map<String, Value>| {
            if before.is_none() {
                self.ask(
                    namespace,
                    &context.caller,
                    AccessAction::Write,
                    type_name,
                    None,
                )?;
            }
            let model = live.published(type_name)?;
            match before {
                Some(before) => self
                    .validate_patched_fields(model, before, fields)
                    .map(|patched| patched.fields)
                    .map_err(|issues| Refusal::invalid_instance(type_name, issues)),
                None => {
                    let (stored, issues) = self.validate_own_fields(model, fields, Mode::Create);
                    if issues.is_empty() {
                        Ok(stored)
                    } else {
                        Err(Refusal::invalid_instance(type_name, issues))
                    }
                }
            }
        };
        let readable =
            |schema: &str| self.allows_in(namespace, &context.caller, AccessAction::Read, schema);
        let bridge = Bridge {
            core: self.core,
            specs: &live.specs,
            hearing: &live.hearing,
            own: Some(&own),
            readable: Some(&readable),
            reading: self.reading,
            keeps: &live.keeps,
            namespace,
            holds: holds(live, reader.as_ref(), reaches),
        };
        Ok(match bridge.run(&spec, &command, reads.answers) {
            Ran::Read(need) => {
                for read in need {
                    reads.ask(read);
                }
                take(reads).wait()
            }
            Ran::Refused(refusal) => refused(refusal),
            Ran::Changed(changed) => {
                if reaches == Held::Table {
                    Self::hold_table_writes(live, &changed, reader.as_ref(), reads)?;
                }
                if let Some(refusal) =
                    Self::own_writes_refusal(live, &changed, self.reading, reader.as_ref(), reads)
                {
                    return Ok(refused(refusal));
                }
                if reads.waiting() {
                    return Ok(take(reads).wait());
                }
                let signals = crate::signals::published(
                    live,
                    &changed.changes.signals,
                    context,
                    |type_name, id| signalled(&changed, reads.answers, type_name, id),
                );
                HandlerStep::Done(Done {
                    response: Ok(respond(&changed)),
                    unit: Unit {
                        writes: changed.writes,
                        signals,
                        ..Unit::default()
                    },
                })
            }
        })
    }

    /// Holds what an operation of the table writes to the audience of each
    /// row it writes: no row was named for the caller to be held to before
    /// the core ran, so each is held as an update of it is. Asks for the
    /// rows it needs.
    fn hold_table_writes(
        live: &Live,
        changed: &bridge::Changed,
        reader: Option<&Reader>,
        reads: &mut Reads<'_>,
    ) -> Result<(), Refusal> {
        let written =
            changed
                .changes
                .rows
                .iter()
                .filter(|write| !matches!(write, RowWrite::Create { .. }))
                .filter_map(|write| Some((write.type_name(), write.key()?)))
                .chain(
                    changed.changes.sub_rows.iter().filter_map(|sub| {
                        Some((sub.row.type_name.as_str(), sub.row.key.as_deref()?))
                    }),
                );
        for (type_name, id) in written {
            let Some(model) = live
                .models
                .get(type_name)
                .filter(|model| audience::holds(model, reader))
            else {
                continue;
            };
            if let Some(row) = reads.row(type_name, id) {
                held(model, id, row, reader, &Need::Write)?;
            }
        }
        Ok(())
    }

    /// The issues a write's relations have in the state a change set leaves:
    /// each member that names a row of its target that neither this change
    /// set leaves live nor the store holds. Asks for each target row it needs.
    fn relation_issues_in_change(
        model: &Model,
        own: &Map<String, Value>,
        changed_rows: &[(String, String, Option<StoredRow>)],
        reads: &mut Reads<'_>,
    ) -> Vec<ValidationIssue> {
        let mut issues = Vec::new();
        for field in &model.fields {
            let (Some(relation), Some(Value::String(key))) =
                (&field.relation, own.get(&field.name))
            else {
                continue;
            };
            let in_change = changed_rows.iter().rev().find(|(t, k, _)| {
                t == &relation.target && names_row(&Value::String(key.clone()), k)
            });
            let missing = match in_change {
                Some((_, _, Some(_))) => false,
                Some((_, _, None)) => true,
                None => matches!(reads.row(&relation.target, key), Some(None)),
            };
            if missing {
                issues.push(ValidationIssue::new(
                    format!("/{}", field.name),
                    "relation",
                    format!(
                        "{} points at {} {key}, which does not exist",
                        relation.name, relation.target
                    ),
                ));
            }
        }
        issues
    }

    /// The refusal of a write whose unique fields another row holds in the
    /// state a change set leaves: store rows untouched by the change set plus
    /// the peer rows the change set leaves live.
    fn unique_conflict_in_change(
        model: &Model,
        id: &str,
        data: &Map<String, Value>,
        store_rows: &[&[StoredRow]],
        touched: &BTreeSet<(&str, &str)>,
        peers: &[&StoredRow],
        reader: Option<&Reader>,
    ) -> Option<Refusal> {
        for (index, unique) in model.uniques.iter().enumerate() {
            let rows = store_rows.get(index).copied().unwrap_or_default();
            let values: Option<Vec<&Value>> = unique
                .fields
                .iter()
                .map(|name| data.get(name).filter(|value| !value.is_null()))
                .collect();
            let Some(values) = values else {
                continue;
            };
            let matches = |row: &StoredRow| {
                row.id != id
                    && unique.fields.iter().zip(&values).all(|(name, value)| {
                        row.data
                            .get(name)
                            .is_some_and(|held| crate::values::same(held, value))
                    })
            };
            let store_holder = rows.iter().find(|row| {
                !touched.contains(&(model.name.as_str(), row.id.as_str())) && matches(row)
            });
            let peer_holder = if unique.predicate.is_none() {
                peers.iter().copied().find(|row| matches(row))
            } else {
                None
            };
            if let Some(holder) = store_holder.or(peer_holder) {
                return Some(taken(model, &unique.fields, &values, holder, reader));
            }
        }
        None
    }

    /// The refusal of a change set whose row writes set own fields a
    /// relation or a unique key refuses, or create a row whose key already
    /// exists, as a foreign key, primary key and unique index refuse a
    /// table's write: a child create (`Cx::create_row`, D149), an update's
    /// patch, and an operation's write of its row's own fields (`Cx::update`,
    /// D103's step 4). Asks for the rows it needs.
    fn own_writes_refusal(
        live: &Live,
        changed: &bridge::Changed,
        reading: Reading,
        reader: Option<&Reader>,
        reads: &mut Reads<'_>,
    ) -> Option<Refusal> {
        let mut touched: BTreeSet<(&str, &str)> = BTreeSet::new();
        let mut updated_peers: BTreeMap<&str, Vec<&StoredRow>> = BTreeMap::new();
        for (type_name, key, _) in &changed.rows {
            touched.insert((type_name.as_str(), key.as_str()));
        }
        for write in &changed.changes.rows {
            if let RowWrite::Update { type_name, key, .. } = write {
                if let Some(after) = changed
                    .rows
                    .iter()
                    .rev()
                    .find(|(t, k, _)| t == type_name && k == key)
                    .and_then(|(_, _, row)| row.as_ref())
                {
                    let slot = updated_peers.entry(type_name.as_str()).or_default();
                    if !slot.iter().any(|row| row.id == after.id) {
                        slot.push(after);
                    }
                }
            }
        }
        let mut created_peers: BTreeMap<&str, Vec<&StoredRow>> = BTreeMap::new();
        for write in &changed.changes.rows {
            match write {
                RowWrite::Create {
                    type_name,
                    key: Some(key),
                    ..
                } => {
                    let Ok(model) = live.published(type_name) else {
                        continue;
                    };
                    let after = changed
                        .rows
                        .iter()
                        .rev()
                        .find(|(t, k, _)| t == type_name && k == key)
                        .and_then(|(_, _, row)| row.as_ref());
                    let Some(after) = after else {
                        continue;
                    };
                    if let Some(Some(_)) = reads.row(type_name, key) {
                        return Some(Refusal::new(
                            Code::Conflict,
                            format!("{type_name} {key} already exists"),
                        ));
                    }
                    let relation =
                        Self::relation_issues_in_change(model, &after.data, &changed.rows, reads);
                    if !relation.is_empty() {
                        return Some(Refusal::invalid_instance(type_name, relation));
                    }
                    if !model.uniques.is_empty() {
                        if let Some(rows) = reads.unique_rows(reading, model, &after.data) {
                            let mut peers: Vec<&StoredRow> = updated_peers
                                .get(type_name.as_str())
                                .cloned()
                                .unwrap_or_default();
                            if let Some(earlier) = created_peers.get(type_name.as_str()) {
                                peers.extend(earlier.iter().copied());
                            }
                            if let Some(conflict) = Self::unique_conflict_in_change(
                                model,
                                key,
                                &after.data,
                                &rows,
                                &touched,
                                &peers,
                                reader,
                            ) {
                                return Some(conflict);
                            }
                        }
                    }
                    created_peers
                        .entry(type_name.as_str())
                        .or_default()
                        .push(after);
                }
                RowWrite::Update {
                    type_name,
                    key,
                    own,
                    ..
                } => {
                    let Ok(model) = live.published(type_name) else {
                        continue;
                    };
                    if own.is_empty() {
                        continue;
                    }
                    let (patch, _) = validate::own_fields(model, own, Mode::Patch);
                    let relation =
                        Self::relation_issues_in_change(model, &patch, &changed.rows, reads);
                    if !relation.is_empty() {
                        return Some(Refusal::invalid_instance(type_name, relation));
                    }
                    let touches_unique = model.uniques.iter().any(|unique| {
                        unique.predicate.is_some()
                            || unique.fields.iter().any(|name| patch.contains_key(name))
                    });
                    if !touches_unique {
                        continue;
                    }
                    let after = changed
                        .rows
                        .iter()
                        .rev()
                        .find(|(t, k, _)| t == type_name && k == key)
                        .and_then(|(_, _, row)| row.as_ref());
                    let Some(after) = after else {
                        continue;
                    };
                    let Some(rows) = reads.unique_rows(reading, model, &after.data) else {
                        continue;
                    };
                    let mut peers: Vec<&StoredRow> = updated_peers
                        .get(type_name.as_str())
                        .cloned()
                        .unwrap_or_default();
                    if let Some(earlier) = created_peers.get(type_name.as_str()) {
                        peers.extend(earlier.iter().copied());
                    }
                    if let Some(conflict) = Self::unique_conflict_in_change(
                        model,
                        key,
                        &after.data,
                        &rows,
                        &touched,
                        &peers,
                        reader,
                    ) {
                        return Some(conflict);
                    }
                }
                _ => {}
            }
        }
        None
    }
}

// take moves the reads a run needs out of it, for its answer.
pub(crate) fn take<'r>(reads: &mut Reads<'r>) -> Reads<'r> {
    Reads {
        answers: reads.answers,
        need: std::mem::take(&mut reads.need),
    }
}

fn object_or_empty(params: &Value) -> Value {
    if params.is_null() {
        Value::Object(Map::new())
    } else {
        params.clone()
    }
}

// held is the row a request names, once the caller reaches it as the
// request needs (D156): the not-found of one that is not there for a row it
// may not read, and the level it lacks for one it may (#1324).
fn held<'r>(
    model: &Model,
    id: &str,
    row: Option<&'r StoredRow>,
    reader: Option<&Reader>,
    need: &Need,
) -> Result<&'r StoredRow, Refusal> {
    row.ok_or_else(|| not_found(&model.name, id))
        .and_then(|row| audience::hold(model, row, reader, need).map(|()| row))
}

// follow reads the lists of a type's rows as its version says they are.
fn follow(model: &mut Model, version: &Version) {
    if let (Some(audience), Some(moved)) = (&mut model.audience, version.audience) {
        audience.follow(moved);
    }
}

// holds is how a command's reads are held to its caller; none when no live
// type declares an audience, and for the system caller.
pub(crate) fn holds<'l>(
    live: &'l Live,
    reader: Option<&'l Reader>,
    held: Held,
) -> Option<Holds<'l>> {
    reader.map(|reader| Holds {
        reader,
        models: &live.models,
        held,
    })
}

// signalled is a row a change set signals about, as the change set leaves
// it or the store answered it.
fn signalled<'r>(
    changed: &'r bridge::Changed,
    answers: &'r StoreAnswers,
    type_name: &str,
    id: &str,
) -> Option<&'r StoredRow> {
    match changed
        .rows
        .iter()
        .rev()
        .find(|(written, key, _)| written == type_name && key == id)
    {
        Some((_, _, row)) => row.as_ref(),
        None => row_of(answers, type_name, id).flatten(),
    }
}

// resolved is a write's step with the row it answers read again once the
// store wrote it, when the type's audience has columns the store resolves.
fn resolved(step: HandlerStep, model: &Model, id: &str) -> HandlerStep {
    match step {
        HandlerStep::Done(Done {
            response: Ok(response),
            mut unit,
        }) if model.audience.is_some() => {
            unit.fresh.push(Fresh {
                type_name: model.name.clone(),
                id: id.to_owned(),
                at: String::new(),
                fields: model
                    .fields
                    .iter()
                    .filter(|field| field.kept)
                    .map(|field| field.name.clone())
                    .collect(),
            });
            HandlerStep::Done(Done {
                response: Ok(response),
                unit,
            })
        }
        other => other,
    }
}

// taken is the refusal of a write whose unique fields another row holds:
// it names the row for a caller who may read it, and the fields alone for
// any other.
fn taken(
    model: &Model,
    fields: &[String],
    values: &[&Value],
    holder: &StoredRow,
    reader: Option<&Reader>,
) -> Refusal {
    let shown: Vec<String> = fields
        .iter()
        .zip(values)
        .map(|(name, value)| match model.field(name) {
            // The value may be one the caller did not give: a restore's.
            Some(field) if field.secret => name.clone(),
            _ => format!("{name} {value}"),
        })
        .collect();
    let mut details = Map::new();
    details.insert("fields".into(), json!(fields));
    let by = if audience::reads(model, holder, reader) {
        details.insert("holder".into(), Value::String(holder.id.clone()));
        format!("{} {}", model.name, holder.id)
    } else {
        format!("a row of {}", model.name)
    };
    Refusal {
        details: Some(Box::new(details)),
        ..Refusal::new(
            Code::Conflict,
            format!("{by} holds {}, which is unique", shown.join(" and ")),
        )
    }
}

pub(crate) fn not_found(type_name: &str, id: &str) -> Refusal {
    Refusal::not_found(format!("{type_name} {id} does not exist"))
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum PatchKind {
    Update,
    Restore,
}

struct RowPatch<'a> {
    kind: PatchKind,
    id: &'a str,
    before: &'a StoredRow,
    patch: &'a Map<String, Value>,
    preconditions: &'a Map<String, Value>,
}

/// What a lookup reads a row by: the row's id, for the type's key, or the
/// values of a unique key's fields, each with its field's kind.
enum LookupBy {
    Id(String),
    Fields(Vec<(String, Kind, Value)>),
}

/// The unique keys a lookup of a type may name (#1315), each its fields:
/// the type's key, then each unique key that is no partial index's, whose
/// values name at most one row, and that holds no secret field.
pub(crate) fn lookup_keys(model: &Model) -> Vec<Vec<String>> {
    let mut keys = vec![vec![model.key.name.clone()]];
    for unique in &model.uniques {
        let secret = unique
            .fields
            .iter()
            .any(|name| model.field(name).is_some_and(|field| field.secret));
        if unique.predicate.is_none() && !secret && !keys.contains(&unique.fields) {
            keys.push(unique.fields.clone());
        }
    }
    keys
}

/// Reads a lookup's key against a type (#1315): the unique key it names
/// and each value in the form a write of its field stores. A key that
/// names the fields of no unique key, a secret field, and a value a write
/// of its field would refuse (another type's, none) are `invalid_argument`,
/// each named.
fn lookup_key(model: &Model, key: &Map<String, Value>) -> Result<LookupBy, Refusal> {
    let refused =
        |message: String| Refusal::invalid_argument(format!("lookup of {}: {message}", model.name));
    // A secret is read by no request, whatever index holds it.
    if let Some(secret) = key
        .keys()
        .find(|name| model.field(name).is_some_and(|field| field.secret))
    {
        return Err(refused(format!(
            "{secret} is secret, and a lookup reads a row by no secret"
        )));
    }
    let keys = lookup_keys(model);
    let named = keys.iter().find(|fields| {
        fields.len() == key.len() && fields.iter().all(|name| key.contains_key(name))
    });
    let Some(named) = named else {
        let choices: Vec<String> = keys.iter().map(|fields| fields.join(" and ")).collect();
        let given: Vec<&str> = key.keys().map(String::as_str).collect();
        let partial = model.uniques.iter().any(|unique| {
            unique.predicate.is_some()
                && unique.fields.len() == key.len()
                && unique.fields.iter().all(|name| key.contains_key(name))
        });
        return Err(refused(if partial {
            format!(
                "the unique index on {} holds only the rows its where keeps, so its values name no one row; a key names the fields of one unique key of {} ({})",
                given.join(" and "),
                model.name,
                choices.join("; ")
            )
        } else {
            format!(
                "a key names the fields of one unique key of {} ({}), not {}",
                model.name,
                choices.join("; "),
                if given.is_empty() {
                    "none".to_owned()
                } else {
                    given.join(", ")
                }
            )
        }));
    };
    if named.len() == 1 && named[0] == model.key.name {
        let name = &model.key.name;
        let id = match (&model.key.kind, &key[name]) {
            (Kind::Uuid, Value::String(given)) => uuid_of(given).map(base62),
            (Kind::Uuid, _) => None,
            (_, Value::String(given)) if !given.is_empty() => Some(given.clone()),
            _ => None,
        };
        return id.map(LookupBy::Id).ok_or_else(|| {
            refused(if model.key.kind == Kind::Uuid {
                format!("{name} must be a UUID, hyphenated or in its base62 form")
            } else {
                format!("{name} must be a string")
            })
        });
    }
    // Each value in the form a write stores it in, held to what a write of
    // its field is: a value no write would store is held by no row.
    let mut fields = Vec::new();
    for name in named {
        let field = model
            .field(name)
            .ok_or_else(|| Refusal::internal(format!("{} has no field {name}", model.name)))?;
        if matches!(field.kind, Kind::Json | Kind::Object(_)) {
            return Err(refused(format!(
                "{name} holds JSON, and a lookup reads a row by no JSON value"
            )));
        }
        let stored =
            validate::value(field, &key[name], &format!("/key/{name}")).map_err(|issues| {
                refused(
                    issues
                        .first()
                        .map(|issue| issue.message.clone())
                        .unwrap_or_default(),
                )
            })?;
        fields.push((name.clone(), field.kind.clone(), stored));
    }
    Ok(LookupBy::Fields(fields))
}

fn check_version(
    type_name: &str,
    id: &str,
    actual: i64,
    expected: Option<i64>,
) -> Result<(), Refusal> {
    if let Some(expected) = expected {
        if actual != expected {
            let mut details = Map::new();
            details.insert("expected".into(), Value::from(expected));
            details.insert("actual".into(), Value::from(actual));
            return Err(Refusal {
                status: 412,
                class: "PreconditionFailedError".to_owned(),
                details: Some(Box::new(details)),
                ..Refusal::new(
                    Code::Conflict,
                    format!(
                        "{type_name} {id} is at version {actual}, not expected version {expected}"
                    ),
                )
            });
        }
    }
    Ok(())
}

fn system_context(context: &Context) -> Context {
    if crate::access::is_system(&context.caller) {
        context.clone()
    } else {
        Context {
            caller: crate::access::system_caller(),
            ..context.clone()
        }
    }
}

fn render_written(model: &Model, rows: &[(String, String, Option<StoredRow>)], id: &str) -> Value {
    rows.iter()
        .rev()
        .find(|(type_name, key, _)| *type_name == model.name && key == id)
        .and_then(|(_, _, row)| row.as_ref())
        .map_or(Value::Null, |row| filter::render(model, row))
}

/// The version 7 UUID that begins with `now`, in milliseconds, and ends with
/// the random bits of `id`, a version 4 one.
fn at_time(id: u128, now: i64) -> u128 {
    let time = u128::from(now.max(0).unsigned_abs()) & 0xffff_ffff_ffff;
    let random = id & ((1 << 76) - 1) & !(0x3 << 62);
    // The version (7) and the variant (RFC 9562's) in their bits.
    (time << 80) | (0x7 << 76) | random | (0x2 << 62)
}

/// The refusal of a document whose relation points at a type with no
/// published version.
pub(crate) fn unpublished_target(model: &Model, field: &str, target: &str) -> Refusal {
    document_refusal(
        &model.name,
        vec![superschematic_rules::SchemaIssue::new(
            format!("{}/fields", model.at),
            format!("the relation {field} points at {target}, which has no published version"),
        )],
    )
}
