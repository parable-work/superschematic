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
#[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_rules::{
    Action, Caller, Code, Command, Core, Outcome, Refusal, RowChange, RowWrite, Step, TypeSpec,
    ValidationIssue,
};

use crate::access::{Action as AccessAction, Policy, ALLOW_ALL};
use crate::aggregate::{self, GroupBy, Measure};
use crate::bridge::{self, row_of, rows_of, Bridge, Ran};
use crate::declarations::Declarations;
use crate::document::{self, document_refusal, Kind, Model, OnDelete};
use crate::filter::{self, Sort};
use crate::store::{
    Draft, Reading, StoreAnswer, StoreAnswers, StoreRead, StoreWrite, StoredRow, Unit, Version,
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
    Delete {
        #[serde(rename = "type")]
        type_name: String,
        id: String,
        #[serde(default)]
        preconditions: Map<String, Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected_version: Option<i64>,
    },
    /// A page of a type's rows a filter keeps, in a sort's order.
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
    /// Several writes as one act (#1317): creates, updates, deletes and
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

#[allow(clippy::trivially_copy_pass_by_ref)]
fn is_zero(n: &usize) -> bool {
    *n == 0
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
pub struct Handler<'a> {
    core: &'a Core,
    declarations: &'a Declarations,
    policy: &'a Policy,
    reading: Reading,
    sources: Option<&'a BTreeMap<String, String>>,
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    jit: Option<Arc<crate::jit::JitCache>>,
}

/// The reads a run has and the ones it still needs.
pub(crate) struct Reads<'a> {
    pub answers: &'a StoreAnswers,
    pub need: Vec<StoreRead>,
}

impl<'a> Reads<'a> {
    pub fn ask(&mut self, read: StoreRead) -> Option<&'a StoreAnswer> {
        let answer = self.answers.get(&read);
        if answer.is_none() && !self.need.contains(&read) {
            self.need.push(read);
        }
        answer
    }

    pub fn live(&mut self) -> Option<&'a [Version]> {
        match self.ask(StoreRead::Live)? {
            StoreAnswer::Live(versions) => Some(versions),
            _ => None,
        }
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
        HandlerStep::Read(self.need)
    }
}

/// Every type's live version, read: its model, its number, its spec, and
/// the types whose writes are heard.
#[derive(Clone, Debug, Default)]
pub(crate) struct Live {
    pub models: BTreeMap<String, Model>,
    pub versions: BTreeMap<String, i64>,
    pub specs: BTreeMap<String, TypeSpec>,
    pub hearing: BTreeSet<String>,
}

impl Live {
    pub fn model(&self, type_name: &str) -> Result<&Model, Refusal> {
        self.models
            .get(type_name)
            .ok_or_else(|| Refusal::not_found(format!("type {type_name} has no published version")))
    }

    /// Puts a model in, its relations' keys resolved and the hearing types
    /// read again.
    pub fn install(&mut self, core: &Core, model: Model) {
        self.models.insert(model.name.clone(), model);
        self.resolve(core);
    }

    // resolve gives each relation's member its target's key type, and reads
    // the specs and the hearing types again.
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
                let Some(relation) = &field.relation else {
                    continue;
                };
                if let Some((type_name, kind)) = keys.get(&relation.target) {
                    field.type_name.clone_from(type_name);
                    field.kind = kind.clone();
                }
            }
        }
        self.specs = self
            .models
            .iter()
            .map(|(name, model)| (name.clone(), model.spec()))
            .collect();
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
            core,
            declarations,
            policy: &ALLOW_ALL,
            reading: Reading::default(),
            sources: None,
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: None,
        }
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
        self.sources = Some(refused);
        self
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
            need: Vec::new(),
        };
        if let Err(refusal) = self.admit(request, context) {
            return refused(refusal);
        }
        let outcome = match request {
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
            Request::List {
                type_name,
                filter,
                sort,
                limit,
                cursor,
            } => self.list(
                type_name,
                filter,
                sort,
                (*limit, cursor.as_deref()),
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
                "a batch's item is a create, an update, a delete or an operation, not a batch",
            )),
        };
        outcome.unwrap_or_else(refused)
    }

    /// Every type's live version, read; `Ok(None)` while the store has not
    /// answered.
    pub(crate) fn live(&self, reads: &mut Reads<'_>) -> Result<Option<Live>, Refusal> {
        let Some(versions) = reads.live() else {
            return Ok(None);
        };
        let mut live = Live::default();
        for version in versions {
            let model =
                document::read(&version.document, self.declarations).map_err(|refusal| {
                    Refusal::internal(format!(
                        "the stored version {} of {} no longer reads: {}",
                        version.version, version.type_name, refusal.message
                    ))
                })?;
            live.versions
                .insert(version.type_name.clone(), version.version);
            live.models.insert(version.type_name.clone(), model);
        }
        live.resolve(self.core);
        Ok(Some(live))
    }

    /// The core's define check of a type's uses and configs.
    pub(crate) fn define_check(&self, model: &Model, context: &Context) -> Result<(), Refusal> {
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
        let model = live.model(type_name)?;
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
        let row = row.ok_or_else(|| not_found(type_name, id))?;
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
        let found: Option<&StoredRow> = match &by {
            LookupBy::Id(id) => {
                let Some(row) = reads.row(type_name, id) else {
                    return Ok(take(reads).wait());
                };
                row
            }
            LookupBy::Fields(fields) => match self.reading {
                Reading::Rows => {
                    let Some(rows) = reads.rows(type_name) else {
                        return Ok(take(reads).wait());
                    };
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
                    let Some(rows) = reads.queried(StoreRead::Holders {
                        type_name: type_name.to_owned(),
                        values: fields
                            .iter()
                            .map(|(name, _, value)| (name.clone(), value.clone()))
                            .collect(),
                        predicate: None,
                        row: Map::new(),
                    }) else {
                        return Ok(take(reads).wait());
                    };
                    rows.first()
                }
            },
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
            None if model.key.auto => Ok(base62(context.id)),
            None if model.key.kind == Kind::Text => Ok(hyphenated(context.id)),
            None => Err(ValidationIssue::new(
                &path,
                "required",
                format!("{} is required", model.key.name),
            )),
        }
    }

    /// The issues a write's relations have: each member that names a row of
    /// its target that does not exist, as a foreign key refuses it. Asks
    /// for each target row it needs.
    fn relation_issues(
        model: &Model,
        own: &Map<String, Value>,
        reads: &mut Reads<'_>,
    ) -> Vec<ValidationIssue> {
        let mut issues = Vec::new();
        for field in &model.fields {
            let (Some(relation), Some(Value::String(key))) =
                (&field.relation, own.get(&field.name))
            else {
                continue;
            };
            if let Some(None) = reads.row(&relation.target, key) {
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

    /// The refusal of a write whose unique fields another row holds, as a
    /// unique index refuses it: `conflict`. `rows` holds, for each unique
    /// key of the model in its order, the rows it is held to
    /// ([`Reads::unique_rows`]).
    fn unique_conflict(
        model: &Model,
        id: &str,
        data: &Map<String, Value>,
        rows: &[&[StoredRow]],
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
                let shown: Vec<String> = unique
                    .fields
                    .iter()
                    .zip(&values)
                    .map(|(name, value)| format!("{name} {value}"))
                    .collect();
                let mut details = Map::new();
                details.insert("fields".into(), json!(unique.fields));
                details.insert("holder".into(), Value::String(holder.id.clone()));
                return Some(Refusal {
                    details: Some(Box::new(details)),
                    ..Refusal::new(
                        Code::Conflict,
                        format!(
                            "{} {} holds {}, which is unique",
                            model.name,
                            holder.id,
                            shown.join(" and ")
                        ),
                    )
                });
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
                if !field.list && field.relation.is_none() {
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
        let relation = Self::relation_issues(model, &own, reads);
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
        if let Some(conflict) = Self::unique_conflict(model, &id, &own, &rows.unwrap_or_default()) {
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
        let row = row.ok_or_else(|| not_found(type_name, id))?;
        check_version(type_name, id, row.version, expected_version)?;
        let validate::Patched {
            patch,
            fields: merged,
        } = self
            .validate_patched_fields(model, &row.data, patch)
            .map_err(|issues| Refusal::invalid_instance(type_name, issues))?;
        let relation = Self::relation_issues(model, &patch, reads);
        let touches_unique = model.uniques.iter().any(|unique| {
            unique.predicate.is_some() || unique.fields.iter().any(|name| patch.contains_key(name))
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
        if let Some(conflict) = Self::unique_conflict(model, id, &merged, &rows.unwrap_or_default())
        {
            return Err(conflict);
        }
        let action = Action::Update {
            key: id.to_owned(),
            patch,
            list_ops: Default::default(),
        };
        self.run_core(
            &live,
            model,
            action,
            preconditions,
            context,
            reads,
            |changed| render_written(model, &changed.rows, id),
        )
    }

    /// The rows a delete of some rows reaches through the relations that
    /// point at them, as a table's foreign keys answer it; `Ok(None)` while
    /// the store has not answered every referring type's rows.
    pub(crate) fn cascade(
        live: &Live,
        start: &[(String, String)],
        skip: &BTreeSet<(String, String)>,
        reading: Reading,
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
                            let mut details = Map::new();
                            details.insert("type".into(), Value::String(referrer.clone()));
                            details.insert("id".into(), Value::String(row.id.clone()));
                            return Err(Refusal {
                                details: Some(Box::new(details)),
                                ..Refusal::new(
                                    Code::Conflict,
                                    format!(
                                        "{referrer} {} refers to {target} {id} through {member}, whose relation restricts its delete",
                                        row.id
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
        let row = row.ok_or_else(|| not_found(type_name, id))?;
        check_version(type_name, id, row.version, expected_version)?;
        let start = [(type_name.to_owned(), id.to_owned())];
        let Some(cascade) = Self::cascade(&live, &start, &BTreeSet::new(), self.reading, reads)?
        else {
            return Ok(take(reads).wait());
        };
        let action = Action::Delete { key: id.to_owned() };
        let step = self.run_core(&live, model, action, preconditions, context, reads, |_| {
            let mut deleted = vec![json!({"type": type_name, "id": id})];
            deleted.extend(
                cascade
                    .deleted
                    .iter()
                    .map(|(type_name, row)| json!({"type": type_name, "id": row.id})),
            );
            json!({"deleted": deleted})
        })?;
        Ok(match step {
            HandlerStep::Done(Done {
                response: Ok(response),
                mut unit,
            }) => {
                let by =
                    (!context.caller.subject.is_empty()).then_some(context.caller.subject.as_str());
                unit.writes
                    .extend(Self::cascade_writes(&live, &cascade, context.now, by));
                HandlerStep::Done(Done {
                    response: Ok(response),
                    unit,
                })
            }
            other => other,
        })
    }

    fn list(
        &self,
        type_name: &str,
        filter_given: &Value,
        sort: &[Sort],
        (limit, cursor): (Option<usize>, Option<&str>),
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let conds = filter::compile(model, &live.models, filter_given)?;
        // A list with no sort of a type whose rows a person orders reads
        // them in that order (#1316).
        let ordered = if sort.is_empty() {
            filter::ordered_sort(model)
        } else {
            Vec::new()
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
        let Some(views) = self.views(&live, model, &kept, context, reads)? else {
            return Ok(take(reads).wait());
        };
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
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let model = live.model(type_name)?;
        let conds = filter::compile(model, &live.models, filter_given)?;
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
        if expected_version.is_some() {
            if let Action::Operation { key, .. } = &action {
                let Some(row) = reads.row(type_name, key) else {
                    return Ok(take(reads).wait());
                };
                let row = row.ok_or_else(|| not_found(type_name, key))?;
                check_version(type_name, key, row.version, expected_version)?;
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
            namespace,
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
                    let signals =
                        crate::signals::published(&live, &changed.changes.signals, context);
                    HandlerStep::Done(Done {
                        response: Ok(changed.changes.result.clone()),
                        unit: Unit {
                            writes: changed.writes,
                            signals,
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
        if behavior == "Comments" {
            return Some("listMessages");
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
        let Ok(model) = live.model(type_name) else {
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
        let Ok(model) = live.model(type_name) else {
            return Ok(done(Value::Null, dequeue.into_iter().collect()));
        };
        let action = Action::Change {
            key: id.to_owned(),
            change: change.clone(),
        };
        let step = self.run_core(&live, model, action, &Map::new(), &context, reads, |_| {
            Value::Null
        })?;
        Ok(match step {
            HandlerStep::Done(Done { response, mut unit }) => {
                // A change refused is spent as a message gone dead, as the
                // reference host takes it off.
                if response.is_err() {
                    unit.writes.clear();
                }
                unit.writes.extend(dequeue);
                HandlerStep::Done(Done { response, unit })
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
            let model = live.model(type_name)?;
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
            namespace,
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
                if let Some(refusal) = Self::own_writes_refusal(live, &changed, self.reading, reads)
                {
                    return Ok(refused(refusal));
                }
                if reads.waiting() {
                    return Ok(take(reads).wait());
                }
                let signals = crate::signals::published(live, &changed.changes.signals, context);
                HandlerStep::Done(Done {
                    response: Ok(respond(&changed)),
                    unit: Unit {
                        writes: changed.writes,
                        signals,
                    },
                })
            }
        })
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
                let shown: Vec<String> = unique
                    .fields
                    .iter()
                    .zip(&values)
                    .map(|(name, value)| format!("{name} {value}"))
                    .collect();
                let mut details = Map::new();
                details.insert("fields".into(), json!(unique.fields));
                details.insert("holder".into(), Value::String(holder.id.clone()));
                return Some(Refusal {
                    details: Some(Box::new(details)),
                    ..Refusal::new(
                        Code::Conflict,
                        format!(
                            "{} {} holds {}, which is unique",
                            model.name,
                            holder.id,
                            shown.join(" and ")
                        ),
                    )
                });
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
                    let Ok(model) = live.model(type_name) else {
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
                    let Ok(model) = live.model(type_name) else {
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

fn not_found(type_name: &str, id: &str) -> Refusal {
    Refusal::not_found(format!("{type_name} {id} does not exist"))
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

/// A UUID's value as its lowercase hyphenated text: a string key's text
/// when the host makes it.
fn hyphenated(n: u128) -> String {
    let hex = format!("{n:032x}");
    format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    )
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
