//! Collaborative CRDT editing over named fields of a table (#697).
//!
//! Each row's named collaborative fields (text, `@jsonField` objects / maps /
//! `Generic.JSON`, lists, and the blocks of a `RichText` field, #1348) form
//! one Loro CRDT document stored in sub-tables
//! of the row (`snapshots` and `updates`), with editor attribution and
//! per-editor sliding-window rate limits in `contributors`, and an optional
//! truncated commit log in `history`.
//!
//! Every edit arrives as a binary Loro update through `applyUpdate`:
//! - The CRDT update always merges into the shared draft (unless it violates
//!   payload integrity, size limits, rate limits, or predates a shallow
//!   snapshot root — returning `stale_base` so the client resets).
//! - After merging, the server materializes the collaborative fields into JSON
//!   and validates them against each field's schema (`FieldSpec.schema`, carrying
//!   scalar bounds and `Validate` constraints) plus `Cx::validate_update`.
//! - When valid and `autoCommit` is enabled (the default, or `commit: true`),
//!   the server writes the merged fields to the row in one transaction via
//!   `Cx::update`, compacts the snapshot (truncating to a shallow snapshot past
//!   `shallowAfterCommits`), records a truncated `history` entry if enabled, and
//!   emits `draftUpdate` + `draftCommitted` signals.
//! - When invalid (or `autoCommit` is false, or another behavior's guard vetoes
//!   the write), the update is still stored and relayed via `draftUpdate` with
//!   `pending: true` and structured `pendingReasons`, leaving the committed row
//!   untouched and valid.
//!
//! A `RichText` field's draft is a tree of blocks (#1348), which the crate
//! `superschematic-rules-document` reads and writes. Its rules are part of
//! the validation above. Whatever writes it (an ordinary create or update, a
//! discard, `editDocument`, `annotate`) makes the smallest edit of the tree
//! that says the new document, so a block keeps its id, and an editor's caret
//! its place, through a write of the row.

use std::collections::{BTreeMap, HashSet};
use std::sync::OnceLock;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine as _;
use loro::{
    ExportMode, LoroDoc, LoroError, LoroMap, LoroMovableList, LoroResult, LoroText, LoroValue,
    TreeID, ValueOrContainer, VersionVector,
};
use serde_json::{Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::{
    Behavior, Change, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration, FieldSpec, Hook,
    SchemaIssue, Stop, SubRow, ValidationIssue, ValidationRequest, Veto, View, DEFER_COMMIT_REASON,
    MAX_SIGNAL_DATA_BYTES,
};
use superschematic_rules_document::edit::Point;
use superschematic_rules_document::{check, markdown, repoint, tree, Block, Body, Doc, Spec};

use crate::ajv;
use crate::declared;
use crate::paging::{page, page_request, Page};
use crate::richtext::{self, Format, Refused};
use crate::subjects::repointed;

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Collaborative";

/// Collaborative's declaration, read in place: the copy `make behaviors` writes
/// of the one the compiler registers.
pub const DECLARATION: &str = include_str!("../declarations/Collaborative.behavior.json");

// Owned fields on the table.
pub const DRAFT_SEQ: &str = "draftSeq";
pub const COMMITTED_SEQ: &str = "committedSeq";
pub const DRAFT_PENDING: &str = "draftPending";
pub const LAST_EDITOR: &str = "lastEditor";
pub const PENDING_REASONS: &str = "pendingReasons";
pub const COMMITS_COUNT: &str = "commitsCount";

// Sub-tables.
pub const SNAPSHOTS: &str = "snapshots";
pub const UPDATES: &str = "updates";
pub const CONTRIBUTORS: &str = "contributors";
pub const HISTORY: &str = "history";

const SNAPSHOT_SLOT: &str = "current";
const META_SLOT: &str = "meta";
const NULLS_CONTAINER: &str = "__ss_nulls";

// Operations.
const APPLY_UPDATE: &str = "applyUpdate";
const READ_DRAFT: &str = "readDraft";
const DRAFT: &str = "draft";
const COMMIT: &str = "commit";
const DISCARD_DRAFT: &str = "discardDraft";
const LIST_HISTORY: &str = "listHistory";
const SEND_PRESENCE: &str = "sendPresence";
const READ_DOCUMENT: &str = "readDocument";
const EDIT_DOCUMENT: &str = "editDocument";
const ANNOTATE: &str = "annotate";
const REMOVE_ANNOTATION: &str = "removeAnnotation";
const REPOINT_LINKS: &str = "repointLinks";

// The operations that merge an edit into the draft and may commit it. A host
// whose database refuses that commit runs one again with this parameter, so
// the edit stays in the draft.
const MERGING: [&str; 5] = [
    APPLY_UPDATE,
    EDIT_DOCUMENT,
    ANNOTATE,
    REMOVE_ANNOTATION,
    REPOINT_LINKS,
];

// Signals.
const SIGNAL_DRAFT_UPDATE: &str = "draftUpdate";
const SIGNAL_DRAFT_COMMITTED: &str = "draftCommitted";
const SIGNAL_DRAFT_DISCARDED: &str = "draftDiscarded";
const SIGNAL_PRESENCE: &str = "presence";

// Vetoes.
const VETO_INVALID_UPDATE: &str = "invalid_update";
const VETO_STALE_BASE: &str = "stale_base";
const VETO_UPDATE_TOO_LARGE: &str = "update_too_large";
const VETO_DOCUMENT_TOO_LARGE: &str = "document_too_large";
const VETO_RATE_LIMITED: &str = "rate_limited";
const VETO_INVALID_DRAFT: &str = "invalid_draft";
const VETO_SEQ_MISMATCH: &str = "seq_mismatch";
const VETO_NO_HISTORY: &str = "no_history";

// Defaults matching the declaration.
pub const DEFAULT_MAX_DOCUMENT_BYTES: usize = 1_048_576;
pub const DEFAULT_MAX_UPDATE_BYTES: usize = 262_144;
pub const DEFAULT_MAX_UPDATES_PER_MINUTE: i64 = 600;
pub const DEFAULT_COMPACT_AFTER_UPDATES: usize = 64;
pub const DEFAULT_SHALLOW_AFTER_COMMITS: i64 = 100;
pub const DEFAULT_HISTORY_MAX_ENTRIES: i64 = 100;

const RATE_WINDOW_MS: i64 = 60_000;
const INLINE_SIGNAL_UPDATE_MAX_B64: usize = 2400;
const NUMBER_WIDTH: usize = 10;
// The most blocks one cut of the history deletes for good (#1348). Every open
// editor gets their deletion in a signal, which has to hold it whole: a later
// update that builds on one an editor never got is not shown there.
const PURGE_MOST: usize = 32;

fn as_i64(value: &Value) -> Option<i64> {
    value
        .as_i64()
        .or_else(|| value.as_u64().and_then(|u| i64::try_from(u).ok()))
        .or_else(|| {
            value.as_f64().and_then(|f| {
                if f.is_finite() && f.fract() == 0.0 {
                    Some(f as i64)
                } else {
                    None
                }
            })
        })
}

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

/// Optional truncated commit history config.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CollaborativeHistoryConfig {
    pub enabled: bool,
    pub max_entries: i64,
}

impl Default for CollaborativeHistoryConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            max_entries: DEFAULT_HISTORY_MAX_ENTRIES,
        }
    }
}

/// Collaborative's parsed config.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CollaborativeConfig {
    pub fields: Vec<String>,
    pub field_specs: BTreeMap<String, FieldSpec>,
    /// The fields whose draft is a document's tree (#1348), each with the
    /// blocks its schema takes.
    pub documents: BTreeMap<String, Spec>,
    pub auto_commit: bool,
    pub max_document_bytes: usize,
    pub max_update_bytes: usize,
    pub max_updates_per_minute: i64,
    pub compact_after_updates: usize,
    pub shallow_after_commits: i64,
    pub history: CollaborativeHistoryConfig,
}

impl CollaborativeConfig {
    pub fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<Self, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        let fields: Vec<String> = raw
            .get("fields")
            .and_then(Value::as_array)
            .map(|items| {
                items
                    .iter()
                    .filter_map(Value::as_str)
                    .map(ToOwned::to_owned)
                    .collect()
            })
            .unwrap_or_default();
        let mut field_specs = BTreeMap::new();
        if !target.fields().is_empty() {
            for name in &fields {
                match target.fields().iter().find(|f| f.name == *name) {
                    Some(spec) => {
                        field_specs.insert(name.clone(), spec.clone());
                    }
                    None => {
                        return Err(ConfigError::Rule(format!(
                            "fields: {} has no field {name}",
                            target.type_name()
                        )));
                    }
                }
            }
        }
        let auto_commit = raw
            .get("autoCommit")
            .and_then(Value::as_bool)
            .unwrap_or(true);
        let max_document_bytes = raw
            .get("maxDocumentBytes")
            .and_then(as_i64)
            .and_then(|v| usize::try_from(v).ok())
            .unwrap_or(DEFAULT_MAX_DOCUMENT_BYTES);
        let max_update_bytes = raw
            .get("maxUpdateBytes")
            .and_then(as_i64)
            .and_then(|v| usize::try_from(v).ok())
            .unwrap_or(DEFAULT_MAX_UPDATE_BYTES);
        let max_updates_per_minute = raw
            .get("maxUpdatesPerMinute")
            .and_then(as_i64)
            .unwrap_or(DEFAULT_MAX_UPDATES_PER_MINUTE);
        let compact_after_updates = raw
            .get("compactAfterUpdates")
            .and_then(as_i64)
            .and_then(|v| usize::try_from(v).ok())
            .unwrap_or(DEFAULT_COMPACT_AFTER_UPDATES);
        let shallow_after_commits = raw
            .get("shallowAfterCommits")
            .and_then(as_i64)
            .unwrap_or(DEFAULT_SHALLOW_AFTER_COMMITS);
        let history = match raw.get("history").and_then(Value::as_object) {
            Some(obj) => CollaborativeHistoryConfig {
                enabled: obj.get("enabled").and_then(Value::as_bool).unwrap_or(false),
                max_entries: obj
                    .get("maxEntries")
                    .and_then(as_i64)
                    .unwrap_or(DEFAULT_HISTORY_MAX_ENTRIES),
            },
            None => CollaborativeHistoryConfig::default(),
        };
        let documents = field_specs
            .iter()
            .filter_map(|(name, spec)| {
                let document = richtext::spec_of(spec.schema.as_ref()?)?;
                Some((name.clone(), document))
            })
            .collect();
        Ok(Self {
            fields,
            field_specs,
            documents,
            auto_commit,
            max_document_bytes,
            max_update_bytes,
            max_updates_per_minute,
            compact_after_updates,
            shallow_after_commits,
            history,
        })
    }
}

/// Container kind a schema field maps to inside the row's LoroDoc.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum ContainerKind {
    Text,
    Map,
    List,
    Document,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct PendingReason {
    field: Option<String>,
    code: String,
    message: String,
}

impl PendingReason {
    fn to_value(&self) -> Value {
        let mut obj = Map::new();
        if let Some(field) = &self.field {
            obj.insert("field".into(), Value::String(field.clone()));
        }
        obj.insert("code".into(), Value::String(self.code.clone()));
        obj.insert("message".into(), Value::String(self.message.clone()));
        Value::Object(obj)
    }
}

/// Collaborative CRDT behavior (#697).
#[derive(Clone, Copy, Debug, Default)]
pub struct Collaborative;

impl Behavior for Collaborative {
    type Config = CollaborativeConfig;

    fn declaration(&self) -> Declaration {
        let mut declaration = declared::declaration(DECLARATION);
        for operation in &mut declaration.operations {
            operation.defers_commit = MERGING.contains(&operation.name.as_str());
        }
        declaration
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<CollaborativeConfig, ConfigError> {
        CollaborativeConfig::parse(raw, target)
    }

    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&CollaborativeConfig>,
        after: Option<&CollaborativeConfig>,
    ) -> Hook<Option<String>> {
        if before.is_some() && after.is_none() && cx.has_rows()? {
            return Ok(Some(
                "collaborative snapshots, updates and history on existing rows would stay behind with nothing to delete them"
                    .to_owned(),
            ));
        }
        Ok(None)
    }

    fn check_params(
        &self,
        _config: &CollaborativeConfig,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        if MERGING.contains(&operation) {
            if let Some(obj) = params.as_object() {
                if obj.contains_key(DEFER_COMMIT_REASON) {
                    let mut cleaned = obj.clone();
                    cleaned.remove(DEFER_COMMIT_REASON);
                    return ajv::params_issues(file(), operation, &Value::Object(cleaned));
                }
            }
        }
        ajv::params_issues(file(), operation, params)
    }

    fn operation(
        &self,
        cx: &Cx<'_, CollaborativeConfig>,
        name: &str,
        params: &Value,
    ) -> Hook<Value> {
        match name {
            APPLY_UPDATE => apply_update(cx, params),
            READ_DRAFT => read_draft(cx, params),
            DRAFT => read_draft(cx, &Value::Object(Map::new())),
            COMMIT => commit(cx, params),
            DISCARD_DRAFT => discard_draft(cx),
            LIST_HISTORY => list_history(cx, params),
            SEND_PRESENCE => send_presence(cx, params),
            READ_DOCUMENT => read_document(cx, params),
            EDIT_DOCUMENT => edit_document(cx, params),
            ANNOTATE => annotate(cx, params),
            REMOVE_ANNOTATION => remove_annotation(cx, params),
            REPOINT_LINKS => repoint_links(cx, params),
            _ => Err(cx.defect(format!("{name} is not an operation of Collaborative"))),
        }
    }

    /// Holds each document a create or an update writes to the rules of its
    /// field (#1348), as a draft's are before they commit. One the write
    /// leaves as it was is not read again.
    fn validate(
        &self,
        view: &View<'_, CollaborativeConfig>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let (before, own) = match request {
            ValidationRequest::Create { own } => (None, *own),
            ValidationRequest::Update { before, after } => (Some(*before), *after),
            _ => return Ok(Vec::new()),
        };
        let mut issues = Vec::new();
        for (name, spec) in &view.config().documents {
            let Some(value) = own.get(name).filter(|value| !value.is_null()) else {
                continue;
            };
            if before.and_then(|before| before.get(name)) == Some(value) {
                continue;
            }
            issues.extend(
                richtext::issues(name, value, spec)
                    .into_iter()
                    .map(|issue| ValidationIssue::new(issue.path, issue.code, issue.message)),
            );
        }
        Ok(issues)
    }

    fn after_change(&self, cx: &Cx<'_, CollaborativeConfig>, change: &Change<'_>) -> Hook<()> {
        match change {
            Change::Create => {
                let own = cx.own();
                let specs = field_specs(cx)?;
                let doc = new_doc(cx, 0, "create");
                seed_doc_from_own(&doc, cx.config(), &specs, &own)
                    .map_err(|e| cx.defect(format!("write the draft: {e}")))?;
                let snap = export_snapshot(&doc, false).map_err(|e| cx.defect(e))?;
                let vv = doc.oplog_vv().encode();
                cx.set(DRAFT_SEQ, Value::from(0_i64))?;
                cx.set(COMMITTED_SEQ, Value::from(0_i64))?;
                cx.set(DRAFT_PENDING, Value::Bool(false))?;
                cx.set(PENDING_REASONS, Value::Array(Vec::new()))?;
                cx.set(COMMITS_COUNT, Value::from(0_i64))?;
                if !cx.caller().subject.is_empty() {
                    cx.set(LAST_EDITOR, Value::String(cx.caller().subject.clone()))?;
                }
                write_snapshot(cx, &snap, &vv, 0, false, true)?;
                Ok(())
            }
            Change::Update { before, .. } | Change::Restore { before } => row_changed(cx, before),
            // Another behavior's operation that wrote the row's own fields (an
            // approved proposal, a derived value): the draft follows, or its
            // next commit would put the fields back.
            Change::Operation {
                use_id,
                before: Some(before),
                ..
            } if *use_id != cx.use_id() => row_changed(cx, before),
            _ => Ok(()),
        }
    }
}

fn pad_key(n: i64) -> String {
    format!("{n:0>width$}", width = NUMBER_WIDTH)
}

fn current_seq(view: &View<'_, CollaborativeConfig>) -> i64 {
    view.get(DRAFT_SEQ).as_ref().and_then(as_i64).unwrap_or(0)
}

fn current_committed_seq(view: &View<'_, CollaborativeConfig>) -> i64 {
    view.get(COMMITTED_SEQ)
        .as_ref()
        .and_then(as_i64)
        .unwrap_or(0)
}

fn current_commits_count(view: &View<'_, CollaborativeConfig>) -> i64 {
    view.get(COMMITS_COUNT)
        .as_ref()
        .and_then(as_i64)
        .unwrap_or(0)
}

fn deterministic_peer_id(
    type_name: &str,
    row_key: &str,
    seq: i64,
    subject: &str,
    purpose: &str,
) -> u64 {
    let mut hasher = Sha256::new();
    hasher.update(type_name.as_bytes());
    hasher.update(b":");
    hasher.update(row_key.as_bytes());
    hasher.update(b":");
    hasher.update(seq.to_le_bytes());
    hasher.update(b":");
    hasher.update(subject.as_bytes());
    hasher.update(b":");
    hasher.update(purpose.as_bytes());
    let digest = hasher.finalize();
    let raw = u64::from_le_bytes(digest[..8].try_into().unwrap_or([1; 8]));
    // Keep within JS safe integer range (53 bits) and non-zero.
    let masked = raw & ((1_u64 << 53) - 1);
    if masked == 0 {
        1
    } else {
        masked
    }
}

// write_as makes what is written to the doc next this caller's, at a seq and
// for a purpose, so a run again writes the same bytes.
fn write_as(cx: &View<'_, CollaborativeConfig>, doc: &LoroDoc, seq: i64, purpose: &str) {
    let peer = deterministic_peer_id(
        cx.type_name(),
        cx.key().unwrap_or(""),
        seq,
        &cx.caller().subject,
        purpose,
    );
    let _ = doc.set_peer_id(peer);
}

fn empty_doc(config: &CollaborativeConfig) -> LoroDoc {
    let doc = LoroDoc::new();
    if !config.documents.is_empty() {
        tree::style(&doc);
    }
    doc
}

fn new_doc(cx: &View<'_, CollaborativeConfig>, seq: i64, purpose: &str) -> LoroDoc {
    let doc = empty_doc(cx.config());
    write_as(cx, &doc, seq, purpose);
    doc
}

fn field_specs(view: &View<'_, CollaborativeConfig>) -> Hook<BTreeMap<String, FieldSpec>> {
    Ok(view.config().field_specs.clone())
}

fn container_kind(
    field_name: &str,
    specs: &BTreeMap<String, FieldSpec>,
    own: &Map<String, Value>,
) -> ContainerKind {
    if let Some(spec) = specs.get(field_name) {
        if let Some(schema) = &spec.schema {
            if let Some(kind) = schema.get("x-collaborative-kind").and_then(Value::as_str) {
                return match kind {
                    "text" => ContainerKind::Text,
                    "list" => ContainerKind::List,
                    "document" => ContainerKind::Document,
                    _ => ContainerKind::Map,
                };
            }
            if let Some(ty) = schema_primary_type(schema) {
                return match ty {
                    "string" => ContainerKind::Text,
                    "array" => ContainerKind::List,
                    _ => ContainerKind::Map,
                };
            }
        }
        let tn = spec.type_name.as_str();
        if tn == "Generic.JSON" || tn.starts_with("Map<") {
            return ContainerKind::Map;
        }
        if tn.ends_with("[]") {
            return ContainerKind::List;
        }
        if tn == "string"
            || tn == "String"
            || tn.contains("String")
            || tn.contains("Markdown")
            || tn.contains("Name")
            || tn.contains("Slug")
        {
            return ContainerKind::Text;
        }
    }
    match own.get(field_name) {
        Some(Value::Array(_)) => ContainerKind::List,
        Some(Value::Object(_)) => ContainerKind::Map,
        _ => ContainerKind::Text,
    }
}

fn schema_primary_type(schema: &Value) -> Option<&str> {
    match schema.get("type") {
        Some(Value::String(s)) => Some(s.as_str()),
        Some(Value::Array(arr)) => arr.iter().filter_map(Value::as_str).find(|s| *s != "null"),
        _ => None,
    }
}

fn seed_doc_from_own(
    doc: &LoroDoc,
    config: &CollaborativeConfig,
    specs: &BTreeMap<String, FieldSpec>,
    own: &Map<String, Value>,
) -> LoroResult<()> {
    for name in &config.fields {
        seed_field(doc, config, specs, own, name)?;
    }
    doc.commit();
    Ok(())
}

// seed_field makes a field of the draft say what the row's does.
fn seed_field(
    doc: &LoroDoc,
    config: &CollaborativeConfig,
    specs: &BTreeMap<String, FieldSpec>,
    own: &Map<String, Value>,
    name: &str,
) -> LoroResult<()> {
    let nulls = doc.get_map(NULLS_CONTAINER);
    let kind = container_kind(name, specs, own);
    let val = own.get(name).cloned().unwrap_or(Value::Null);
    if val.is_null() {
        let _ = nulls.insert(name, true);
    } else {
        let _ = nulls.delete(name);
    }
    if let Some(spec) = config.documents.get(name) {
        let tree = doc.get_tree(name);
        let mut want = Doc::of_json(&val, spec);
        want.adopt(&tree::read(&tree, spec), spec);
        return tree::write(&tree, &want, spec);
    }
    if val.is_null() {
        clear_container(doc, name, kind);
    } else {
        write_value_to_container(doc, name, kind, &val);
    }
    Ok(())
}

fn clear_container(doc: &LoroDoc, name: &str, kind: ContainerKind) {
    match kind {
        ContainerKind::Text => {
            let text = doc.get_text(name);
            let len = text.len_unicode();
            if len > 0 {
                let _ = text.delete(0, len);
            }
        }
        ContainerKind::Map => {
            let map = doc.get_map(name);
            let _ = map.clear();
        }
        ContainerKind::List => {
            let list = doc.get_movable_list(name);
            let _ = list.clear();
        }
        // A document is never cleared: its blocks leave it (seed_field).
        ContainerKind::Document => {}
    }
}

// write_value_to_container leaves a field that says the value already as it
// is: to write a list again would replace the one somebody is editing.
fn write_value_to_container(doc: &LoroDoc, name: &str, kind: ContainerKind, val: &Value) {
    match kind {
        ContainerKind::Text => {
            let text: LoroText = doc.get_text(name);
            let next = val.as_str().unwrap_or("");
            let current = text.to_string();
            if current != next {
                let len = text.len_unicode();
                if len > 0 {
                    let _ = text.delete(0, len);
                }
                if !next.is_empty() {
                    let _ = text.insert(0, next);
                }
            }
        }
        ContainerKind::Map => {
            let map: LoroMap = doc.get_map(name);
            if loro_to_json(&map.get_deep_value()) == *val {
                return;
            }
            let _ = map.clear();
            if let Value::Object(obj) = val {
                populate_map(&map, obj);
            }
        }
        ContainerKind::List => {
            let list: LoroMovableList = doc.get_movable_list(name);
            if loro_to_json(&list.get_deep_value()) == *val {
                return;
            }
            let _ = list.clear();
            if let Value::Array(items) = val {
                populate_list(&list, items);
            }
        }
        ContainerKind::Document => {}
    }
}

fn populate_map(map: &LoroMap, obj: &Map<String, Value>) {
    for (k, v) in obj {
        match v {
            Value::Object(child_obj) => {
                if let Ok(child) = map.insert_container(k, LoroMap::new()) {
                    populate_map(&child, child_obj);
                }
            }
            Value::Array(child_arr) => {
                if let Ok(child) = map.insert_container(k, LoroMovableList::new()) {
                    populate_list(&child, child_arr);
                }
            }
            _ => {
                let _ = map.insert(k, json_to_loro_primitive(v));
            }
        }
    }
}

fn populate_list(list: &LoroMovableList, items: &[Value]) {
    for (idx, item) in items.iter().enumerate() {
        match item {
            Value::Object(child_obj) => {
                if let Ok(child) = list.insert_container(idx, LoroMap::new()) {
                    populate_map(&child, child_obj);
                }
            }
            Value::Array(child_arr) => {
                if let Ok(child) = list.insert_container(idx, LoroMovableList::new()) {
                    populate_list(&child, child_arr);
                }
            }
            _ => {
                let _ = list.insert(idx, json_to_loro_primitive(item));
            }
        }
    }
}

fn json_to_loro_primitive(val: &Value) -> LoroValue {
    match val {
        Value::Null => LoroValue::Null,
        Value::Bool(b) => LoroValue::Bool(*b),
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                LoroValue::I64(i)
            } else if let Some(f) = n.as_f64() {
                LoroValue::Double(f)
            } else {
                LoroValue::String(n.to_string().into())
            }
        }
        Value::String(s) => LoroValue::String(s.clone().into()),
        Value::Array(arr) => LoroValue::List(
            arr.iter()
                .map(json_to_loro_primitive)
                .collect::<Vec<_>>()
                .into(),
        ),
        Value::Object(obj) => {
            let mut m = std::collections::HashMap::with_capacity(obj.len());
            for (k, v) in obj {
                m.insert(k.clone(), json_to_loro_primitive(v));
            }
            LoroValue::from(m)
        }
    }
}

/// How many lists and maps deep a value of the draft is read: past it is
/// null. JSON readers stop near it (serde_json at 128), and an update can
/// nest a value as deep as it has bytes.
const DEEPEST_VALUE: usize = 100;

fn loro_to_json(val: &LoroValue) -> Value {
    loro_to_json_at(val, 0)
}

fn loro_to_json_at(val: &LoroValue, depth: usize) -> Value {
    match val {
        LoroValue::List(_) | LoroValue::Map(_) if depth == DEEPEST_VALUE => Value::Null,
        LoroValue::Null => Value::Null,
        LoroValue::Bool(b) => Value::Bool(*b),
        LoroValue::I64(i) => Value::from(*i),
        LoroValue::Double(f) => serde_json::Number::from_f64(*f)
            .map(Value::Number)
            .unwrap_or(Value::Null),
        LoroValue::String(s) => Value::String(s.as_ref().to_owned()),
        LoroValue::Binary(b) => Value::String(BASE64.encode(b.as_slice())),
        LoroValue::List(items) => Value::Array(
            items
                .iter()
                .map(|item| loro_to_json_at(item, depth + 1))
                .collect(),
        ),
        LoroValue::Map(entries) => {
            let mut sorted: BTreeMap<&String, &LoroValue> = BTreeMap::new();
            for (k, v) in entries.iter() {
                sorted.insert(k, v);
            }
            let mut out = Map::new();
            for (k, v) in sorted {
                out.insert(k.clone(), loro_to_json_at(v, depth + 1));
            }
            Value::Object(out)
        }
        LoroValue::Container(_) => Value::Null,
    }
}

fn read_fields_from_doc(
    doc: &LoroDoc,
    config: &CollaborativeConfig,
    specs: &BTreeMap<String, FieldSpec>,
    own: &Map<String, Value>,
) -> Map<String, Value> {
    let nulls = doc.get_map(NULLS_CONTAINER);
    let mut out = Map::new();
    for name in &config.fields {
        let kind = container_kind(name, specs, own);
        let marked_null = matches!(
            nulls.get(name),
            Some(ValueOrContainer::Value(LoroValue::Bool(true)))
        );
        let val = match kind {
            ContainerKind::Text => {
                let s = doc.get_text(name.as_str()).to_string();
                if marked_null && s.is_empty() {
                    Value::Null
                } else {
                    Value::String(s)
                }
            }
            ContainerKind::Map => {
                let deep = doc.get_map(name.as_str()).get_deep_value();
                let json_val = loro_to_json(&deep);
                if marked_null && json_val.as_object().is_some_and(Map::is_empty) {
                    Value::Null
                } else {
                    json_val
                }
            }
            ContainerKind::List => {
                let deep = doc.get_movable_list(name.as_str()).get_deep_value();
                let json_val = loro_to_json(&deep);
                if marked_null && json_val.as_array().is_some_and(Vec::is_empty) {
                    Value::Null
                } else {
                    json_val
                }
            }
            ContainerKind::Document => match config.documents.get(name) {
                Some(spec) => {
                    let tree = doc.get_tree(name.as_str());
                    let read = tree::read(&tree, spec);
                    let held_null = own.get(name).is_none_or(Value::is_null);
                    let null = marked_null || (held_null && tree::is_untouched(&tree));
                    if null && read.blocks.is_empty() && !spec.required {
                        Value::Null
                    } else {
                        richtext::value_of(&read)
                    }
                }
                None => Value::Null,
            },
        };
        out.insert(name.clone(), val);
    }
    out
}

fn export_snapshot(doc: &LoroDoc, shallow: bool) -> Result<Vec<u8>, String> {
    if shallow {
        let frontiers = doc.oplog_frontiers();
        doc.export(ExportMode::shallow_snapshot(&frontiers))
            .map_err(|e| format!("loro shallow export failed: {e}"))
    } else {
        doc.export(ExportMode::Snapshot)
            .map_err(|e| format!("loro export failed: {e}"))
    }
}

fn write_snapshot(
    cx: &Cx<'_, CollaborativeConfig>,
    snap: &[u8],
    vv: &[u8],
    seq: i64,
    shallow: bool,
    insert: bool,
) -> Hook<()> {
    let mut values = Map::new();
    values.insert("data".into(), Value::String(BASE64.encode(snap)));
    values.insert("versionVector".into(), Value::String(BASE64.encode(vv)));
    values.insert("seq".into(), Value::from(seq));
    values.insert("shallow".into(), Value::Bool(shallow));
    values.insert("bytes".into(), Value::from(snap.len() as i64));
    values.insert("updatedAt".into(), Value::from(cx.now()));
    if insert {
        cx.insert_row(SNAPSHOTS, SNAPSHOT_SLOT, values)
    } else {
        cx.update_row(SNAPSHOTS, SNAPSHOT_SLOT, values)
    }
}

#[derive(Clone, Debug)]
struct DraftMeta {
    draft_seq: i64,
    pending: bool,
    last_editor: String,
    pending_reasons: Vec<Value>,
}

fn read_draft_meta(view: &View<'_, CollaborativeConfig>, meta_row: Option<&SubRow>) -> DraftMeta {
    let row_seq = current_seq(view);
    let row_committed = current_committed_seq(view);
    let row_pending = view
        .get(DRAFT_PENDING)
        .and_then(|v| v.as_bool())
        .unwrap_or(row_seq > row_committed);
    let row_editor = view
        .get(LAST_EDITOR)
        .and_then(|v| v.as_str().map(ToOwned::to_owned))
        .unwrap_or_default();
    let row_reasons = view
        .get(PENDING_REASONS)
        .and_then(|v| v.as_array().cloned())
        .unwrap_or_default();

    if let Some(row) = meta_row {
        if let Some(raw) = row.values.get("data").and_then(Value::as_str) {
            if let Ok(Value::Object(obj)) = serde_json::from_str::<Value>(raw) {
                let meta_seq = obj
                    .get("draftSeq")
                    .and_then(as_i64)
                    .or_else(|| row.values.get("seq").and_then(as_i64))
                    .unwrap_or(row_seq);
                if meta_seq >= row_seq {
                    return DraftMeta {
                        draft_seq: meta_seq,
                        pending: obj
                            .get("pending")
                            .and_then(Value::as_bool)
                            .unwrap_or(row_pending),
                        last_editor: obj
                            .get("lastEditor")
                            .and_then(Value::as_str)
                            .map(ToOwned::to_owned)
                            .unwrap_or(row_editor),
                        pending_reasons: obj
                            .get("pendingReasons")
                            .and_then(Value::as_array)
                            .cloned()
                            .unwrap_or(row_reasons),
                    };
                }
            }
        }
    }

    DraftMeta {
        draft_seq: row_seq,
        pending: row_pending,
        last_editor: row_editor,
        pending_reasons: row_reasons,
    }
}

fn write_draft_meta(cx: &Cx<'_, CollaborativeConfig>, meta: &DraftMeta, exists: bool) -> Hook<()> {
    let mut obj = Map::new();
    obj.insert("draftSeq".into(), Value::from(meta.draft_seq));
    obj.insert("pending".into(), Value::Bool(meta.pending));
    obj.insert("lastEditor".into(), Value::String(meta.last_editor.clone()));
    obj.insert(
        "pendingReasons".into(),
        Value::Array(meta.pending_reasons.clone()),
    );
    let encoded = serde_json::to_string(&Value::Object(obj))
        .map_err(|e| cx.defect(format!("encode draft meta: {e}")))?;
    let mut values = Map::new();
    values.insert("data".into(), Value::String(encoded.clone()));
    values.insert("versionVector".into(), Value::String(String::new()));
    values.insert("seq".into(), Value::from(meta.draft_seq));
    values.insert("shallow".into(), Value::Bool(false));
    values.insert("bytes".into(), Value::from(encoded.len() as i64));
    values.insert("updatedAt".into(), Value::from(cx.now()));
    if exists {
        cx.update_row(SNAPSHOTS, META_SLOT, values)
    } else {
        cx.insert_row(SNAPSHOTS, META_SLOT, values)
    }
}

struct LoadedDoc {
    doc: LoroDoc,
    snap: Option<SubRow>,
    meta: DraftMeta,
    meta_exists: bool,
    updates: Vec<SubRow>,
    /// What the row held had to be written to the doc, for no snapshot has
    /// it: the next write of the draft stores a snapshot.
    seeded: bool,
}

// load_doc is the row's draft: its snapshot and the updates since. A row
// older than its use of Collaborative has no snapshot, and one whose field
// joined later has none of the field, so what `own` holds is written first,
// by a peer its content names: every reader makes the same bytes of the same
// row, and one's update applies to what another was given.
fn load_doc(
    view: &View<'_, CollaborativeConfig>,
    specs: &BTreeMap<String, FieldSpec>,
    own: &Map<String, Value>,
) -> Hook<LoadedDoc> {
    let snaps = view.sub_rows(SNAPSHOTS)?;
    let updates = view.sub_rows(UPDATES)?;
    let mut snap: Option<SubRow> = None;
    let mut meta_row: Option<SubRow> = None;
    for r in snaps {
        if r.key == SNAPSHOT_SLOT {
            snap = Some(r);
        } else if r.key == META_SLOT {
            meta_row = Some(r);
        }
    }
    let meta_exists = meta_row.is_some();
    let meta = read_draft_meta(view, meta_row.as_ref());
    let config = view.config();
    let doc = empty_doc(config);
    let seed = |fields: &[&String]| -> Hook<()> {
        let held: Vec<(&String, Option<&Value>)> =
            fields.iter().map(|name| (*name, own.get(*name))).collect();
        let content = serde_json::to_string(&held)
            .map_err(|e| view.defect(format!("encode the row's fields: {e}")))?;
        let purpose = format!("baseline:{content}");
        let key = view.key().unwrap_or("");
        let peer = deterministic_peer_id(view.type_name(), key, 0, "", &purpose);
        doc.set_peer_id(peer)
            .and_then(|()| {
                fields
                    .iter()
                    .try_for_each(|name| seed_field(&doc, config, specs, own, name))
            })
            .map_err(|e| view.defect(format!("write the draft: {e}")))?;
        doc.commit();
        Ok(())
    };
    let mut seeded = false;
    if let Some(ref snap_row) = snap {
        if let Some(b64) = snap_row.values.get("data").and_then(Value::as_str) {
            let bytes = BASE64
                .decode(b64)
                .map_err(|e| view.defect(format!("stored snapshot is not valid base64: {e}")))?;
            if !bytes.is_empty() {
                doc.import(&bytes)
                    .map_err(|e| view.defect(format!("stored snapshot failed to import: {e}")))?;
            }
        }
    } else {
        seed(&config.fields.iter().collect::<Vec<_>>())?;
        seeded = true;
    }
    for row in &updates {
        if let Some(b64) = row.values.get("data").and_then(Value::as_str) {
            let bytes = BASE64.decode(b64).map_err(|e| {
                view.defect(format!(
                    "stored update {} is not valid base64: {e}",
                    row.key
                ))
            })?;
            if !bytes.is_empty() {
                doc.import(&bytes).map_err(|e| {
                    view.defect(format!("stored update {} failed to import: {e}", row.key))
                })?;
            }
        }
    }
    if snap.is_some() {
        let joined: Vec<&String> = config
            .documents
            .iter()
            .filter(|(name, spec)| {
                let value = own.get(*name).unwrap_or(&Value::Null);
                tree::is_untouched(&doc.get_tree(name.as_str()))
                    && !Doc::of_json(value, spec).blocks.is_empty()
            })
            .map(|(name, _)| name)
            .collect();
        if !joined.is_empty() {
            seed(&joined)?;
            seeded = true;
        }
    }
    write_as(view, &doc, meta.draft_seq, "load");
    Ok(LoadedDoc {
        doc,
        snap,
        meta,
        meta_exists,
        updates,
        seeded,
    })
}

// row_changed brings the draft in step with a write of the row's own fields
// that did not come through it. A document field says the new value by the
// smallest edit; one the write left alone keeps its uncommitted edits. Every
// other field is written again where the draft says something else than the
// row. Open editors get all of it as the draft's next update, whichever
// field it is of: an edit made on a draft they never saw the change to would
// wait for it for ever (#1360).
fn row_changed(cx: &Cx<'_, CollaborativeConfig>, before: &Map<String, Value>) -> Hook<()> {
    let own = cx.own();
    let config = cx.config();
    let differs = |name: &String| own.get(name) != before.get(name);
    if !config.fields.iter().any(differs) {
        return Ok(());
    }
    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists,
        updates,
        ..
    } = load_doc(cx, &specs, before)?;
    let next_seq = meta.draft_seq + 1;
    let base = doc.oplog_vv();
    write_as(cx, &doc, next_seq, "row_update");
    for name in &config.fields {
        if !config.documents.contains_key(name) || differs(name) {
            seed_field(&doc, config, &specs, &own, name)
                .map_err(|e| cx.defect(format!("write the draft: {e}")))?;
        }
    }
    doc.commit();

    // The edits of a document the write left alone still wait.
    let waiting: HashSet<&String> = if meta.pending {
        let draft = read_fields_from_doc(&doc, config, &specs, &own);
        config
            .documents
            .iter()
            .filter(|(name, spec)| {
                let row = own.get(*name).unwrap_or(&Value::Null);
                let draft = draft.get(*name).unwrap_or(&Value::Null);
                !differs(name)
                    && (row.is_null() != draft.is_null()
                        || !Doc::of_json(row, spec).same(&Doc::of_json(draft, spec), spec))
            })
            .map(|(name, _)| name)
            .collect()
    } else {
        HashSet::new()
    };
    let pending = !waiting.is_empty();
    let reasons: Vec<Value> = meta
        .pending_reasons
        .iter()
        .filter(|reason| {
            let field = reason.get("field").and_then(Value::as_str);
            field.is_some_and(|field| waiting.iter().any(|name| *name == field))
        })
        .cloned()
        .collect();

    let snap = export_snapshot(&doc, false).map_err(|e| cx.defect(e))?;
    let vv = doc.oplog_vv().encode();
    write_snapshot(cx, &snap, &vv, next_seq, false, existing_snap.is_none())?;
    for row in updates {
        cx.delete_row(UPDATES, &row.key)?;
    }
    let next_editor = if cx.caller().subject.is_empty() {
        meta.last_editor
    } else {
        cx.caller().subject.clone()
    };
    if meta_exists {
        write_draft_meta(
            cx,
            &DraftMeta {
                draft_seq: next_seq,
                pending,
                last_editor: next_editor.clone(),
                pending_reasons: reasons.clone(),
            },
            true,
        )?;
    }
    cx.set(DRAFT_SEQ, Value::from(next_seq))?;
    if !pending {
        cx.set(COMMITTED_SEQ, Value::from(next_seq))?;
    }
    cx.set(DRAFT_PENDING, Value::Bool(pending))?;
    cx.set(PENDING_REASONS, Value::Array(reasons.clone()))?;
    if !next_editor.is_empty() {
        cx.set(LAST_EDITOR, Value::String(next_editor.clone()))?;
    }
    let bytes = updates_since(&doc, &base).map_err(|e| cx.defect(e))?;
    signal_update(
        cx,
        &UpdateSignal {
            seq: next_seq,
            author: &next_editor,
            client_id: None,
            update: &bytes,
            committed: !pending,
            reasons: &reasons,
        },
    )
}

fn updates_since(doc: &LoroDoc, base: &VersionVector) -> Result<Vec<u8>, String> {
    doc.export(ExportMode::updates(base))
        .map_err(|e| format!("loro update export failed: {e}"))
}

/// What a `draftUpdate` signal says.
struct UpdateSignal<'a> {
    seq: i64,
    author: &'a str,
    client_id: Option<&'a str>,
    update: &'a [u8],
    committed: bool,
    reasons: &'a [Value],
}

// signal_update sends open editors an update of the draft, with its bytes
// when they are few. A signal holds only so much, and a document may break
// rules in many places, so it leaves out the bytes, and then the last
// reasons, rather than refuse the edit: `readDraft` has both.
fn signal_update(cx: &Cx<'_, CollaborativeConfig>, update: &UpdateSignal<'_>) -> Hook<()> {
    let mut sig = Map::new();
    sig.insert("seq".into(), Value::from(update.seq));
    sig.insert("author".into(), Value::String(update.author.to_owned()));
    if let Some(cid) = update.client_id {
        sig.insert("clientId".into(), Value::String(cid.to_owned()));
    }
    sig.insert("bytes".into(), Value::from(update.update.len() as i64));
    let encoded = BASE64.encode(update.update);
    if encoded.len() <= INLINE_SIGNAL_UPDATE_MAX_B64 {
        sig.insert("update".into(), Value::String(encoded));
    }
    sig.insert("pending".into(), Value::Bool(!update.committed));
    sig.insert("committed".into(), Value::Bool(update.committed));
    sig.insert(
        "pendingReasons".into(),
        Value::Array(update.reasons.to_vec()),
    );
    let size = |sig: &Map<String, Value>| serde_json::to_vec(sig).map_or(0, |bytes| bytes.len());
    if size(&sig) > MAX_SIGNAL_DATA_BYTES {
        sig.shift_remove("update");
    }
    let mut kept = update.reasons.len();
    while size(&sig) > MAX_SIGNAL_DATA_BYTES && kept > 0 {
        kept -= 1;
        let reasons = update.reasons[..kept].to_vec();
        sig.insert("pendingReasons".into(), Value::Array(reasons));
    }
    cx.signal(SIGNAL_DRAFT_UPDATE, Value::Object(sig))
}

/// A draft's snapshot after a commit.
struct Compacted {
    snap: Vec<u8>,
    /// The deletion of blocks that left a document long ago, which open
    /// editors have not got; empty when there was none.
    purged: Vec<u8>,
}

// compact exports the snapshot a commit stores. At a cut, the snapshot's
// history starts at this commit, and blocks that had left their document by
// the start of the history until now are deleted for good (#1348): an edit
// based on a time before the cut is refused from here on, so none can want
// them back. The cut is the version before the deletion, so an editor who has
// everything but the deletion still builds on what the snapshot holds.
fn compact(
    cx: &Cx<'_, CollaborativeConfig>,
    doc: &LoroDoc,
    seq: i64,
    shallow: bool,
) -> Hook<Compacted> {
    let documents = &cx.config().documents;
    let mut purged = Vec::new();
    if !shallow || documents.is_empty() || !doc.is_shallow() {
        let snap = export_snapshot(doc, shallow).map_err(|e| cx.defect(e))?;
        return Ok(Compacted { snap, purged });
    }
    let failed = |e: LoroError| cx.defect(format!("delete the blocks that left: {e}"));
    let cut = doc.oplog_frontiers();
    let base = doc.oplog_vv();
    doc.checkout(&doc.shallow_since_frontiers())
        .map_err(failed)?;
    let long: Vec<HashSet<TreeID>> = documents
        .keys()
        .map(|name| tree::gone(&doc.get_tree(name.as_str())))
        .collect();
    doc.try_checkout_to_latest().map_err(failed)?;
    write_as(cx, doc, seq, "purge");
    let mut count = 0;
    for (name, long) in documents.keys().zip(&long) {
        let tree = doc.get_tree(name.as_str());
        count += tree::purge(&tree, long, PURGE_MOST - count).map_err(failed)?;
    }
    doc.commit();
    if count > 0 {
        purged = updates_since(doc, &base).map_err(|e| cx.defect(e))?;
    }
    let snap = doc
        .export(ExportMode::shallow_snapshot(&cut))
        .map_err(|e| cx.defect(format!("loro shallow export failed: {e}")))?;
    Ok(Compacted { snap, purged })
}

fn signal_purge(cx: &Cx<'_, CollaborativeConfig>, seq: i64, purged: &[u8]) -> Hook<()> {
    if purged.is_empty() {
        return Ok(());
    }
    signal_update(
        cx,
        &UpdateSignal {
            seq,
            author: &cx.caller().subject,
            client_id: None,
            update: purged,
            committed: true,
            reasons: &[],
        },
    )
}

fn is_stale_base_error(err: &LoroError) -> bool {
    let msg = err.to_string().to_lowercase();
    msg.contains("shallow")
        || msg.contains("outdated")
        || msg.contains("missing")
        || msg.contains("before")
        || msg.contains("history")
}

fn validate_merged_fields(
    cx: &Cx<'_, CollaborativeConfig>,
    specs: &BTreeMap<String, FieldSpec>,
    merged: &Map<String, Value>,
) -> Hook<Vec<PendingReason>> {
    let mut reasons = Vec::new();
    // The fields the row's own validation is asked about: a document that
    // breaks its rules has its reasons already.
    let mut asked = merged.clone();
    for name in &cx.config().fields {
        let val = merged.get(name).unwrap_or(&Value::Null);
        if let Some(spec) = cx.config().documents.get(name) {
            let found = richtext::issues(name, val, spec);
            if !found.is_empty() {
                asked.shift_remove(name);
            }
            reasons.extend(found.into_iter().map(|issue| PendingReason {
                field: Some(name.clone()),
                code: issue.code.to_owned(),
                message: issue.message,
            }));
            continue;
        }
        if let Some(spec) = specs.get(name) {
            if let Some(schema) = &spec.schema {
                for issue in ajv::issues(schema, val, ajv::Words::Params) {
                    reasons.push(PendingReason {
                        field: Some(name.clone()),
                        code: "schema".to_owned(),
                        message: if issue.path.is_empty() {
                            issue.message
                        } else {
                            format!("{}: {}", issue.path, issue.message)
                        },
                    });
                }
            }
        }
    }
    match cx.validate_update(&Value::Object(asked)) {
        Ok(()) => {}
        Err(Stop::Refuse(refusal)) => {
            reasons.push(PendingReason {
                field: None,
                code: refusal.code.as_str().to_owned(),
                message: refusal.message,
            });
        }
        Err(other) => return Err(other),
    }
    Ok(reasons)
}

fn active_contributors(rows: &[SubRow], extra_subject: Option<&str>) -> Vec<String> {
    let mut names: Vec<String> = rows
        .iter()
        .filter(|r| r.values.get("updatesCount").and_then(as_i64).unwrap_or(0) > 0)
        .map(|r| r.key.clone())
        .collect();
    if let Some(subject) = extra_subject {
        if !subject.is_empty() && !names.iter().any(|n| n == subject) {
            names.push(subject.to_owned());
        }
    }
    names.sort();
    names
}

fn record_history_entry(
    cx: &Cx<'_, CollaborativeConfig>,
    entry_num: i64,
    seq: i64,
    merged: &Map<String, Value>,
    contributors: &[String],
    last_editor: &str,
) -> Hook<()> {
    if !cx.config().history.enabled {
        return Ok(());
    }
    let existing = cx.sub_rows(HISTORY)?;
    let mut vals = Map::new();
    vals.insert("seq".into(), Value::from(seq));
    vals.insert("values".into(), Value::Object(merged.clone()));
    vals.insert(
        "contributors".into(),
        Value::Array(contributors.iter().cloned().map(Value::String).collect()),
    );
    vals.insert("lastEditor".into(), Value::String(last_editor.to_owned()));
    vals.insert(
        "committedBy".into(),
        Value::String(cx.caller().subject.clone()),
    );
    vals.insert("committedAt".into(), Value::from(cx.now()));
    cx.insert_row(HISTORY, &pad_key(entry_num), vals)?;

    // Truncate oldest history entries beyond max_entries.
    let max_entries = cx.config().history.max_entries.max(1) as usize;
    let total = existing.len() + 1;
    if total > max_entries {
        let drop_count = total - max_entries;
        for old in existing.iter().take(drop_count) {
            cx.delete_row(HISTORY, &old.key)?;
        }
    }
    Ok(())
}

fn reset_draft_contributors(cx: &Cx<'_, CollaborativeConfig>, rows: &[SubRow]) -> Hook<()> {
    for row in rows {
        let count = row.values.get("updatesCount").and_then(as_i64).unwrap_or(0);
        if count > 0 {
            let mut vals = Map::new();
            vals.insert("updatesCount".into(), Value::from(0_i64));
            cx.update_row(CONTRIBUTORS, &row.key, vals)?;
        }
    }
    Ok(())
}

fn apply_update(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let update_b64 = params
        .get("update")
        .and_then(Value::as_str)
        .ok_or_else(|| cx.veto(Veto::new("update is required").with_code(VETO_INVALID_UPDATE)))?;
    let client_id = params.get("clientId").and_then(Value::as_str);
    let commit_override = params.get("commit").and_then(Value::as_bool);

    let raw_bytes = BASE64.decode(update_b64).map_err(|e| {
        cx.veto(
            Veto::new(format!("update is not valid base64: {e}")).with_code(VETO_INVALID_UPDATE),
        )
    })?;
    if raw_bytes.len() > cx.config().max_update_bytes {
        return Err(cx.veto(
            Veto::new(format!(
                "update is {} bytes, exceeding maxUpdateBytes ({})",
                raw_bytes.len(),
                cx.config().max_update_bytes
            ))
            .with_code(VETO_UPDATE_TOO_LARGE),
        ));
    }

    let contributors = cx.sub_rows(CONTRIBUTORS)?;
    let window = take_turn(cx, &contributors)?;
    let specs = field_specs(cx)?;
    let loaded = load_doc(cx, &specs, &cx.own())?;
    let status = loaded.doc.import(&raw_bytes).map_err(|err| {
        let code = if is_stale_base_error(&err) {
            VETO_STALE_BASE
        } else {
            VETO_INVALID_UPDATE
        };
        cx.veto(Veto::new(format!("failed to import Loro update: {err}")).with_code(code))
    })?;
    // An update built on edits this draft never got (one that was discarded,
    // say) would be kept and never show, and what its editor typed be lost
    // without a word.
    if status.pending.is_some() {
        return Err(cx.veto(
            Veto::new("the update builds on edits this draft does not have")
                .with_code(VETO_STALE_BASE),
        ));
    }
    let landed = land(
        cx,
        &specs,
        loaded,
        Landing {
            contributors,
            window,
            bytes: raw_bytes,
            client_id,
            commit: commit_override,
            deferred: deferred(params),
        },
    )?;
    let mut out = landed.state();
    out.insert("values".into(), Value::Object(landed.values));
    out.insert(
        "contributors".into(),
        Value::Array(landed.contributors.into_iter().map(Value::String).collect()),
    );
    out.insert(
        "lastEditor".into(),
        Value::String(cx.caller().subject.clone()),
    );
    out.insert("compacted".into(), Value::Bool(landed.compacted));
    Ok(Value::Object(out))
}

/// An editor's updates in the current window and the current draft, the one
/// being made with them.
struct Window {
    start: i64,
    count: i64,
    updates: i64,
}

// take_turn counts an update against its editor's rate, and refuses one too
// many.
fn take_turn(cx: &Cx<'_, CollaborativeConfig>, contributors: &[SubRow]) -> Hook<Window> {
    let subject = &cx.caller().subject;
    let now = cx.now();
    let Some(row) = contributors.iter().find(|r| r.key == *subject) else {
        return Ok(Window {
            start: now,
            count: 1,
            updates: 1,
        });
    };
    let held = |name: &str| row.values.get(name).and_then(as_i64).unwrap_or(0);
    let updates = held("updatesCount") + 1;
    if now - held("windowStartAt") >= RATE_WINDOW_MS {
        return Ok(Window {
            start: now,
            count: 1,
            updates,
        });
    }
    if held("windowCount") >= cx.config().max_updates_per_minute {
        return Err(cx.veto(
            Veto::new(format!(
                "editor {subject} exceeded maxUpdatesPerMinute ({})",
                cx.config().max_updates_per_minute
            ))
            .with_code(VETO_RATE_LIMITED),
        ));
    }
    Ok(Window {
        start: held("windowStartAt"),
        count: held("windowCount") + 1,
        updates,
    })
}

// deferred is why the host's database refused the commit this same edit made
// a moment ago, when it runs the operation again.
fn deferred(params: &Value) -> Option<PendingReason> {
    let reason = params.get(DEFER_COMMIT_REASON)?.as_object()?;
    let text = |name: &str| reason.get(name).and_then(Value::as_str);
    Some(PendingReason {
        message: text("message")?.to_owned(),
        code: text("code").unwrap_or("db_constraint").to_owned(),
        field: text("field").map(ToOwned::to_owned),
    })
}

/// An edit merged into a loaded draft, on its way into the stored one.
struct Landing<'a> {
    contributors: Vec<SubRow>,
    window: Window,
    /// The edit's Loro update, which other editors get.
    bytes: Vec<u8>,
    client_id: Option<&'a str>,
    /// Whether it commits; the config's `autoCommit` when absent.
    commit: Option<bool>,
    deferred: Option<PendingReason>,
}

/// What came of it.
struct Landed {
    seq: i64,
    committed_seq: i64,
    committed: bool,
    reasons: Vec<Value>,
    values: Map<String, Value>,
    contributors: Vec<String>,
    compacted: bool,
}

impl Landed {
    // state is what every operation that merges an edit answers.
    fn state(&self) -> Map<String, Value> {
        let mut out = Map::new();
        out.insert("seq".into(), Value::from(self.seq));
        out.insert("committedSeq".into(), Value::from(self.committed_seq));
        out.insert("committed".into(), Value::Bool(self.committed));
        out.insert("pending".into(), Value::Bool(!self.committed));
        out.insert("pendingReasons".into(), Value::Array(self.reasons.clone()));
        out
    }
}

// land stores an edit the loaded draft already has: it holds the merged
// fields to their rules, commits them to the row when they meet them, or
// keeps the edit in the draft with the reasons, and tells the open editors.
fn land(
    cx: &Cx<'_, CollaborativeConfig>,
    specs: &BTreeMap<String, FieldSpec>,
    loaded: LoadedDoc,
    landing: Landing<'_>,
) -> Hook<Landed> {
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists,
        updates: pending_updates,
        seeded,
    } = loaded;
    let Landing {
        contributors: contrib_rows,
        window,
        bytes: raw_bytes,
        client_id,
        commit: commit_override,
        deferred: defer_reason,
    } = landing;
    let subject = cx.caller().subject.clone();
    let now = cx.now();
    let known_contributor = contrib_rows.iter().any(|r| r.key == subject);
    let mut purged = Vec::new();

    // Enforce maxDocumentBytes (check compacted snapshot size if raw estimate exceeds limit).
    let snap_bytes_est = existing_snap
        .as_ref()
        .and_then(|r| r.values.get("bytes").and_then(as_i64))
        .unwrap_or(0) as usize;
    let pending_bytes_est: usize = pending_updates
        .iter()
        .map(|r| r.values.get("bytes").and_then(as_i64).unwrap_or(0) as usize)
        .sum();
    let mut cached_snapshot: Option<Vec<u8>> = None;
    if snap_bytes_est + pending_bytes_est + raw_bytes.len() > cx.config().max_document_bytes {
        let full = export_snapshot(&doc, false).map_err(|e| cx.defect(e))?;
        if full.len() > cx.config().max_document_bytes {
            return Err(cx.veto(
                Veto::new(format!(
                    "merged document is {} bytes, exceeding maxDocumentBytes ({})",
                    full.len(),
                    cx.config().max_document_bytes
                ))
                .with_code(VETO_DOCUMENT_TOO_LARGE),
            ));
        }
        cached_snapshot = Some(full);
    }

    let own = cx.own();
    let merged = read_fields_from_doc(&doc, cx.config(), specs, &own);
    let mut reasons = validate_merged_fields(cx, specs, &merged)?;
    let deferred_by_host = defer_reason.is_some();
    if let Some(reason) = defer_reason {
        reasons.push(reason);
    }

    let next_seq = meta.draft_seq + 1;
    let mut committed_seq = current_committed_seq(cx);
    let contributors = active_contributors(&contrib_rows, Some(&subject));

    let want_commit = !deferred_by_host && commit_override.unwrap_or(cx.config().auto_commit);
    let mut committed = false;
    let mut compacted = false;

    if want_commit && reasons.is_empty() {
        match cx.update(&Value::Object(merged.clone())) {
            Ok(_) => {
                committed = true;
                committed_seq = next_seq;
                let commits_count = current_commits_count(cx) + 1;
                let use_shallow = cx.config().shallow_after_commits > 0
                    && commits_count % cx.config().shallow_after_commits == 0;
                let snap = match (use_shallow, cached_snapshot.take()) {
                    (false, Some(s)) => s,
                    _ => {
                        let compacted = compact(cx, &doc, next_seq, use_shallow)?;
                        purged = compacted.purged;
                        compacted.snap
                    }
                };
                let vv = doc.oplog_vv().encode();
                write_snapshot(
                    cx,
                    &snap,
                    &vv,
                    next_seq,
                    use_shallow,
                    existing_snap.is_none(),
                )?;
                write_draft_meta(
                    cx,
                    &DraftMeta {
                        draft_seq: next_seq,
                        pending: false,
                        last_editor: subject.clone(),
                        pending_reasons: Vec::new(),
                    },
                    meta_exists,
                )?;
                for old in &pending_updates {
                    cx.delete_row(UPDATES, &old.key)?;
                }
                compacted = true;

                // Update contributor rate window while resetting updatesCount for the next draft batch.
                upsert_contributor(
                    cx,
                    &subject,
                    known_contributor,
                    0,
                    next_seq,
                    now,
                    window.start,
                    window.count,
                )?;
                for row in &contrib_rows {
                    if row.key != subject {
                        let count = row.values.get("updatesCount").and_then(as_i64).unwrap_or(0);
                        if count > 0 {
                            let mut vals = Map::new();
                            vals.insert("updatesCount".into(), Value::from(0_i64));
                            cx.update_row(CONTRIBUTORS, &row.key, vals)?;
                        }
                    }
                }

                record_history_entry(
                    cx,
                    commits_count,
                    next_seq,
                    &merged,
                    &contributors,
                    &subject,
                )?;

                cx.set(DRAFT_SEQ, Value::from(next_seq))?;
                cx.set(COMMITTED_SEQ, Value::from(committed_seq))?;
                cx.set(DRAFT_PENDING, Value::Bool(false))?;
                cx.set(LAST_EDITOR, Value::String(subject.clone()))?;
                cx.set(PENDING_REASONS, Value::Array(Vec::new()))?;
                cx.set(COMMITS_COUNT, Value::from(commits_count))?;
            }
            Err(Stop::Refuse(refusal)) => {
                // Another behavior's guard refused the commit: keep the merged
                // CRDT draft pending with the refusal reason.
                reasons.push(PendingReason {
                    field: None,
                    code: refusal.code.as_str().to_owned(),
                    message: refusal.message,
                });
            }
            Err(other) => return Err(other),
        }
    }

    if !committed {
        let should_compact =
            seeded || pending_updates.len() + 1 >= cx.config().compact_after_updates;
        if should_compact {
            let existing_shallow = existing_snap
                .as_ref()
                .and_then(|r| r.values.get("shallow").and_then(Value::as_bool))
                .unwrap_or(false);
            let snap = match cached_snapshot.take() {
                Some(s) => s,
                None => export_snapshot(&doc, false).map_err(|e| cx.defect(e))?,
            };
            let vv = doc.oplog_vv().encode();
            write_snapshot(
                cx,
                &snap,
                &vv,
                next_seq,
                existing_shallow,
                existing_snap.is_none(),
            )?;
            for old in &pending_updates {
                cx.delete_row(UPDATES, &old.key)?;
            }
            compacted = true;
        } else {
            let mut upd = Map::new();
            upd.insert("data".into(), Value::String(BASE64.encode(&raw_bytes)));
            upd.insert("author".into(), Value::String(subject.clone()));
            if let Some(cid) = client_id {
                upd.insert("clientId".into(), Value::String(cid.to_owned()));
            }
            upd.insert("bytes".into(), Value::from(raw_bytes.len() as i64));
            upd.insert("createdAt".into(), Value::from(now));
            cx.insert_row(UPDATES, &pad_key(next_seq), upd)?;
        }

        upsert_contributor(
            cx,
            &subject,
            known_contributor,
            window.updates,
            next_seq,
            now,
            window.start,
            window.count,
        )?;

        let reasons_json: Vec<Value> = reasons.iter().map(PendingReason::to_value).collect();
        write_draft_meta(
            cx,
            &DraftMeta {
                draft_seq: next_seq,
                pending: true,
                last_editor: subject.clone(),
                pending_reasons: reasons_json.clone(),
            },
            meta_exists,
        )?;
        cx.set(DRAFT_SEQ, Value::from(next_seq))?;
        cx.set(DRAFT_PENDING, Value::Bool(true))?;
        cx.set(LAST_EDITOR, Value::String(subject.clone()))?;
        cx.set(PENDING_REASONS, Value::Array(reasons_json))?;
    }

    let reasons_json: Vec<Value> = reasons.iter().map(PendingReason::to_value).collect();
    signal_update(
        cx,
        &UpdateSignal {
            seq: next_seq,
            author: &subject,
            client_id,
            update: &raw_bytes,
            committed,
            reasons: &reasons_json,
        },
    )?;
    signal_purge(cx, next_seq, &purged)?;

    if committed {
        let mut csig = Map::new();
        csig.insert("seq".into(), Value::from(next_seq));
        csig.insert("committedBy".into(), Value::String(subject.clone()));
        csig.insert("lastEditor".into(), Value::String(subject.clone()));
        csig.insert(
            "contributors".into(),
            Value::Array(contributors.iter().cloned().map(Value::String).collect()),
        );
        cx.signal(SIGNAL_DRAFT_COMMITTED, Value::Object(csig))?;
    }

    Ok(Landed {
        seq: next_seq,
        committed_seq,
        committed,
        reasons: reasons_json,
        values: merged,
        contributors,
        compacted,
    })
}

#[allow(clippy::too_many_arguments)]
fn upsert_contributor(
    cx: &Cx<'_, CollaborativeConfig>,
    subject: &str,
    exists: bool,
    updates_count: i64,
    last_seq: i64,
    now: i64,
    window_start: i64,
    window_count: i64,
) -> Hook<()> {
    if subject.is_empty() {
        return Ok(());
    }
    let mut vals = Map::new();
    vals.insert("updatesCount".into(), Value::from(updates_count));
    vals.insert("lastUpdateSeq".into(), Value::from(last_seq));
    vals.insert("lastUpdateAt".into(), Value::from(now));
    vals.insert("windowStartAt".into(), Value::from(window_start));
    vals.insert("windowCount".into(), Value::from(window_count));
    if exists {
        cx.update_row(CONTRIBUTORS, subject, vals)
    } else {
        cx.insert_row(CONTRIBUTORS, subject, vals)
    }
}

fn read_draft(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let since_seq = params.get("sinceSeq").and_then(as_i64);
    let include_snapshot = params.get("includeSnapshot").and_then(Value::as_bool);

    let own = cx.own();
    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        updates: pending_updates,
        ..
    } = load_doc(cx, &specs, &own)?;
    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;
    let merged = read_fields_from_doc(&doc, cx.config(), &specs, &own);

    let draft_seq = meta.draft_seq;
    let committed_seq = current_committed_seq(cx);
    let pending = meta.pending;
    let pending_reasons = meta.pending_reasons;
    let last_editor = (!meta.last_editor.is_empty()).then_some(meta.last_editor);
    let snap_seq = existing_snap
        .as_ref()
        .and_then(|r| r.values.get("seq").and_then(as_i64))
        .unwrap_or(0);
    let shallow = existing_snap
        .as_ref()
        .and_then(|r| r.values.get("shallow").and_then(Value::as_bool))
        .unwrap_or(false);

    let can_incremental = since_seq.is_some_and(|s| s >= snap_seq);
    let send_snapshot = match include_snapshot {
        Some(true) => true,
        Some(false) => !can_incremental,
        None => !can_incremental,
    };

    let vv = doc.oplog_vv().encode();
    let mut out = Map::new();
    out.insert("draftSeq".into(), Value::from(draft_seq));
    out.insert("committedSeq".into(), Value::from(committed_seq));
    out.insert("pending".into(), Value::Bool(pending));
    out.insert("pendingReasons".into(), Value::Array(pending_reasons));
    if let Some(editor) = last_editor {
        if !editor.is_empty() {
            out.insert("lastEditor".into(), Value::String(editor));
        }
    }
    out.insert("values".into(), Value::Object(merged));
    out.insert(
        "contributors".into(),
        Value::Array(
            active_contributors(&contrib_rows, None)
                .into_iter()
                .map(Value::String)
                .collect(),
        ),
    );
    if send_snapshot {
        let snap = export_snapshot(&doc, false).map_err(|e| cx.defect(e))?;
        out.insert("snapshot".into(), Value::String(BASE64.encode(snap)));
    }
    out.insert("versionVector".into(), Value::String(BASE64.encode(vv)));
    out.insert("shallow".into(), Value::Bool(shallow));
    if let Some(since) = since_seq {
        if can_incremental {
            let mut items = Vec::new();
            for row in pending_updates {
                let seq_num = row.key.parse::<i64>().unwrap_or(0);
                if seq_num > since {
                    let mut entry = Map::new();
                    entry.insert("seq".into(), Value::from(seq_num));
                    if let Some(data) = row.values.get("data").cloned() {
                        entry.insert("data".into(), data);
                    }
                    if let Some(author) = row.values.get("author").cloned() {
                        entry.insert("author".into(), author);
                    }
                    if let Some(cid) = row.values.get("clientId").cloned() {
                        if !cid.is_null() {
                            entry.insert("clientId".into(), cid);
                        }
                    }
                    if let Some(at) = row.values.get("createdAt").cloned() {
                        entry.insert("createdAt".into(), at);
                    }
                    items.push(Value::Object(entry));
                }
            }
            out.insert("updates".into(), Value::Array(items));
        }
    }
    Ok(Value::Object(out))
}

// expect_seq refuses a caller who read the draft before someone's edit.
fn expect_seq(cx: &Cx<'_, CollaborativeConfig>, params: &Value, draft_seq: i64) -> Hook<()> {
    match params.get("expectedSeq").and_then(as_i64) {
        Some(expected) if expected != draft_seq => Err(cx.veto(
            Veto::new(format!(
                "draft moved: expected seq {expected}, current draftSeq is {draft_seq}"
            ))
            .with_code(VETO_SEQ_MISMATCH),
        )),
        _ => Ok(()),
    }
}

fn commit(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let own = cx.own();
    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists,
        updates: pending_updates,
        ..
    } = load_doc(cx, &specs, &own)?;
    let draft_seq = meta.draft_seq;
    let committed_seq = current_committed_seq(cx);
    expect_seq(cx, params, draft_seq)?;

    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;
    let merged = read_fields_from_doc(&doc, cx.config(), &specs, &own);
    let reasons = validate_merged_fields(cx, &specs, &merged)?;

    if !reasons.is_empty() {
        let summary: Vec<String> = reasons
            .iter()
            .map(|r| match &r.field {
                Some(f) => format!("{f}: {}", r.message),
                None => r.message.clone(),
            })
            .collect();
        return Err(cx.veto(
            Veto::new(format!(
                "merged draft failed validation: {}",
                summary.join("; ")
            ))
            .with_code(VETO_INVALID_DRAFT),
        ));
    }

    let pending = meta.pending;
    let contributors = active_contributors(&contrib_rows, None);
    let last_editor = if !meta.last_editor.is_empty() {
        meta.last_editor
    } else {
        cx.caller().subject.clone()
    };

    if !pending && pending_updates.is_empty() {
        cx.unchanged()?;
        let mut out = Map::new();
        out.insert("committed".into(), Value::Bool(true));
        out.insert("seq".into(), Value::from(draft_seq));
        out.insert("committedSeq".into(), Value::from(committed_seq));
        out.insert("values".into(), Value::Object(merged));
        out.insert("contributors".into(), Value::Array(Vec::new()));
        if !last_editor.is_empty() {
            out.insert("lastEditor".into(), Value::String(last_editor));
        }
        out.insert("compacted".into(), Value::Bool(false));
        return Ok(Value::Object(out));
    }

    // Write merged collaborative fields to the row in one transaction.
    cx.update(&Value::Object(merged.clone()))?;

    let commits_count = current_commits_count(cx) + 1;
    let use_shallow = cx.config().shallow_after_commits > 0
        && commits_count % cx.config().shallow_after_commits == 0;
    let Compacted { snap, purged } = compact(cx, &doc, draft_seq, use_shallow)?;
    let vv = doc.oplog_vv().encode();
    write_snapshot(
        cx,
        &snap,
        &vv,
        draft_seq,
        use_shallow,
        existing_snap.is_none(),
    )?;
    write_draft_meta(
        cx,
        &DraftMeta {
            draft_seq,
            pending: false,
            last_editor: last_editor.clone(),
            pending_reasons: Vec::new(),
        },
        meta_exists,
    )?;
    for old in &pending_updates {
        cx.delete_row(UPDATES, &old.key)?;
    }
    reset_draft_contributors(cx, &contrib_rows)?;
    record_history_entry(
        cx,
        commits_count,
        draft_seq,
        &merged,
        &contributors,
        &last_editor,
    )?;

    cx.set(DRAFT_SEQ, Value::from(draft_seq))?;
    cx.set(COMMITTED_SEQ, Value::from(draft_seq))?;
    cx.set(DRAFT_PENDING, Value::Bool(false))?;
    cx.set(PENDING_REASONS, Value::Array(Vec::new()))?;
    cx.set(COMMITS_COUNT, Value::from(commits_count))?;
    if !last_editor.is_empty() {
        cx.set(LAST_EDITOR, Value::String(last_editor.clone()))?;
    }

    let mut csig = Map::new();
    csig.insert("seq".into(), Value::from(draft_seq));
    csig.insert(
        "committedBy".into(),
        Value::String(cx.caller().subject.clone()),
    );
    csig.insert("lastEditor".into(), Value::String(last_editor.clone()));
    csig.insert(
        "contributors".into(),
        Value::Array(contributors.iter().cloned().map(Value::String).collect()),
    );
    signal_purge(cx, draft_seq, &purged)?;
    cx.signal(SIGNAL_DRAFT_COMMITTED, Value::Object(csig))?;

    let mut out = Map::new();
    out.insert("committed".into(), Value::Bool(true));
    out.insert("seq".into(), Value::from(draft_seq));
    out.insert("committedSeq".into(), Value::from(draft_seq));
    out.insert("values".into(), Value::Object(merged));
    out.insert(
        "contributors".into(),
        Value::Array(contributors.into_iter().map(Value::String).collect()),
    );
    if !last_editor.is_empty() {
        out.insert("lastEditor".into(), Value::String(last_editor));
    }
    out.insert("compacted".into(), Value::Bool(true));
    Ok(Value::Object(out))
}

fn discard_draft(cx: &Cx<'_, CollaborativeConfig>) -> Hook<Value> {
    let specs = field_specs(cx)?;
    let own = cx.own();
    let LoadedDoc {
        doc: drafted,
        snap: existing_snap,
        meta,
        meta_exists,
        updates,
        ..
    } = load_doc(cx, &specs, &own)?;
    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;

    let next_seq = meta.draft_seq + 1;
    // A document's blocks keep their ids, which comments and links name, so
    // its draft goes back to the row's value by an edit. A draft of other
    // fields alone starts over.
    let doc = if cx.config().documents.is_empty() {
        new_doc(cx, next_seq, "discard")
    } else {
        write_as(cx, &drafted, next_seq, "discard");
        drafted
    };
    seed_doc_from_own(&doc, cx.config(), &specs, &own)
        .map_err(|e| cx.defect(format!("write the draft: {e}")))?;
    let snap = export_snapshot(&doc, false).map_err(|e| cx.defect(e))?;
    let vv = doc.oplog_vv().encode();
    let committed_values = read_fields_from_doc(&doc, cx.config(), &specs, &own);

    write_snapshot(cx, &snap, &vv, next_seq, false, existing_snap.is_none())?;
    write_draft_meta(
        cx,
        &DraftMeta {
            draft_seq: next_seq,
            pending: false,
            last_editor: meta.last_editor,
            pending_reasons: Vec::new(),
        },
        meta_exists,
    )?;
    for old in &updates {
        cx.delete_row(UPDATES, &old.key)?;
    }
    reset_draft_contributors(cx, &contrib_rows)?;

    cx.set(DRAFT_SEQ, Value::from(next_seq))?;
    cx.set(COMMITTED_SEQ, Value::from(next_seq))?;
    cx.set(DRAFT_PENDING, Value::Bool(false))?;
    cx.set(PENDING_REASONS, Value::Array(Vec::new()))?;

    let mut sig = Map::new();
    sig.insert("seq".into(), Value::from(next_seq));
    sig.insert(
        "discardedBy".into(),
        Value::String(cx.caller().subject.clone()),
    );
    cx.signal(SIGNAL_DRAFT_DISCARDED, Value::Object(sig))?;

    let mut out = Map::new();
    out.insert("discarded".into(), Value::Bool(true));
    out.insert("seq".into(), Value::from(next_seq));
    out.insert("snapshot".into(), Value::String(BASE64.encode(snap)));
    out.insert("values".into(), Value::Object(committed_values));
    Ok(Value::Object(out))
}

fn send_presence(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let client_id = params
        .get("clientId")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| cx.veto(Veto::new("clientId is required").with_code(VETO_INVALID_UPDATE)))?;
    let mut sig = Map::new();
    sig.insert("clientId".into(), Value::String(client_id.to_owned()));
    if !cx.caller().subject.is_empty() {
        sig.insert("editor".into(), Value::String(cx.caller().subject.clone()));
    }
    if let Some(payload) = params.get("payload").and_then(Value::as_str) {
        sig.insert("payload".into(), Value::String(payload.to_owned()));
    }
    if let Some(state) = params.get("state") {
        if !state.is_null() {
            sig.insert("state".into(), state.clone());
        }
    }
    sig.insert("at".into(), Value::from(cx.now()));
    let payload_val = Value::Object(sig);
    let encoded_len = serde_json::to_vec(&payload_val).map_or(0, |b| b.len());
    if encoded_len > MAX_SIGNAL_DATA_BYTES {
        return Err(cx.veto(
            Veto::new(format!(
                "presence signal is {encoded_len} bytes, exceeding {}",
                MAX_SIGNAL_DATA_BYTES
            ))
            .with_code(VETO_UPDATE_TOO_LARGE),
        ));
    }
    cx.unchanged()?;
    cx.signal(SIGNAL_PRESENCE, payload_val)?;
    let mut out = Map::new();
    out.insert("sent".into(), Value::Bool(true));
    Ok(Value::Object(out))
}

fn list_history(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    if !cx.config().history.enabled {
        return Err(cx.veto(
            Veto::new(format!(
                "{} has no collaborative history: its Collaborative config does not enable history",
                cx.type_name()
            ))
            .with_code(VETO_NO_HISTORY),
        ));
    }
    let req = page_request(params)
        .map_err(|issue| cx.veto(Veto::new(issue.message).with_code(VETO_INVALID_UPDATE)))?;
    let rows = cx.sub_rows(HISTORY)?;
    let filtered: Vec<(i64, Value)> = rows
        .into_iter()
        .filter_map(|row| {
            let entry = row.key.parse::<i64>().unwrap_or(0);
            if entry <= req.after {
                return None;
            }
            let mut item = Map::new();
            item.insert("entry".into(), Value::from(entry));
            for key in [
                "seq",
                "values",
                "contributors",
                "lastEditor",
                "committedBy",
                "committedAt",
            ] {
                if let Some(val) = row.values.get(key) {
                    item.insert(key.into(), val.clone());
                }
            }
            Some((entry, Value::Object(item)))
        })
        .collect();
    let Page { items, next } = page(filtered, req.limit, |(entry, _)| *entry);
    let mut out = Map::new();
    out.insert(
        "items".into(),
        Value::Array(items.into_iter().map(|(_, v)| v).collect()),
    );
    out.insert(
        "next".into(),
        next.map(Value::String).unwrap_or(Value::Null),
    );
    Ok(Value::Object(out))
}

// document_field is the field an operation names, and what it may hold.
fn document_field<'c>(
    cx: &Cx<'c, CollaborativeConfig>,
    params: &'c Value,
) -> Hook<(&'c str, &'c Spec)> {
    let field = params.get("field").and_then(Value::as_str).unwrap_or("");
    match cx.config().documents.get(field) {
        Some(spec) => Ok((field, spec)),
        None => Err(refused(
            cx,
            Refused {
                code: richtext::VETO_NOT_A_DOCUMENT,
                message: format!(
                    "{field} is not a RichText field of {} that Collaborative edits",
                    cx.type_name()
                ),
            },
        )),
    }
}

fn refused(cx: &Cx<'_, CollaborativeConfig>, refused: Refused) -> Stop {
    cx.veto(Veto::new(refused.message).with_code(refused.code))
}

fn read_document(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let (field, spec) = document_field(cx, params)?;
    let format = Format::of(params);
    let ids = params.get("ids").and_then(Value::as_bool);
    let own = cx.own();
    let specs = field_specs(cx)?;
    let LoadedDoc { doc, meta, .. } = load_doc(cx, &specs, &own)?;
    let mut values = read_fields_from_doc(&doc, cx.config(), &specs, &own);
    let value = values.shift_remove(field).unwrap_or(Value::Null);
    let mut out = Map::new();
    out.insert("field".into(), Value::String(field.to_owned()));
    out.insert("draftSeq".into(), Value::from(meta.draft_seq));
    out.insert("pending".into(), Value::Bool(meta.pending));
    match format {
        // JSON names its blocks unless told not to: it is what an edit is
        // made from.
        Format::Json => {
            let value = match (value.is_null(), ids) {
                (false, Some(false)) => {
                    let mut doc = Doc::of_json(&value, spec);
                    doc.blocks.iter_mut().for_each(forget_id);
                    richtext::value_of(&doc)
                }
                _ => value,
            };
            out.insert("document".into(), value);
        }
        Format::Markdown => {
            let doc = Doc::of_json(&value, spec);
            let text = markdown::render(&doc, ids.unwrap_or(false), spec);
            out.insert("markdown".into(), Value::String(text));
        }
    }
    Ok(Value::Object(out))
}

fn forget_id(block: &mut Block) {
    block.id = None;
    if let Body::Blocks(children) = &mut block.body {
        children.iter_mut().for_each(forget_id);
    }
}

fn edit_document(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let (field, spec) = document_field(cx, params)?;
    let edits = richtext::edits(params, spec).map_err(|e| refused(cx, e))?;
    change_document(cx, params, field, spec, Commits::Draft, |doc| {
        for (at, edit) in edits.into_iter().enumerate() {
            doc.apply(edit, spec)
                .map_err(|refusal| Refused::from(refusal).at(&format!("edits[{at}]")))?;
        }
        Ok(())
    })
}

fn annotate(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let (field, spec) = document_field(cx, params)?;
    let text = |value: &Value, name: &str| {
        let text = value.get(name).and_then(Value::as_str);
        text.unwrap_or_default().to_owned()
    };
    let point = |name: &str| {
        let point = params.get(name).unwrap_or(&Value::Null);
        let offset = point.get("offset").and_then(as_i64);
        Point {
            block: text(point, "block"),
            offset: offset
                .and_then(|offset| usize::try_from(offset).ok())
                .unwrap_or(0),
        }
    };
    let (from, to) = (point("from"), point("to"));
    let (thread, quote) = (text(params, "thread"), text(params, "quote"));
    change_document(cx, params, field, spec, Commits::OwnMark, |doc| {
        doc.annotate(&thread, &from, &to, &quote)
            .map_err(Refused::from)
    })
}

fn remove_annotation(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let (field, spec) = document_field(cx, params)?;
    let thread = params.get("thread").and_then(Value::as_str);
    change_document(cx, params, field, spec, Commits::OwnMark, |doc| {
        doc.remove_annotation(thread.unwrap_or_default());
        Ok(())
    })
}

/// What a change of a document may commit with it.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Commits {
    /// The draft as it stands, as an editor's update does.
    Draft,
    /// Itself alone. A caller who may only comment does not publish what the
    /// draft's editors hold back, so a mark made over it waits with it.
    OwnMark,
}

// change_document makes a change to a field's document as another person's
// edit of the draft (#1348): the document is read from the draft, changed,
// and written back by the smallest edit, whose bytes go the way an editor's
// do. A change that leaves the document as it was writes nothing.
fn change_document(
    cx: &Cx<'_, CollaborativeConfig>,
    params: &Value,
    field: &str,
    spec: &Spec,
    commits: Commits,
    change: impl FnOnce(&mut Doc) -> Result<(), Refused>,
) -> Hook<Value> {
    let contributors = cx.sub_rows(CONTRIBUTORS)?;
    let window = take_turn(cx, &contributors)?;
    let specs = field_specs(cx)?;
    let loaded = load_doc(cx, &specs, &cx.own())?;
    expect_seq(cx, params, loaded.meta.draft_seq)?;
    let tree = loaded.doc.get_tree(field);
    let have = tree::read(&tree, spec);
    let mut want = have.clone();
    change(&mut want).map_err(|e| refused(cx, e))?;
    if want == have {
        cx.unchanged()?;
        let meta = &loaded.meta;
        let mut out = Map::new();
        out.insert("seq".into(), Value::from(meta.draft_seq));
        out.insert(
            "committedSeq".into(),
            Value::from(current_committed_seq(cx)),
        );
        out.insert("committed".into(), Value::Bool(!meta.pending));
        out.insert("pending".into(), Value::Bool(meta.pending));
        out.insert(
            "pendingReasons".into(),
            Value::Array(meta.pending_reasons.clone()),
        );
        out.insert("changed".into(), Value::Bool(false));
        out.insert("blocks".into(), Value::Array(Vec::new()));
        return Ok(Value::Object(out));
    }
    // The draft may hold what the rules refuse, which is its editors' to put
    // right. A caller who names what to write is told instead.
    let broken = check(&richtext::value_of(&want), spec);
    if !broken.is_empty() && broken.len() > check(&richtext::value_of(&have), spec).len() {
        let found = richtext::stated(field, broken);
        let found: Vec<String> = found.into_iter().map(|issue| issue.message).collect();
        return Err(refused(
            cx,
            Refused {
                code: richtext::VETO_INVALID_CONTENT,
                message: format!("the document would break its rules: {}", found.join("; ")),
            },
        ));
    }

    let held = loaded.meta.pending && commits == Commits::OwnMark;
    let base = loaded.doc.oplog_vv();
    write_as(cx, &loaded.doc, loaded.meta.draft_seq + 1, "document");
    tree::write(&tree, &want, spec)
        .map_err(|e| cx.defect(format!("write {field}'s draft: {e}")))?;
    loaded.doc.commit();
    let bytes = updates_since(&loaded.doc, &base).map_err(|e| cx.defect(e))?;
    let landed = land(
        cx,
        &specs,
        loaded,
        Landing {
            contributors,
            window,
            bytes,
            client_id: None,
            commit: held.then_some(false),
            deferred: deferred(params),
        },
    )?;
    let mut known = HashSet::new();
    have.walk(&mut |block| known.extend(block.id.clone()));
    let mut made = Vec::new();
    let document = landed.values.get(field).unwrap_or(&Value::Null);
    new_blocks(document, &known, &mut made);
    let mut out = landed.state();
    out.insert("changed".into(), Value::Bool(true));
    out.insert("blocks".into(), Value::Array(made));
    Ok(Value::Object(out))
}

// repoint_links makes the row's documents name one row where they named
// another, which became it (D147): the draft's and the row's own, each where
// it stands. Only keys change, so the row takes its part even while other
// edits of the draft wait, and they go on waiting. It is nobody's typing, so
// it is held to no rate and no size, counts nobody as a contributor and is no
// commit of the history.
fn repoint_links(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let text = |name: &str| params.get(name).and_then(Value::as_str).unwrap_or("");
    let (table, from, into) = (text("table"), text("from"), text("into"));
    let key = |held: &str| repointed(held, from, into).filter(|other| other != held);
    let own = cx.own();
    let config = cx.config();
    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists,
        updates,
        ..
    } = load_doc(cx, &specs, &own)?;
    let next_seq = meta.draft_seq + 1;
    let base = doc.oplog_vv();
    write_as(cx, &doc, next_seq, "repoint");
    let mut drafted = false;
    let mut patch = Map::new();
    for (name, spec) in &config.documents {
        let tree = doc.get_tree(name.as_str());
        drafted |= repoint::tree(&tree, spec, table, &key)
            .map_err(|e| cx.defect(format!("write {name}'s draft: {e}")))?;
        let mut value = own.get(name).cloned().unwrap_or(Value::Null);
        if repoint::value(&mut value, spec, table, &key) {
            patch.insert(name.clone(), value);
        }
    }
    let mut committed_seq = current_committed_seq(cx);
    let answer = |seq: i64, committed_seq: i64, pending: bool, reasons: &[Value], changed| {
        let mut out = Map::new();
        out.insert("seq".into(), Value::from(seq));
        out.insert("committedSeq".into(), Value::from(committed_seq));
        out.insert("committed".into(), Value::Bool(!pending));
        out.insert("pending".into(), Value::Bool(pending));
        out.insert("pendingReasons".into(), Value::Array(reasons.to_vec()));
        out.insert("changed".into(), Value::Bool(changed));
        Value::Object(out)
    };
    if !drafted && patch.is_empty() {
        cx.unchanged()?;
        let reasons = &meta.pending_reasons;
        return Ok(answer(
            meta.draft_seq,
            committed_seq,
            meta.pending,
            reasons,
            false,
        ));
    }
    doc.commit();

    let mut pending = meta.pending;
    let mut reasons = meta.pending_reasons;
    if !patch.is_empty() {
        // What keeps the row's own documents as they are keeps no merge from
        // happening: the draft has the new key, and waits with the reason.
        let refused = match deferred(params) {
            Some(reason) => Some(reason),
            None => match cx.update(&Value::Object(patch)) {
                Ok(_) => None,
                Err(Stop::Refuse(refusal)) => Some(PendingReason {
                    field: None,
                    code: refusal.code.as_str().to_owned(),
                    message: refusal.message,
                }),
                Err(other) => return Err(other),
            },
        };
        if let Some(reason) = refused.map(|reason| reason.to_value()) {
            pending = true;
            if !reasons.contains(&reason) {
                reasons.push(reason);
            }
        }
    }
    if !pending {
        committed_seq = next_seq;
    }

    let shallow = existing_snap
        .as_ref()
        .and_then(|row| row.values.get("shallow").and_then(Value::as_bool))
        .unwrap_or(false);
    let snap = export_snapshot(&doc, false).map_err(|e| cx.defect(e))?;
    let vv = doc.oplog_vv().encode();
    write_snapshot(cx, &snap, &vv, next_seq, shallow, existing_snap.is_none())?;
    for row in updates {
        cx.delete_row(UPDATES, &row.key)?;
    }
    let editor = if cx.caller().subject.is_empty() {
        meta.last_editor
    } else {
        cx.caller().subject.clone()
    };
    write_draft_meta(
        cx,
        &DraftMeta {
            draft_seq: next_seq,
            pending,
            last_editor: editor.clone(),
            pending_reasons: reasons.clone(),
        },
        meta_exists,
    )?;
    cx.set(DRAFT_SEQ, Value::from(next_seq))?;
    cx.set(COMMITTED_SEQ, Value::from(committed_seq))?;
    cx.set(DRAFT_PENDING, Value::Bool(pending))?;
    cx.set(PENDING_REASONS, Value::Array(reasons.clone()))?;
    if !editor.is_empty() {
        cx.set(LAST_EDITOR, Value::String(editor.clone()))?;
    }
    let bytes = updates_since(&doc, &base).map_err(|e| cx.defect(e))?;
    signal_update(
        cx,
        &UpdateSignal {
            seq: next_seq,
            author: &editor,
            client_id: None,
            update: &bytes,
            committed: !pending,
            reasons: &reasons,
        },
    )?;
    Ok(answer(next_seq, committed_seq, pending, &reasons, true))
}

// new_blocks adds the ids of a document's blocks that are not known, without
// those inside one it adds.
fn new_blocks(node: &Value, known: &HashSet<String>, made: &mut Vec<Value>) {
    let children = node.get("content").and_then(Value::as_array);
    for child in children.into_iter().flatten() {
        match child.pointer("/attrs/id") {
            Some(Value::String(id)) if !known.contains(id) => {
                made.push(Value::String(id.clone()));
            }
            Some(_) => new_blocks(child, known, made),
            None => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_value_nested_as_deep_as_an_update_can_is_read_on_a_small_stack() {
        let author = std::thread::Builder::new().stack_size(512 << 20);
        let update = author.spawn(|| {
            let doc = LoroDoc::new();
            let deep = (0..130_000).fold(LoroValue::Null, |held, _| LoroValue::from(vec![held]));
            let map = doc.get_map("m");
            map.insert("deep", deep).expect("set");
            map.insert("kept", vec![LoroValue::from("a")]).expect("set");
            doc.commit();
            doc.export(ExportMode::all_updates()).expect("an update")
        });
        let update = update.expect("a thread").join().expect("it ends");
        let reader = std::thread::Builder::new().stack_size(1 << 20);
        let read = reader.spawn(move || {
            let doc = LoroDoc::new();
            doc.import(&update).expect("it loads");
            loro_to_json(&doc.get_map("m").get_deep_value())
        });
        let read = read.expect("a thread").join().expect("it ends");
        assert_eq!(read["kept"], serde_json::json!(["a"]));
        assert!(read["deep"].is_array());
    }
}
